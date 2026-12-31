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
	loss     atomic.Uint64 // math.Float64bits
	ok       atomic.Bool
	uplink   atomic.Uint64 // math.Float64bits
	uplinkOK atomic.Bool
}

func (w *lossyCarrier) DeliveryLoss() (float64, bool) {
	return math.Float64frombits(w.loss.Load()), w.ok.Load()
}

func (w *lossyCarrier) UplinkLoss() (float64, bool) {
	return math.Float64frombits(w.uplink.Load()), w.uplinkOK.Load()
}

func (w *lossyCarrier) setLoss(loss float64, ok bool) {
	w.loss.Store(math.Float64bits(loss))
	w.ok.Store(ok)
}

func (w *lossyCarrier) setUplinkLoss(loss float64, ok bool) {
	w.uplink.Store(math.Float64bits(loss))
	w.uplinkOK.Store(ok)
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
		s.lossyFastFor = 50 * time.Millisecond
		s.lossyRecoverFor = 50 * time.Millisecond
		s.lossyCooldown = 100 * time.Millisecond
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
	client.lossyFor = time.Hour // no rule is acted on inside this test
	client.lossyFastFor = time.Hour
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
	left, fast := client.links["direct"].lossy.slowSince, client.links["direct"].lossy.fastSince
	client.mu.Unlock()
	if !left.IsZero() || !fast.IsZero() {
		t.Errorf("a carrier that reports nothing keeps its loss clocks: slow %v fast %v", left, fast)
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
		s.lossyFastFor = 50 * time.Millisecond
		s.lossyRecoverFor = 50 * time.Millisecond
		s.lossyCooldown = 100 * time.Millisecond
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

// downLossyCarrier reports loss but is not connected on this side, so the
// carrier is neither heard nor a stand-in: liveLinksLocked still has to feed
// its loss clocks.
type downLossyCarrier struct{ *lossyCarrier }

func (d *downLossyCarrier) IsConnected() bool { return false }

// The fast clock starts on the first severe sample even when the carrier is
// not heard at that moment (it went quiet or lost its lane): it must not
// wait for the carrier to be heard again before counting the 4 s.
func TestSessionLossClockStartsBeforeTheCarrierIsHeard(t *testing.T) {
	s := lossTestSession()
	t0 := time.Unix(2000, 0)
	now := t0
	s.clock = func() time.Time { return now }
	fake := &lossyCarrier{}
	l := &transportLink{name: "telemost", raw: &downLossyCarrier{fake}, started: true}
	s.links = map[string]*transportLink{"telemost": l}
	s.order = []string{"telemost"}
	fake.setLoss(0.8, true)

	if got := s.liveLinksLocked(); len(got) != 0 {
		t.Fatalf("a carrier that is not connected came back from liveLinks: %v", len(got))
	}
	if l.lossy.fastSince.IsZero() {
		t.Fatal("the fast loss clock did not start on the first sample of a carrier that is not heard")
	}
	if !l.lossy.fastSince.Equal(t0) {
		t.Fatalf("fastSince = %v, want the first sample time %v", l.lossy.fastSince, t0)
	}
	now = t0.Add(lossyFastFor - time.Millisecond)
	s.liveLinksLocked()
	if l.lossy.excluded {
		t.Fatal("the carrier was excluded before lossyFastFor")
	}
	now = t0.Add(lossyFastFor)
	s.liveLinksLocked()
	if !l.lossy.excluded {
		t.Fatal("80% loss for lossyFastFor did not exclude the carrier while it was not heard")
	}
}

// lossTestSession returns a bare Session with the production loss windows.
func lossTestSession() *Session {
	return &Session{
		lossyAbove:      lossyAbove,
		lossyFor:        lossyFor,
		lossyFastFor:    lossyFastFor,
		lossyRecoverFor: lossyRecoverFor,
		lossyCooldown:   lossyCooldown,
	}
}

// An almost dead carrier goes out of the sends in lossyFastFor (4 s), not
// after the slow rule's 20 s: on 2026-12-31 a phone lost 78-100% on Telemost
// from the fifth second but traffic went there for 20-26 s. Once its loss
// drops near zero it comes back after the cooldown.
func TestSessionLossFastDropAndCooldown(t *testing.T) {
	s := lossTestSession()
	fake := &lossyCarrier{}
	l := &transportLink{name: "telemost", raw: fake}
	t0 := time.Unix(1000, 0)

	fake.setLoss(0.8, true)
	if s.lossyLocked(l, t0) {
		t.Fatal("a carrier was left on the first sample")
	}
	if s.lossyLocked(l, t0.Add(lossyFastFor-time.Millisecond)) {
		t.Fatal("a carrier losing 80% was left before the fast window")
	}
	if !s.lossyLocked(l, t0.Add(lossyFastFor)) {
		t.Fatal("a carrier losing 80% for 4 s was still used")
	}

	// 10% is below the recovery threshold, but the cooldown holds the
	// carrier out first and then the clean window must stay clean.
	fake.setLoss(0.10, true)
	excludedAt := t0.Add(lossyFastFor)
	if !s.lossyLocked(l, excludedAt.Add(lossyCooldown-time.Millisecond)) {
		t.Fatal("a carrier came back during the cooldown")
	}
	if !s.lossyLocked(l, excludedAt.Add(lossyCooldown)) {
		t.Fatal("a carrier came back without the clean window")
	}
	if !s.lossyLocked(l, excludedAt.Add(lossyCooldown+lossyRecoverFor-time.Millisecond)) {
		t.Fatal("a carrier came back before the clean window ended")
	}
	if s.lossyLocked(l, excludedAt.Add(lossyCooldown+lossyRecoverFor)) {
		t.Fatal("a carrier that lost 10% for the clean window stayed out")
	}
}

// The slow 30%/20 s rule stays: 40% is lossy, but only after lossyFor, not on
// the fast clock.
func TestSessionLossSlowRuleStays(t *testing.T) {
	s := lossTestSession()
	fake := &lossyCarrier{}
	l := &transportLink{name: "telemost", raw: fake}
	t0 := time.Unix(1000, 0)
	fake.setLoss(0.4, true)
	if s.lossyLocked(l, t0) {
		t.Fatal("a carrier was left on the first sample")
	}
	if s.lossyLocked(l, t0.Add(lossyFor-time.Millisecond)) {
		t.Fatal("40% loss left before lossyFor")
	}
	if !s.lossyLocked(l, t0.Add(lossyFor)) {
		t.Fatal("40% loss for lossyFor did not leave the carrier")
	}
}

// The Telemost SFU's own uplink report (Receiver Reports) is the same fast
// trigger when the delivery figure has not caught up yet.
func TestSessionLossUplinkFastDrop(t *testing.T) {
	s := lossTestSession()
	fake := &lossyCarrier{}
	l := &transportLink{name: "telemost", raw: fake}
	t0 := time.Unix(1000, 0)
	fake.setLoss(0.02, true)
	fake.setUplinkLoss(0.6, true)
	if s.lossyLocked(l, t0) {
		t.Fatal("a carrier was left on the first sample")
	}
	if s.lossyLocked(l, t0.Add(lossyFastFor-time.Millisecond)) {
		t.Fatal("the uplink report left the carrier before the fast window")
	}
	if !s.lossyLocked(l, t0.Add(lossyFastFor)) {
		t.Fatal("an uplink loss of 60% for 4 s did not leave the carrier")
	}
}

// 40% <-> 10% must not flap: before it is left, 40% has to stay for the slow
// window; after it is left, 10% has to stay clean for the recovery window.
func TestSessionLossHysteresisDoesNotFlap(t *testing.T) {
	s := lossTestSession()
	t0 := time.Unix(1000, 0)

	notLeft := &transportLink{name: "telemost", raw: &lossyCarrier{}}
	fake := notLeft.raw.(*lossyCarrier)
	for i := 0; i < 200; i++ {
		now := t0.Add(time.Duration(i) * time.Second)
		if i%2 == 0 {
			fake.setLoss(0.4, true)
		} else {
			fake.setLoss(0.1, true)
		}
		if s.lossyLocked(notLeft, now) {
			t.Fatalf("40%%<->10%% toggling left the carrier at second %d", i)
		}
	}

	left := &transportLink{name: "telemost", raw: &lossyCarrier{}}
	lfake := left.raw.(*lossyCarrier)
	lfake.setLoss(0.8, true)
	if s.lossyLocked(left, t0) {
		t.Fatal("a carrier was left on the first sample")
	}
	if !s.lossyLocked(left, t0.Add(lossyFastFor)) {
		t.Fatal("80% loss did not leave the carrier")
	}
	for i := 0; i < 100; i++ {
		now := t0.Add(lossyFastFor + time.Duration(i+1)*time.Second)
		if i%2 == 0 {
			lfake.setLoss(0.1, true)
		} else {
			lfake.setLoss(0.4, true)
		}
		if !s.lossyLocked(left, now) {
			t.Fatalf("40%%<->10%% toggling brought the carrier back at second %d", i)
		}
	}
}

// Full sessions: a carrier with losses at 80% leaves fast (with the slow
// clock turned off so only the fast rule can do it), and 10% brings it back
// after the cooldown.
func TestSessionFastDropLeavesAndReturnsTheCarrier(t *testing.T) {
	client, direct, echoes := lossyPair(t)
	client.mu.Lock()
	client.lossyFor = time.Hour // only the fast rule may act here
	client.mu.Unlock()
	echoed(t, client, echoes, 5, 3*time.Second)

	direct.setLoss(0.8, true)
	eventually(t, "the almost dead carrier to be left", func() bool {
		got := liveNames(client)
		return len(got) == 1 && got[0] == "yandex"
	})
	if took := echoed(t, client, echoes, 10, 3*time.Second); took > 3*time.Second {
		t.Errorf("echoes took %v", took.Round(time.Millisecond))
	}

	direct.setLoss(0.10, true)
	eventually(t, "the recovered carrier to come back", func() bool {
		return len(liveNames(client)) == 2
	})
}
