package yandex

import (
	"sync"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

type parkClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *parkClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// park_last comes from TELEMOST_PARK_LAST_SEC seconds; empty, 0, junk or a
// negative value keep it off.
func TestParkLastAfter(t *testing.T) {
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
		t.Setenv("TELEMOST_PARK_LAST_SEC", c.env)
		if got := parkLastAfter(); got != c.want {
			t.Errorf("env %q: got %v, want %v", c.env, got, c.want)
		}
	}
}

// park_last is off by default and SetParkLast carries the parameter.
func TestParkLastDefaultOff(t *testing.T) {
	t.Setenv("TELEMOST_PARK_LAST_SEC", "")
	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 1, false, transport.DefaultConfig())
	t.Cleanup(g.StopGroup)
	g.mu.Lock()
	got := g.parkLast
	g.mu.Unlock()
	if got != 0 {
		t.Fatalf("client parkLast = %v, want off", got)
	}
	g.SetParkLast(90 * time.Second)
	g.mu.Lock()
	got = g.parkLast
	g.mu.Unlock()
	if got != 90*time.Second {
		t.Fatalf("SetParkLast: parkLast = %v, want 90s", got)
	}
}

// parkLanes builds n lanes of a running group for the deterministic park
// tests; the fake clock drives the idle duration, and the stop/wake hooks
// just flip the lane's running state and record what happened.
func parkLanes(t *testing.T, isExit bool, n int) (g *TelemostGroup, lanes []*TelemostTransport, stops, wakes *[]int) {
	t.Helper()
	// A bare group with no watcher goroutines: the test drives parkTick with
	// its fake clock, so nothing touches the state concurrently.
	g = &TelemostGroup{
		isExit:   isExit,
		done:     make(chan struct{}),
		parkUsed: make(chan struct{}, 1),
	}
	for i := 0; i < n; i++ {
		lane := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", isExit, transport.DefaultConfig())
		if err := lane.BaseTransport.Start(); err != nil {
			t.Fatal(err)
		}
		g.lanes = append(g.lanes, lane)
		lanes = append(lanes, lane)
	}
	var emu sync.Mutex
	stopped, woken := []int{}, []int{}
	g.parkStop = func(l *TelemostTransport) {
		emu.Lock()
		defer emu.Unlock()
		for i, x := range lanes {
			if x == l {
				stopped = append(stopped, i)
				_ = l.BaseTransport.Stop()
				return
			}
		}
	}
	g.parkWake = func(idx int, l *TelemostTransport) {
		emu.Lock()
		defer emu.Unlock()
		woken = append(woken, idx)
		_ = l.BaseTransport.Start()
	}
	t.Cleanup(func() {
		for _, l := range lanes {
			_ = l.BaseTransport.Stop()
		}
	})
	return g, lanes, &stopped, &woken
}

