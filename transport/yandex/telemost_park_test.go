package yandex

import (
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// The extra lanes park only after TELEMOST_IDLE_PARK_SEC seconds of silence;
// empty, 0, junk or a negative value keep every lane.
func TestIdleParkAfter(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"120", 120 * time.Second},
		{"junk", 0},
		{"-5", 0},
	}
	for _, c := range cases {
		t.Setenv("TELEMOST_IDLE_PARK_SEC", c.env)
		if got := idleParkAfter(); got != c.want {
			t.Errorf("env %q: got %v, want %v", c.env, got, c.want)
		}
	}
}

func TestParkDecision(t *testing.T) {
	now := time.Now()
	if parkDecision(now, now.Add(-time.Minute), 0) {
		t.Error("parking is off, but a decision was made")
	}
	if parkDecision(now, now.Add(-10*time.Second), 2*time.Minute) {
		t.Error("ten seconds of silence is not two minutes")
	}
	if !parkDecision(now, now.Add(-3*time.Minute), 2*time.Minute) {
		t.Error("three minutes of silence did not park")
	}
	if parkDecision(now, time.Time{}, time.Minute) {
		t.Error("no activity recorded: nothing to decide")
	}
}

// An exit node parks its extra lanes after five minutes without data by
// default; a client group stays off, and TELEMOST_IDLE_PARK_SEC still decides
// when set.
func TestExitIdleParkDefault(t *testing.T) {
	t.Setenv("TELEMOST_IDLE_PARK_SEC", "")
	if got := defaultIdlePark(true); got != exitIdlePark {
		t.Errorf("exit default idle park = %v, want %v", got, exitIdlePark)
	}
	if exitIdlePark != 5*time.Minute {
		t.Errorf("exitIdlePark = %v, want 5m", exitIdlePark)
	}
	if got := defaultIdlePark(false); got != 0 {
		t.Errorf("client default idle park = %v, want off", got)
	}
	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 1, true, transport.DefaultConfig())
	t.Cleanup(g.StopGroup)
	g.mu.Lock()
	got := g.idlePark
	g.mu.Unlock()
	if got != exitIdlePark {
		t.Errorf("exit group idlePark = %v, want %v", got, exitIdlePark)
	}
	t.Setenv("TELEMOST_IDLE_PARK_SEC", "120")
	if got := defaultIdlePark(true); got != 0 {
		t.Errorf("with TELEMOST_IDLE_PARK_SEC set, default = %v, want the env to decide", got)
	}
}

// The idle park stops every lane but the first; wakeLane puts a fresh
// participant in the stopped lane's place and swaps it into the stripe.
func TestTelemostWakeLane(t *testing.T) {
	f := newFakeTelemost(t)
	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 2, true, transport.DefaultConfig())
	type swapped struct {
		idx int
		l   transport.Transport
	}
	swaps := make(chan swapped, 2)
	g.SetSwapHook(func(idx int, l transport.Transport) { swaps <- swapped{idx, l} })
	lanes := g.Lanes()
	for _, l := range lanes {
		lane := l.(*TelemostTransport)
		if err := lane.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = lane.Stop() })
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(f.helloList()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("lanes never said hello: %v", f.helloList())
		}
		time.Sleep(10 * time.Millisecond)
	}

	// What the park does to an extra lane ...
	stopped := lanes[1].(*TelemostTransport)
	if err := stopped.Stop(); err != nil {
		t.Fatal(err)
	}
	// ... and what the first traffic after the idle does about it.
	woke := time.Now()
	g.wakeLane(1, stopped)

	select {
	case s := <-swaps:
		if waited := time.Since(woke); waited > time.Second {
			t.Errorf("the first wake waited %s before joining; it must not sleep first", waited)
		}
		t.Cleanup(func() { _ = s.l.Stop() })
		if s.idx != 1 {
			t.Fatalf("lane %d was replaced, want 1", s.idx)
		}
		nl := s.l.(*TelemostTransport)
		if !nl.IsRunning() {
			t.Fatal("the woken lane is not running")
		}
		if g.Lanes()[1] != s.l {
			t.Fatal("the group kept the stopped lane")
		}
		if nl.laneName != stopped.laneName {
			t.Error("the woken participant does not carry the lane's tag")
		}
	case <-time.After(8 * time.Second):
		t.Fatalf("lane not woken; hellos %v", f.helloList())
	}
	if g.Lanes()[0] != lanes[0] {
		t.Fatal("the first lane changed")
	}
}

// The wake threshold is above the idle bound and the keepalive hum, yet low
// enough that a phone's download wakes the parked lanes (was 64 KB/s).
func TestParkBusyRateWakesSmallDownloads(t *testing.T) {
	if parkBusyRate <= parkIdleRate {
		t.Fatalf("parkBusyRate = %d B/s, not above parkIdleRate (%d)", parkBusyRate, parkIdleRate)
	}
	if parkBusyRate > 24<<10 {
		t.Fatalf("parkBusyRate = %d B/s, want at most 24 KiB/s", parkBusyRate)
	}
}
