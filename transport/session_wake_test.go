package transport

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// wakerWire is a carrier that counts Wake calls and can report itself
// without a live lane, like a Telemost stripe with every lane parked.
type wakerWire struct {
	*negotiationWire
	connected atomic.Bool
	wakes     atomic.Int32
}

func newWakerWire(connected bool) *wakerWire {
	w := &wakerWire{negotiationWire: &negotiationWire{}}
	w.connected.Store(connected)
	return w
}

func (w *wakerWire) IsConnected() bool { return w.connected.Load() }
func (w *wakerWire) Wake()             { w.wakes.Add(1) }

var _ Waker = (*wakerWire)(nil)

// wakeTestSession is a bare session with one started waker carrier; no
// goroutines, the fake clock drives everything.
func wakeTestSession(t *testing.T, w *wakerWire, ready bool) (*Session, *fakeClock) {
	t.Helper()
	s, err := NewSession(testParams, false)
	if err != nil {
		t.Fatal(err)
	}
	s.wakeOnSend = true
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	s.clock = clock.Now
	if err := s.AddTransport("telemost", w, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.ready = ready
	s.remote = testParams
	s.links["telemost"].started = true
	s.mu.Unlock()
	return s, clock
}

// With no live lane a Send still asks the carrier to wake, and a burst of
// packets produces exactly one Wake inside the rate limit.
func TestSessionSendWakesCarrierWithoutALiveLane(t *testing.T) {
	w := newWakerWire(false)
	s, _ := wakeTestSession(t, w, true)
	for i := 0; i < 5; i++ {
		if err := s.Send(testIPv4(40, 6)); err == nil {
			t.Fatal("Send succeeded with no live lane")
		}
	}
	if got := w.wakes.Load(); got != 1 {
		t.Fatalf("Wake calls = %d, want exactly 1 for the burst", got)
	}
}

// Send wakes before the ready check: a pending handshake is not a reason to
// leave the parked lanes asleep.
func TestSessionSendWakesBeforeReady(t *testing.T) {
	w := newWakerWire(false)
	s, _ := wakeTestSession(t, w, false)
	if err := s.Send(testIPv4(40, 6)); !errors.Is(err, ErrNegotiationPending) {
		t.Fatalf("Send before ready = %v, want ErrNegotiationPending", err)
	}
	if got := w.wakes.Load(); got != 1 {
		t.Fatalf("Wake calls before ready = %d, want 1", got)
	}
}

// Data wakes at most once per second; control frames and pings never wake.
func TestSessionWakeIsRateLimitedAndControlDoesNotWake(t *testing.T) {
	w := newWakerWire(false)
	s, clock := wakeTestSession(t, w, true)

	if err := s.Send(testIPv4(40, 6)); err == nil {
		t.Fatal("Send succeeded with no live lane")
	}
	if got := w.wakes.Load(); got != 1 {
		t.Fatalf("first Send: wakes = %d, want 1", got)
	}
	clock.Advance(900 * time.Millisecond)
	if err := s.Send(testIPv4(40, 6)); err == nil {
		t.Fatal("Send succeeded with no live lane")
	}
	if got := w.wakes.Load(); got != 1 {
		t.Fatalf("Send at 900 ms: wakes = %d, want still 1", got)
	}
	// Control and pings go through their own paths and must not wake.
	_ = s.SendControl(control.SubtypeLinkPing, nil)
	_ = s.SendControlEverywhere(control.SubtypeLinkPing, nil)
	s.pingQuiet(0)
	if got := w.wakes.Load(); got != 1 {
		t.Fatalf("control/ping woke the carrier: wakes = %d, want 1", got)
	}
	clock.Advance(100 * time.Millisecond)
	if err := s.Send(testIPv4(40, 6)); err == nil {
		t.Fatal("Send succeeded with no live lane")
	}
	if got := w.wakes.Load(); got != 2 {
		t.Fatalf("Send after 1 s: wakes = %d, want 2", got)
	}
}

// A Send while the session is not ready resets the hello pace: a backed-off
// hello goes out at once instead of after the 2 s slow pace.
func TestSessionSendResetsHelloPace(t *testing.T) {
	w := newWakerWire(true)
	s, clock := wakeTestSession(t, w, false)
	now := clock.Now()
	s.mu.Lock()
	s.helloStarted = now.Add(-25 * time.Second) // past helloBackoff: pace 2 s
	s.helloLastSent = now.Add(-time.Second)
	s.mu.Unlock()

	if names, _, _, _ := s.helloOnce(); len(names) != 0 {
		t.Fatalf("hello due before the wake: %v", names)
	}
	if err := s.Send(testIPv4(40, 6)); !errors.Is(err, ErrNegotiationPending) {
		t.Fatalf("Send = %v, want ErrNegotiationPending", err)
	}
	names, _, _, _ := s.helloOnce()
	if len(names) != 1 || names[0] != "telemost" {
		t.Fatalf("hello after wake: %v, want [telemost] immediately", names)
	}
}

// A wake from standby clears standby and lets hellos/heartbeat timers move
// again; standby itself holds them.
func TestSessionStandbyHoldsHelloAndWakeResumes(t *testing.T) {
	w := newWakerWire(true)
	s, clock := wakeTestSession(t, w, false)
	now := clock.Now()
	s.mu.Lock()
	s.helloStarted = now.Add(-25 * time.Second)
	s.helloLastSent = time.Time{}
	s.mu.Unlock()

	s.SetStandby(true)
	if names, _, _, _ := s.helloOnce(); len(names) != 0 {
		t.Fatalf("hello sent during standby: %v", names)
	}
	s.Wake()
	if names, _, _, _ := s.helloOnce(); len(names) != 1 || names[0] != "telemost" {
		t.Fatalf("hello after Wake from standby: %v", names)
	}
	s.mu.Lock()
	standby := s.standby
	s.mu.Unlock()
	if standby {
		t.Fatal("Wake left the session in standby")
	}
}

// After a reset and Wake, the hello goes through and data flows again.
func TestWakeThenHelloDataFlows(t *testing.T) {
	client, exit, _, _ := sessionPair(t)
	for _, s := range []*Session{client, exit} {
		s.handshakeTimeout = 10 * time.Second
	}
	if err := exit.Start(); err != nil {
		t.Fatal(err)
	}
	if err := client.Start(); err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 4)
	exit.Receive(func(p []byte) { got <- append([]byte(nil), p...) })

	// Both sides drop the session; the client's hello pace is at its 2 s
	// slow setting, so without Wake the handshake would wait it out.
	for _, s := range []*Session{client, exit} {
		s.mu.Lock()
		s.resetLocked()
		s.helloStarted = time.Now().Add(-25 * time.Second)
		s.helloLastSent = time.Now()
		s.mu.Unlock()
	}
	client.Wake()
	if err := client.waitReady(10 * time.Second); err != nil {
		t.Fatalf("handshake after Wake: %v", err)
	}
	if err := exit.waitReady(10 * time.Second); err != nil {
		t.Fatalf("exit ready after Wake: %v", err)
	}
	p := testIPv4(40, 6)
	if err := client.Send(p); err != nil {
		t.Fatalf("Send after Wake: %v", err)
	}
	select {
	case b := <-got:
		if len(b) != len(p) {
			t.Fatalf("packet length %d, want %d", len(b), len(p))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("data did not arrive after Wake and hello")
	}
}

// parkLastWire is a carrier that may park its last lane, like a Telemost
// stripe with park_last set.
type parkLastWire struct {
	*wakerWire
	parkLast bool
}

func (w *parkLastWire) WakeOnData() bool { return w.parkLast }

var _ WakeOnDataer = (*parkLastWire)(nil)

// A carrier that may park its last lane turns wake-on-send on at
// AddTransport without OPENFLUX_WAKE_ON_SEND, so a parked tunnel is woken by
// Send instead of staying dead.
func TestParkLastCarrierEnablesWakeOnSend(t *testing.T) {
	t.Setenv("OPENFLUX_WAKE_ON_SEND", "")
	w := &parkLastWire{wakerWire: newWakerWire(false), parkLast: true}
	s, err := NewSession(testParams, false)
	if err != nil {
		t.Fatal(err)
	}
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	s.clock = clock.Now
	if s.wakeOnSend {
		t.Fatal("wakeOnSend is on before the park_last carrier is added")
	}
	if err := s.AddTransport("telemost", w, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	s.mu.Lock()
	s.ready = true
	s.remote = testParams
	s.links["telemost"].started = true
	on := s.wakeOnSend
	s.mu.Unlock()
	if !on {
		t.Fatal("park_last carrier did not enable wakeOnSend")
	}
	if err := s.Send(testIPv4(40, 6)); err == nil {
		t.Fatal("Send succeeded with no live lane")
	}
	if got := w.wakes.Load(); got != 1 {
		t.Fatalf("Wake calls = %d, want 1 without OPENFLUX_WAKE_ON_SEND", got)
	}
}