// With park_last set, after that many idle seconds even the last lane is
// parked; Wake brings every parked lane (the last one included) back.
func TestParkLastParksAndWakeBringsTheLastLaneBack(t *testing.T) {
	t.Setenv("TELEMOST_PARK_LAST_SEC", "")
	clock := &parkClock{now: time.Unix(1_700_000_000, 0)}
	g, lanes, stops, wakes := parkLanes(t, false, 2)
	g.parkNow = clock.Now
	g.SetIdlePark(0)
	g.SetParkLast(2 * time.Minute)

	st := parkState{lastBusy: clock.Now()}
	const tick = 5 * time.Second
	// One second short of park_last: nobody parks.
	g.parkTick(&st, clock.Now().Add(2*time.Minute-time.Second), 0, 0, 2*time.Minute, tick, lanes)
	for i, l := range lanes {
		if !l.IsRunning() {
			t.Fatalf("lane %d parked before park_last", i)
		}
	}
	if len(*stops) != 0 || st.parked {
		t.Fatalf("parked early: stops=%v state=%+v", *stops, st)
	}

	// Past park_last: every lane parks, the last one included.
	g.parkTick(&st, clock.Now().Add(2*time.Minute+time.Second), 0, 0, 2*time.Minute, tick, lanes)
	if !st.parked || !st.allParked {
		t.Fatalf("state after park_last: parked=%v allParked=%v", st.parked, st.allParked)
	}
	for i, l := range lanes {
		if l.IsRunning() {
			t.Fatalf("lane %d still running after park_last", i)
		}
	}
	if len(*stops) != 2 {
		t.Fatalf("stopped lanes %v, want both", *stops)
	}

	// A wake while all lanes are parked brings them all back.
	g.Wake()
	st.lastUsed = 0 // the previous value recorded before Wake
	g.parkTick(&st, clock.Now().Add(2*time.Minute+2*time.Second), 0, 0, 2*time.Minute, tick, lanes)
	if st.parked || st.allParked {
		t.Fatalf("state after wake: %+v", st)
	}
	for i, l := range lanes {
		if !l.IsRunning() {
			t.Fatalf("lane %d not running after Wake", i)
		}
	}
	if len(*wakes) != 2 || (*wakes)[0] != 0 || (*wakes)[1] != 1 {
		t.Fatalf("woken lanes %v, want [0 1]", *wakes)
	}
}

// An exit never parks its last lane, even with park_last set.
func TestExitNeverParksLastLane(t *testing.T) {
	t.Setenv("TELEMOST_PARK_LAST_SEC", "")
	clock := &parkClock{now: time.Unix(1_700_000_000, 0)}
	g, lanes, stops, _ := parkLanes(t, true, 2)
	g.parkNow = clock.Now
	g.SetIdlePark(0)
	g.SetParkLast(10 * time.Second)
	st := parkState{lastBusy: clock.Now()}
	g.parkTick(&st, clock.Now().Add(time.Minute), 0, 0, 10*time.Second, 5*time.Second, lanes)
	if st.parked || len(*stops) != 0 {
		t.Fatalf("exit parked lanes: stops=%v state=%+v", *stops, st)
	}
	for i, l := range lanes {
		if !l.IsRunning() {
			t.Fatalf("exit lane %d stopped", i)
		}
	}
}

// Extra lanes still park after idle_park when park_last is off; the first
// lane stays running.
func TestIdleParkWithoutParkLastKeepsFirstLane(t *testing.T) {
	t.Setenv("TELEMOST_PARK_LAST_SEC", "")
	clock := &parkClock{now: time.Unix(1_700_000_000, 0)}
	g, lanes, stops, _ := parkLanes(t, false, 2)
	g.parkNow = clock.Now
	st := parkState{lastBusy: clock.Now()}
	g.parkTick(&st, clock.Now().Add(91*time.Second), 0, 90*time.Second, 0, 5*time.Second, lanes)
	if !lanes[0].IsRunning() {
		t.Fatal("the first lane parked without park_last")
	}
	if lanes[1].IsRunning() {
		t.Fatal("the extra lane stayed running after idle_park")
	}
	if len(*stops) != 1 || (*stops)[0] != 1 {
		t.Fatalf("stopped lanes %v, want [1]", *stops)
	}
}

