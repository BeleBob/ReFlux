package transport

import (
	"testing"
	"time"
)

// idleTestWire is a carrier that is always up, for the idle ping selection
// tests; nothing is sent over it.
type idleTestWire struct{}

func (*idleTestWire) Start() error          { return nil }
func (*idleTestWire) Stop() error           { return nil }
func (*idleTestWire) Send([]byte) error     { return nil }
func (*idleTestWire) Receive(func([]byte))  {}
func (*idleTestWire) IsConnected() bool     { return true }
func (*idleTestWire) Stats() TransportStats { return TransportStats{} }

// idlePingSession is a bare ready session with n carriers at descending
// priorities, all heard at t0. The fake clock drives all pacing; no sleep.
func idlePingSession(t0 time.Time, n int, active bool) (*Session, *fakeClock, []*transportLink) {
	clock := newFakeClock(t0)
	names := []string{"a", "b", "c", "d", "e"}[:n]
	s := &Session{
		ready:           true,
		order:           names,
		links:           make(map[string]*transportLink),
		idleAfter:       time.Minute,
		keepaliveIdle:   25 * time.Second,
		linkTimeout:     30 * time.Second,
		linkTimeoutIdle: 80 * time.Second,
		pingSilentCap:   5 * time.Minute,
		peerHeard:       t0,
		lastData:        t0.Add(-2 * time.Minute),
		idlePingActive:  active,
		clock:           clock.Now,
	}
	links := make([]*transportLink, 0, n)
	for i, name := range names {
		l := &transportLink{name: name, raw: &idleTestWire{}, started: true, priority: 100 - i*10, lastHeard: t0}
		s.links[name] = l
		links = append(links, l)
	}
	return s, clock, links
}

func pingNames(links []*transportLink) string {
	out := ""
	for _, l := range links {
		out += l.name
	}
	return out
}

// pingHour runs an hour of idle ping ticks, the peer answering every ping
// that goes out (lastHeard and peerHeard move with the fake clock).
func pingHour(s *Session, clock *fakeClock) map[string]int {
	counts := make(map[string]int)
	for i := 0; i < 144; i++ { // 144 * 25 s = 1 h
		clock.Advance(s.keepaliveIdle)
		now := clock.Now()
		s.mu.Lock()
		targets := s.pingTargetsLocked(now, s.keepaliveIdle)
		for _, l := range targets {
			l.lastHeard = now
			counts[l.name]++
		}
		s.peerHeard = now
		s.mu.Unlock()
	}
	return counts
}

// With the option off, idle pings every one of the five carriers as before;
// with it on, only the active carrier and the next one are pinged.
func TestIdlePingTargetsPerHour(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)

	old, oldClock, _ := idlePingSession(t0, 5, false)
	oldCounts := pingHour(old, oldClock)
	if len(oldCounts) != 5 {
		t.Fatalf("old mode pinged %d carriers, want all 5", len(oldCounts))
	}
	for name, n := range oldCounts {
		if n != 144 {
			t.Errorf("old mode: carrier %q pinged %d times in an hour, want 144", name, n)
		}
	}

	fresh, freshClock, _ := idlePingSession(t0, 5, true)
	freshCounts := pingHour(fresh, freshClock)
	if total := freshCounts["a"] + freshCounts["b"] + freshCounts["c"] + freshCounts["d"] + freshCounts["e"]; total != 288 {
		t.Errorf("new mode: %d pings in an hour, want 288 (2 per tick)", total)
	}
	if freshCounts["a"] != 144 || freshCounts["b"] != 144 {
		t.Errorf("new mode: active+next counts = %v, want a=144 b=144", freshCounts)
	}
	for _, name := range []string{"c", "d", "e"} {
		if freshCounts[name] != 0 {
			t.Errorf("new mode: passive carrier %q was pinged %d times, want 0", name, freshCounts[name])
		}
	}
}

// A carrier that stops answering is dropped from the active slot after
// linkTimeout and the next pinged carrier takes over, so a failover target
// is already known to work; data still counts it heard until linkTimeoutIdle.
func TestIdlePingActiveCarrierFailure(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	s, clock, links := idlePingSession(t0, 5, true)
	a, b := links[0], links[1]

	// First tick: everything is fresh, a and b are pinged; only b answers.
	clock.Advance(25 * time.Second)
	now := clock.Now()
	s.mu.Lock()
	if got := pingNames(s.pingTargetsLocked(now, s.keepaliveIdle)); got != "ab" {
		t.Fatalf("first idle ping %q, want ab", got)
	}
	b.lastHeard = now
	s.peerHeard = now
	s.mu.Unlock()

	// Next tick: a has been silent past linkTimeout, b is fresh and takes
	// the active slot, c is the next.
	clock.Advance(25 * time.Second)
	now = clock.Now()
	s.mu.Lock()
	if got := pingNames(s.pingTargetsLocked(now, s.keepaliveIdle)); got != "bc" {
		t.Fatalf("after a stopped answering: ping %q, want bc", got)
	}

	// The active slot moves at linkTimeout, not earlier.
	a.lastHeard = t0
	b.lastHeard = t0.Add(20 * time.Second)
	s.peerHeard = t0.Add(20 * time.Second)
	before := t0.Add(s.linkTimeout - time.Millisecond)
	s.clock = func() time.Time { return before }
	if got := pingNames(s.idlePingTargetsLocked(before, links)); got != "ab" {
		t.Fatalf("before linkTimeout: ping %q, want ab", got)
	}
	at := t0.Add(s.linkTimeout)
	s.clock = func() time.Time { return at }
	if got := pingNames(s.idlePingTargetsLocked(at, links)); got != "bc" {
		t.Fatalf("at linkTimeout: ping %q, want bc", got)
	}

	// Data failover still waits linkTimeoutIdle: a counts heard until then.
	near := t0.Add(s.linkTimeoutIdle - time.Millisecond)
	s.clock = func() time.Time { return near }
	if !s.heardLocked(a) {
		t.Fatal("a was taken for lost before linkTimeoutIdle")
	}
	if !s.heardLocked(b) {
		t.Fatal("b is not heard although it answered a ping")
	}
	gone := t0.Add(s.linkTimeoutIdle)
	s.clock = func() time.Time { return gone }
	if s.heardLocked(a) {
		t.Fatal("a still counts heard at linkTimeoutIdle without an answer")
	}
	s.mu.Unlock()
}

