package yandex

import (
	"os"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// idleParkAfter is how long the tunnel may carry next to nothing before the
// extra lanes park themselves; 0 (the default) keeps every lane.
//
// Every lane is a separate Telemost subscription, and the SFU keeps roughly
// 0.75 Mbit/s flowing on each one whether or not anything rides it: measured
// 2026-12-06, ~93 KB/s and ~975 pps per idle lane. A phone with three lanes
// pays that three times for a tunnel with nothing to carry. One lane is
// enough to hand the first packet to the far side; the rest leave the room and
// join again when there is data. Asking the SFU to shut video down with
// setSlots would be gentler, but it only works before the first subscription,
// so a late park has to leave.
func idleParkAfter() time.Duration {
	v := os.Getenv("TELEMOST_IDLE_PARK_SEC")
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// SetIdlePark sets how long the tunnel may be idle before the extra lanes
// leave the room, as the transport's "idle_park" parameter carries it. Zero
// falls back to TELEMOST_IDLE_PARK_SEC.
func (g *TelemostGroup) SetIdlePark(d time.Duration) {
	g.mu.Lock()
	g.idlePark = d
	g.mu.Unlock()
}

// parkLastAfter is how long a client may be idle before even the last lane
// parks; 0 (the default) keeps it, so the tunnel always stays in the room.
// Only a client parks its last lane: an exit must stay reachable.
func parkLastAfter() time.Duration {
	return envSeconds("TELEMOST_PARK_LAST_SEC")
}

func envSeconds(name string) time.Duration {
	v := os.Getenv(name)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil || n <= 0 {
		return 0
	}
	return time.Duration(n) * time.Second
}

// SetParkLast sets how long a client tunnel may be idle before the last
// lane parks too, as the transport's "park_last" parameter carries it. Zero
// falls back to TELEMOST_PARK_LAST_SEC. An exit ignores it.
func (g *TelemostGroup) SetParkLast(d time.Duration) {
	g.mu.Lock()
	g.parkLast = d
	g.mu.Unlock()
}

// WakeOnData implements transport.WakeOnDataer: when park_last is set (by
// parameter or TELEMOST_PARK_LAST_SEC) a client's last lane may park, so the
// Session above must wake this carrier from Send even without
// OPENFLUX_WAKE_ON_SEND — otherwise a parked tunnel refuses every packet and
// nothing ever wakes it. An exit never parks its last lane, so it says no.
func (g *TelemostGroup) WakeOnData() bool {
	if g.isExit {
		return false
	}
	g.mu.Lock()
	d := g.parkLast
	g.mu.Unlock()
	return d > 0 || parkLastAfter() > 0
}

// exitIdlePark is how long an exit node keeps its extra lanes before the idle
// park stops them. The exit runs on a single core and pays CPU for every
// lane's peer connections and publish clock even while the tunnel is idle; a
// phone parks after the same five minutes.
const exitIdlePark = 5 * time.Minute

// defaultIdlePark is a group's starting idle park: an exit node parks its
// extra lanes after exitIdlePark unless TELEMOST_IDLE_PARK_SEC is set (that
// variable still overrides the default, and stays the fallback for zero).
func defaultIdlePark(isExit bool) time.Duration {
	if !isExit || os.Getenv("TELEMOST_IDLE_PARK_SEC") != "" {
		return 0
	}
	return exitIdlePark
}

// parkIdleRate and parkBusyRate bound the hysteresis, in bytes per second
// over one tick: below the first the tunnel is idle, above the second there is
// real traffic. The Session's ten-second keepalive pings move a few hundred
// bytes, so a silent-counter trigger never fires while a session is up; a rate
// keeps them below the idle bound and out of the decision.
const (
	// parkIdleRate sits above the keepalive hum of a live Session: measured
	// 2026-12-06, an idle 6-lane tunnel moves ~7.4 KB/s of pings and acks,
	// and a 4 KB/s bound never parked at all.
	parkIdleRate = 16 << 10
	// parkBusyRate is above the idle bound and the keepalive hum so idle
	// chatter does not wake the lanes, and low enough that a small download
	// wakes them at once (it was 64 KB/s, which a phone's trickle rarely
	// reached). Real IPv4 data wakes them below it too, via NotifyUsage.
	parkBusyRate = 20 << 10
)

// parkTickEvery is how often watchIdlePark samples the lanes' counters and
// judges the idle park, in nanoseconds; 0 means 5 s. It is atomic because a
// test shortens it while an earlier group's watcher may still be starting.
var parkTickEvery atomic.Int64

func parkTickInterval() time.Duration {
	if d := time.Duration(parkTickEvery.Load()); d > 0 {
		return d
	}
	return 5 * time.Second
}

// NotifyUsage implements transport.UsageNotifier: the tunnel above carried
// real IPv4 data (a Session packet, not a keepalive). Remember when, and wake
// parked lanes at once instead of waiting for a rate a slow link never
// reaches; while data keeps coming the park waits idleParkAfter after the
// last packet.
func (g *TelemostGroup) NotifyUsage() { g.Wake() }

// Wake implements transport.Waker: a Session packet is waiting or the app
// came back from standby, so bring parked lanes (including a parked last
// lane) back into the room at once. It must not block; the lanes rejoin in
// the background and the first packets may be lost.
func (g *TelemostGroup) Wake() {
	g.parkUsedAt.Store(time.Now().UnixNano())
	select {
	case g.parkUsed <- struct{}{}:
	default:
	}
}

// parkDecision reports whether the extra lanes should be parked now: the
// tunnel has carried nothing worth counting for after. No activity recorded
// yet means it is too early to judge.
func parkDecision(now, last time.Time, after time.Duration) bool {
	if after <= 0 || last.IsZero() {
		return false
	}
	return now.Sub(last) > after
}

// parkState is the idle park watcher's state between ticks: the last total
// byte count for the rate, the last real activity, and which lanes the park
// itself stopped (so only those are woken again).
type parkState struct {
	total      uint64
	lastSample time.Time
	lastBusy   time.Time
	lastUsed   int64
	parked     bool
	allParked  bool
	parkedSet  map[*TelemostTransport]bool
}

// watchIdlePark parks the extra lanes (and, with park_last, the last one)
// once the tunnel has been idle long enough and wakes them when real traffic
// returns: on the rate threshold, at once when the Session above reports
// IPv4 data (NotifyUsage) or asks to wake (Wake), which a slow link may
// carry below any rate worth setting.
func (g *TelemostGroup) watchIdlePark() {
	tickEvery := parkTickInterval()
	tick := time.NewTicker(tickEvery)
	defer tick.Stop()
	st := parkState{lastBusy: g.parkTime(), lastUsed: g.parkUsedAt.Load()}
	for {
		select {
		case <-g.done:
			return
		case <-g.parkUsed:
		case <-tick.C:
		}
		// The transport parameter reaches the group after the goroutine
		// starts, so both it and the lane list are read under the lock on
		// every tick; the env is the slow-changing fallback.
		g.mu.Lock()
		after := g.idlePark
		lastAfter := g.parkLast
		isExit := g.isExit
		lanes := append([]*TelemostTransport(nil), g.lanes...)
		g.mu.Unlock()
		if after <= 0 {
			after = idleParkAfter()
		}
		if lastAfter <= 0 && !isExit {
			lastAfter = parkLastAfter()
		}
		if isExit {
			lastAfter = 0
		}
		if after <= 0 && lastAfter <= 0 {
			continue
		}
		var total uint64
		for _, l := range lanes {
			st := l.Stats()
			total += st.BytesSent + st.BytesReceived
		}
		g.parkTick(&st, g.parkTime(), total, after, lastAfter, tickEvery, lanes)
	}
}

// parkTime is the park watcher's clock; nil is time.Now. Tests set it.
func (g *TelemostGroup) parkTime() time.Time {
	if g.parkNow != nil {
		return g.parkNow()
	}
	return time.Now()
}

// parkTick judges one observation of the lanes: total is their cumulative
// byte count now, after and lastAfter the idle bounds for the extra lanes
// and for the last lane (0: keep them). It parks or wakes lanes through the
// group hooks and returns whether anything changed.
func (g *TelemostGroup) parkTick(st *parkState, now time.Time, total uint64, after, lastAfter, tickEvery time.Duration, lanes []*TelemostTransport) bool {
	if g.isExit {
		lastAfter = 0
	}
	// A lane that left and joined again (the park, a rejoin) starts its
	// counters from zero; treat that as no traffic rather than as a huge
	// unsigned difference.
	var delta uint64
	if total >= st.total {
		delta = total - st.total
	}
	span := tickEvery
	if !st.lastSample.IsZero() && now.After(st.lastSample) {
		span = now.Sub(st.lastSample)
	}
	if span <= 0 {
		span = tickEvery
	}
	rate := float64(delta) / span.Seconds()
	st.total = total
	st.lastSample = now
	used := g.parkUsedAt.Load()
	usedNow := used != st.lastUsed
	if usedNow {
		st.lastUsed = used
		st.lastBusy = now
	}
	if rate >= parkBusyRate {
		st.lastBusy = now
	}
	utils.Debugf("[Telemost] park tick: %d lanes, rate %.0f B/s, parked=%v", len(lanes), rate, st.parked)
	// Waking uses the upper bound, parking the lower one: a rate between them
	// keeps the current state, as it always did for the extra lanes. Parking
	// on parkBusyRate instead would park at 16-20 KB/s where the exit's
	// five-minute idle park (and a client's idle_park) never did.
	busy := usedNow || rate >= parkBusyRate
	idle := !usedNow && rate < parkIdleRate
	switch {
	case st.parked && busy:
		woken := g.wakeParkedSet(st.parkedSet)
		wasAll := st.allParked
		st.parked, st.allParked, st.parkedSet = false, false, nil
		if wasAll {
			utils.Infof("[Telemost] data again: waking %d lanes (including the last)", woken)
		} else {
			utils.Infof("[Telemost] data again: waking %d lanes", woken)
		}
		return true
	case st.parked && !st.allParked && idle && lastAfter > 0 && parkDecision(now, st.lastBusy, lastAfter):
		n := g.parkAll(st, lanes)
		utils.Infof("[Telemost] idle for %s: parking the last lane too (%d of %d)", lastAfter, n, len(lanes))
		return true
	case !st.parked && idle:
		if lastAfter > 0 && parkDecision(now, st.lastBusy, lastAfter) {
			n := g.parkAll(st, lanes)
			utils.Infof("[Telemost] idle for %s: parking all %d lanes", lastAfter, n)
			return true
		}
		if after > 0 && len(lanes) >= 2 && parkDecision(now, st.lastBusy, after) {
			utils.Infof("[Telemost] idle for %s: parking %d of %d lanes", after, len(lanes)-1, len(lanes))
			st.parked = true
			st.parkedSet = map[*TelemostTransport]bool{}
			for i, l := range lanes {
				if i == 0 || !l.IsRunning() {
					continue
				}
				st.parkedSet[l] = true
				g.stopParkedLane(l)
			}
			return true
		}
	}
	return false
}

// parkAll parks every lane still running, the last one included, and
// remembers them all for the wake.
func (g *TelemostGroup) parkAll(st *parkState, lanes []*TelemostTransport) int {
	if st.parkedSet == nil {
		st.parkedSet = map[*TelemostTransport]bool{}
	}
	n := 0
	for _, l := range lanes {
		if st.parkedSet[l] {
			continue
		}
		st.parkedSet[l] = true
		if !l.IsRunning() {
			continue
		}
		g.stopParkedLane(l)
		n++
	}
	st.parked, st.allParked = true, true
	return n
}

func (g *TelemostGroup) stopParkedLane(l *TelemostTransport) {
	if g.parkStop != nil {
		g.parkStop(l)
		return
	}
	go l.Stop()
}

// wakeParkedSet wakes every extra lane the park stopped: any stopped lane but
// the first, and one still being stopped (tracked in parked).
func (g *TelemostGroup) wakeParkedSet(parked map[*TelemostTransport]bool) int {
	g.mu.Lock()
	lanes := append([]*TelemostTransport(nil), g.lanes...)
	g.mu.Unlock()
	woken := 0
	for i, l := range lanes {
		if i == 0 {
			// The first lane only wakes when the last-lane park stopped it:
			// a running first lane stays, and one stopped for another
			// reason is left to rejoin.
			if !parked[l] {
				continue
			}
		} else if l.IsRunning() && !parked[l] {
			continue
		}
		if g.parkWake != nil {
			g.parkWake(i, l)
		} else {
			g.wakeLane(i, l)
		}
		woken++
	}
	return woken
}

// wakeLane puts a fresh participant into lane idx in place of old, which the
// idle park stopped. It retries with the same backoff a reconnect uses, and
// gives up when the lane has been replaced meanwhile.
func (g *TelemostGroup) wakeLane(idx int, old *TelemostTransport) {
	go func() {
		for attempt := 1; attempt <= 5; attempt++ {
			if attempt > 1 {
				// The first wake joins at once; retries back off.
				select {
				case <-time.After(reconnectBackoff(attempt - 1)):
				case <-g.done:
					return
				}
			}
			nl := g.laneAt(idx)
			if err := nl.Start(); err != nil {
				utils.Debugf("[Telemost] lane %d wake #%d: %v", idx, attempt, err)
				_ = nl.Stop()
				continue
			}
			g.mu.Lock()
			current := idx < len(g.lanes) && g.lanes[idx] == old && !g.isStopped()
			swap := g.swap
			if current {
				g.lanes[idx] = nl
			}
			g.mu.Unlock()
			if !current {
				_ = nl.Stop()
				return
			}
			if swap != nil {
				swap(idx, nl)
			}
			utils.Infof("[Telemost] lane %d joined again after the idle park", idx)
			return
		}
	}()
}