// The hysteresis stays as before: a rate in the 16-20 KB/s band neither
// parks an unparked tunnel nor wakes a parked one; parking uses
// parkIdleRate (16 KB/s), waking parkBusyRate (20 KB/s).
func TestParkRateBetweenBoundsKeepsState(t *testing.T) {
	t.Setenv("TELEMOST_PARK_LAST_SEC", "")
	t0 := time.Unix(1_700_000_000, 0)
	const minuteBytes = int64(60)

	// 18 KB/s while unparked: past idle_park, but not idle enough to park.
	g, lanes, stops, _ := parkLanes(t, false, 2)
	st := parkState{lastSample: t0, lastBusy: t0}
	g.parkTick(&st, t0.Add(time.Minute), uint64(18*1024*minuteBytes), 30*time.Second, 0, time.Minute, lanes)
	if st.parked || len(*stops) != 0 {
		t.Fatalf("parked at 18 KB/s (want between 16 and 20 KB/s to keep state): stops=%v st=%+v", *stops, st)
	}
	for i, l := range lanes {
		if !l.IsRunning() {
			t.Fatalf("lane %d stopped at 18 KB/s", i)
		}
	}

	// 15 KB/s is below parkIdleRate: extra lanes park, the first stays.
	g2, lanes2, stops2, _ := parkLanes(t, false, 2)
	st2 := parkState{lastSample: t0, lastBusy: t0}
	g2.parkTick(&st2, t0.Add(time.Minute), uint64(15*1024*minuteBytes), 30*time.Second, 0, time.Minute, lanes2)
	if !st2.parked || len(*stops2) != 1 || (*stops2)[0] != 1 {
		t.Fatalf("15 KB/s did not park the extra lane: stops=%v st=%+v", *stops2, st2)
	}
	if !lanes2[0].IsRunning() {
		t.Fatal("the first lane stopped at 15 KB/s without park_last")
	}

	// Parked extra lane at 18 KB/s: below parkBusyRate, so it stays parked.
	g3, lanes3, _, wakes := parkLanes(t, false, 2)
	_ = lanes3[1].BaseTransport.Stop()
	st3 := parkState{lastSample: t0, lastBusy: t0, parked: true, parkedSet: map[*TelemostTransport]bool{lanes3[1]: true}}
	g3.parkTick(&st3, t0.Add(time.Minute), uint64(18*1024*minuteBytes), 0, 0, time.Minute, lanes3)
	if len(*wakes) != 0 || lanes3[1].IsRunning() || !st3.parked {
		t.Fatalf("18 KB/s woke a parked lane: wakes=%v st=%+v", *wakes, st3)
	}
	// 21 KB/s is above parkBusyRate: it wakes.
	st3.lastSample, st3.total, st3.lastBusy = t0, 0, t0
	g3.parkTick(&st3, t0.Add(time.Minute), uint64(21*1024*minuteBytes), 0, 0, time.Minute, lanes3)
	if len(*wakes) != 1 || (*wakes)[0] != 1 || !lanes3[1].IsRunning() || st3.parked {
		t.Fatalf("21 KB/s did not wake the parked lane: wakes=%v running=%v st=%+v", *wakes, lanes3[1].IsRunning(), st3)
	}
}

// park_last (parameter or TELEMOST_PARK_LAST_SEC) makes a client carrier say
// it may park its last lane, so Session.Send wakes it without
// OPENFLUX_WAKE_ON_SEND; an exit never does.
func TestWakeOnDataFollowsParkLast(t *testing.T) {
	t.Setenv("TELEMOST_PARK_LAST_SEC", "")
	g := &TelemostGroup{done: make(chan struct{})}
	if g.WakeOnData() {
		t.Fatal("WakeOnData is on without park_last")
	}
	g.SetParkLast(60 * time.Second)
	if !g.WakeOnData() {
		t.Fatal("park_last parameter did not enable WakeOnData")
	}
	st := transport.NewStripedTransportAuto(nil, g, 1, false)
	if !st.WakeOnData() {
		t.Fatal("StripedTransport did not forward WakeOnData")
	}
	g.mu.Lock()
	g.parkLast = 0
	g.mu.Unlock()
	if g.WakeOnData() {
		t.Fatal("WakeOnData is on with park_last cleared")
	}
	t.Setenv("TELEMOST_PARK_LAST_SEC", "60")
	if !g.WakeOnData() {
		t.Fatal("TELEMOST_PARK_LAST_SEC did not enable WakeOnData")
	}
	ex := &TelemostGroup{isExit: true, done: make(chan struct{})}
	ex.SetParkLast(60 * time.Second)
	if ex.WakeOnData() {
		t.Fatal("exit said WakeOnData with park_last")
	}
}