// When nobody answers for linkTimeoutIdle every carrier is pinged again
// until one answers; then the active and one next are pinged as before.
func TestIdlePingFallsBackToAllWhenNobodyAnswers(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	s, clock, links := idlePingSession(t0, 5, true)

	s.mu.Lock()
	before := t0.Add(s.linkTimeoutIdle - time.Millisecond)
	s.clock = func() time.Time { return before }
	if got := pingNames(s.pingTargetsLocked(before, s.keepaliveIdle)); got != "ab" {
		t.Fatalf("nobody answered, before linkTimeoutIdle: ping %q, want ab", got)
	}
	at := t0.Add(s.linkTimeoutIdle)
	s.clock = func() time.Time { return at }
	if got := pingNames(s.pingTargetsLocked(at, s.keepaliveIdle)); got != "abcde" {
		t.Fatalf("nobody answered for linkTimeoutIdle: ping %q, want all abcde", got)
	}

	// d answers: heard, it becomes the active carrier and e the next.
	links[3].lastHeard = at
	s.peerHeard = at
	later := at.Add(25 * time.Second)
	s.clock = func() time.Time { return later }
	if got := pingNames(s.pingTargetsLocked(later, s.keepaliveIdle)); got != "de" {
		t.Fatalf("after d answered: ping %q, want de", got)
	}
	s.mu.Unlock()
	_ = clock
}

// With the option off the idle fallback and selection are not applied: all
// carriers are pinged even after nobody answered.
func TestIdlePingOldModeKeepsPingingAll(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	s, clock, _ := idlePingSession(t0, 5, false)
	now := t0.Add(s.linkTimeoutIdle)
	s.clock = func() time.Time { return now }
	if got := pingNames(s.pingTargetsLocked(now, s.keepaliveIdle)); got != "abcde" {
		t.Fatalf("old mode: ping %q, want all abcde", got)
	}
	_ = clock
}

// Data (or the wake after idle) pings every quiet carrier as before, even
// with idlePingActive on.
func TestDataStillPingsAllCarriers(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	s, clock, _ := idlePingSession(t0, 5, true)
	s.pingSilentCap = 0
	now := t0
	s.clock = func() time.Time { return now }

	// Active session: IPv4 flowed 15 s ago, all carriers quiet.
	s.mu.Lock()
	s.lastData = t0
	now = t0.Add(15 * time.Second)
	if got := pingNames(s.pingTargetsLocked(now, s.keepaliveInterval)); got != "abcde" {
		t.Fatalf("active session: ping %q, want all abcde", got)
	}
	s.mu.Unlock()

	// Waking from idle: markDataLocked clears the idle state before the
	// wake pings go out, so all quiet carriers are pinged.
	s.mu.Lock()
	s.lastData = t0.Add(-2 * time.Minute)
	now = t0.Add(2 * time.Minute)
	if !s.markDataLocked(now) {
		t.Fatal("markDataLocked did not see an idle session")
	}
	if got := pingNames(s.pingTargetsLocked(now, s.keepaliveInterval)); got != "abcde" {
		t.Fatalf("wake from idle: ping %q, want all abcde", got)
	}
	s.mu.Unlock()
	_ = clock
}

// The option is off unless OPENFLUX_IDLE_PING_ACTIVE=1.
func TestIdlePingActiveDefaultsOff(t *testing.T) {
	t.Setenv("OPENFLUX_IDLE_PING_ACTIVE", "")
	s, err := NewSession(testParams, false)
	if err != nil {
		t.Fatal(err)
	}
	if s.idlePingActive {
		t.Fatal("idlePingActive is on by default")
	}
	t.Setenv("OPENFLUX_IDLE_PING_ACTIVE", "1")
	s, err = NewSession(testParams, false)
	if err != nil {
		t.Fatal(err)
	}
	if !s.idlePingActive {
		t.Fatal("OPENFLUX_IDLE_PING_ACTIVE=1 did not enable idlePingActive")
	}
}
