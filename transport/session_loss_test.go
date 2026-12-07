package transport

import (
	"math"
	"sync/atomic"
	"testing"
	"time"
)

// lossyCarrier is a carrier of the test pair that reports how much of what
// is sent on it the far side never took (DeliveryReporter, session_loss.go).
type lossyCarrier struct {
	*startCountingWire
	loss atomic.Uint64 // math.Float64bits
	ok   atomic.Bool
}

func (w *lossyCarrier) DeliveryLoss() (float64, bool) {
	return math.Float64frombits(w.loss.Load()), w.ok.Load()
}

func (w *lossyCarrier) setLoss(loss float64, ok bool) {
	w.loss.Store(math.Float64bits(loss))
	w.ok.Store(ok)
}

// lossyPair is linkedSessions with the client's preferred carrier "direct"
// reporting a delivery loss.
func lossyPair(t *testing.T) (client *Session, direct *lossyCarrier, echoes *atomic.Int32) {
	t.Helper()
	client, _ = NewSession(testParams, false)
	exit, _ := NewSession(testParams, true)
	for _, s := range []*Session{client, exit} {
		s.restartMin = 10 * time.Millisecond
		s.restartMax = 20 * time.Millisecond
		s.handshakeTimeout = 3 * time.Second
		s.keepaliveInterval = 50 * time.Millisecond
		s.linkTimeout = time.Hour
		s.idleAfter = 0
		s.peerDataWindow = 10 * time.Second // the exit keeps following the data carrier
		s.lossyAbove = 0.3
		s.lossyFor = 100 * time.Millisecond
	}
	t.Cleanup(func() { _ = client.Stop(); _ = exit.Stop() })

	a, b := &lossyCarrier{startCountingWire: &startCountingWire{}}, &startCountingWire{}
	a.peer, b.peer = &b.negotiationWire, &a.negotiationWire
	if err := client.AddTransport("direct", a, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	if err := exit.AddTransport("direct", b, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	c, d := &startCountingWire{}, &startCountingWire{}
	c.peer, d.peer = &d.negotiationWire, &c.negotiationWire
	if err := client.AddTransport("yandex", c, testSessionSecret, testSessionCtx, 90); err != nil {
		t.Fatal(err)
	}
	if err := exit.AddTransport("yandex", d, testSessionSecret, testSessionCtx, 90); err != nil {
		t.Fatal(err)
	}
	echoes = new(atomic.Int32)
	exit.Receive(func(p []byte) { _ = exit.Send(p) })
	client.Receive(func([]byte) { echoes.Add(1) })
	startPair(t, client, exit)
	return client, a, echoes
}

// liveNames lists the carriers Send may use, in the Session's order.
func liveNames(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, l := range s.liveLinksLocked() {
		out = append(out, l.name)
	}
	return out
}

// A carrier the far side takes only part of the data off stays reachable
// and answers keepalives, so the one-way rules leave it in use - the tunnel
// then runs at the pace of what gets through (Telemost lanes, 2026-12-07).
// The lossy carrier must be left for the one that delivers, and taken back
// once its loss drops.
func TestSessionLeavesACarrierThatDeliversLittle(t *testing.T) {
	client, direct, echoes := lossyPair(t)
	echoed(t, client, echoes, 5, 3*time.Second)
	if got := liveNames(client); len(got) != 2 {
		t.Fatalf("client may send on %v, want both carriers", got)
	}

	direct.setLoss(0.6, true)
	eventually(t, "the lossy carrier to be left", func() bool {
		got := liveNames(client)
		return len(got) == 1 && got[0] == "yandex"
	})
	// Traffic keeps running over the carrier that delivers.
	if took := echoed(t, client, echoes, 10, 3*time.Second); took > 3*time.Second {
		t.Errorf("echoes took %v", took.Round(time.Millisecond))
	}

	// The loss drops: the carrier comes back without a restart.
	direct.setLoss(0.02, true)
	eventually(t, "the carrier to come back", func() bool {
		return len(liveNames(client)) == 2
	})
}

// A carrier that has not carried anything yet reports nothing, and a short
// burst below lossyFor does not move the tunnel.
func TestSessionKeepsACarrierThatLostOnlyBriefly(t *testing.T) {
	client, direct, echoes := lossyPair(t)
	client.mu.Lock()
	client.lossyFor = time.Hour // nothing is acted on inside this test
	client.mu.Unlock()
	echoed(t, client, echoes, 5, 3*time.Second)

	direct.setLoss(0.8, true)
	time.Sleep(200 * time.Millisecond)
	if got := liveNames(client); len(got) != 2 {
		t.Errorf("client may send on %v, want both carriers while the loss is young", got)
	}
	// The loss goes away: the clock starts over with the next burst.
	direct.setLoss(0, false)
	liveNames(client)
	client.mu.Lock()
	left := client.links["direct"].lossySince
	client.mu.Unlock()
	if !left.IsZero() {
		t.Errorf("a carrier that reports nothing keeps a lossySince: %v", left)
	}
}

// The exit answers where the client's data came in - but not into a
// direction that carries nothing: when the only carrier that carried data
// loses most of what is sent back on it, the exit answers on the carriers it
// hears the client on that deliver. On 2026-12-07 the exit stuck to Telemost
// while its other direction carried neither data nor answers, and the client
// re-handshook every 30 s for want of an answer.
func TestExitAnswersOnAWorkingCarrierWhenTheDataOneIsLossy(t *testing.T) {
	client, _ := NewSession(testParams, false)
	exit, _ := NewSession(testParams, true)
	for _, s := range []*Session{client, exit} {
		s.restartMin = 10 * time.Millisecond
		s.restartMax = 20 * time.Millisecond
		s.handshakeTimeout = 3 * time.Second
		s.keepaliveInterval = 50 * time.Millisecond
		s.linkTimeout = time.Hour
		s.idleAfter = 0
		s.peerDataWindow = 10 * time.Second // the exit keeps following the data carrier
		s.lossyAbove = 0.3
		s.lossyFor = 100 * time.Millisecond
	}
	t.Cleanup(func() { _ = client.Stop(); _ = exit.Stop() })

	add := func(name string, prio int, exitSide *lossyCarrier) {
		a, b := &startCountingWire{}, &startCountingWire{}
		a.peer, b.peer = &b.negotiationWire, &a.negotiationWire
		clientSide := Transport(a)
		exitT := Transport(b)
		if exitSide != nil {
			exitSide.startCountingWire = b
			exitT = exitSide
		}
		if err := client.AddTransport(name, clientSide, testSessionSecret, testSessionCtx, prio); err != nil {
			t.Fatal(err)
		}
		if err := exit.AddTransport(name, exitT, testSessionSecret, testSessionCtx, prio); err != nil {
			t.Fatal(err)
		}
	}
	direct := &lossyCarrier{}
	add("direct", 100, direct)
	add("yandex", 90, nil)
	echoes := new(atomic.Int32)
	exit.Receive(func(p []byte) { _ = exit.Send(p) })
	client.Receive(func([]byte) { echoes.Add(1) })
	startPair(t, client, exit)
	echoed(t, client, echoes, 3, 3*time.Second)

	// The client sends on "direct" (the top priority); the exit answers
	// only there, and the carrier reports losing most of what is sent back.
	eventually(t, "the exit to follow the client's data", func() bool {
		got := liveNames(exit)
		return len(got) == 1 && got[0] == "direct"
	})
	direct.setLoss(0.8, true)
	eventually(t, "the exit to answer on the carrier that delivers", func() bool {
		got := liveNames(exit)
		return len(got) == 1 && got[0] == "yandex"
	})
	// The client hears the exit there now, so its answers reach it.
	if took := echoed(t, client, echoes, 5, 3*time.Second); took > 3*time.Second {
		t.Errorf("echoes took %v", took.Round(time.Millisecond))
	}
}
