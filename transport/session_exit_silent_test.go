package transport

import (
	"errors"
	"sync"
	"testing"
	"time"
)

// fakeClock is a deterministic time source for the session tests.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock { return &fakeClock{now: start} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// An exit whose client disappeared kept the session up for hours: every
// keepalive tick sent a LinkPing into dead carriers, each one a new piece
// on a striped carrier that the far end gave up on (gaveUp grew all day).
// The exit now resets the session after exitSilentAfter of silence, stops
// pinging dead carriers until a fresh handshake, and accepts a new hello;
// a live client pinging at the idle pace (25 s) keeps its session.
func TestExitResetsSilentClient(t *testing.T) {
	client, exit, cw, ew := linkedSessions(t, "direct")
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	for _, s := range []*Session{client, exit} {
		s.clock = clock.Now
		// Only the ticker stays real; pacing and timestamps use the fake
		// clock, so a 25 s idle ping is advanced without sleeping.
		s.keepaliveInterval = 20 * time.Millisecond
	}
	got := make(chan []byte, 64)
	exit.Receive(func(p []byte) { got <- append([]byte(nil), p...) })
	startPair(t, client, exit)
	eventually(t, "keepalive support to be detected", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		return client.peerKeepalive
	})
	time.Sleep(30 * time.Millisecond) // let the handshake's pongs settle

	// A live client pings every keepaliveIdle (25 s): 14 rounds (350 s,
	// past both exitSilentAfter and pingSilentCap) must not reset it.
	for i := 0; i < 14; i++ {
		prev := exit.PeerHeard()
		sent := client.cntCtrlSent.Load()
		clock.Advance(25 * time.Second)
		eventually(t, "the client's ping after 25 s", func() bool {
			return exit.PeerHeard().After(prev)
		})
		eventually(t, "the client to send a keepalive", func() bool {
			return client.cntCtrlSent.Load() > sent
		})
		exit.mu.Lock()
		ready := exit.ready
		exit.mu.Unlock()
		if !ready {
			t.Fatalf("round %d: the session of a live client was reset", i+1)
		}
		// Keep any pending pong from landing in the next round's time.
		time.Sleep(15 * time.Millisecond)
	}

	// The client goes away: nothing reaches the exit any more.
	blackhole(cw["direct"], ew["direct"])
	clock.Advance(exit.exitSilentAfter + 5*time.Second)
	eventually(t, "the exit to reset the silent session", func() bool {
		exit.mu.Lock()
		defer exit.mu.Unlock()
		return !exit.ready
	})
	if err := exit.Send(testIPv4(40, 6)); !errors.Is(err, ErrNegotiationPending) {
		t.Fatalf("exit Send after reset: %v, want ErrNegotiationPending", err)
	}

	// No pings (or any control) go into the dead carriers after the reset.
	time.Sleep(50 * time.Millisecond)
	before := exit.cntCtrlSent.Load()
	time.Sleep(100 * time.Millisecond)
	if after := exit.cntCtrlSent.Load(); after != before {
		t.Fatalf("exit sent %d control frames after the reset, want none", after-before)
	}

	// The client is back with a fresh hello: the exit accepts it and the
	// session comes up again.
	for _, w := range []*startCountingWire{cw["direct"], ew["direct"]} {
		w.mu.Lock()
		w.drop = false
		w.mu.Unlock()
	}
	clock.Advance(3 * time.Second) // hello pacing after the backoff
	eventually(t, "the exit and client to be ready again", func() bool {
		exit.mu.Lock()
		exitReady := exit.ready
		exit.mu.Unlock()
		client.mu.Lock()
		clientReady := client.ready
		client.mu.Unlock()
		return exitReady && clientReady
	})
	p := testIPv4(40, 6)
	if err := client.Send(p); err != nil {
		t.Fatalf("client Send after the fresh handshake: %v", err)
	}
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("packet from the client after the fresh handshake never reached the exit")
	}
}
