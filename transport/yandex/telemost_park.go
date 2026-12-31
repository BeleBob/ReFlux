package yandex

import (
	"os"
	"strconv"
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
	// reached).
	parkBusyRate = 20 << 10
)

// parkDecision reports whether the extra lanes should be parked now: the
// tunnel has carried nothing worth counting for after. No activity recorded
// yet means it is too early to judge.
func parkDecision(now, last time.Time, after time.Duration) bool {
	if after <= 0 || last.IsZero() {
		return false
	}
	return now.Sub(last) > after
}

// watchIdlePark parks every lane but the first once the tunnel has been idle
// for idleParkAfter and wakes them when real traffic returns. One lane keeps
// the tunnel usable while the rest are out of the room.
func (g *TelemostGroup) watchIdlePark() {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var prev uint64
	lastBusy := time.Now()
	parked := false
	for {
		select {
		case <-g.done:
			return
		case <-tick.C:
		}
		// The transport parameter reaches the group after the goroutine
		// starts, so both it and the lane list are read under the lock on
		// every tick; the env is the slow-changing fallback.
		g.mu.Lock()
		after := g.idlePark
		lanes := append([]*TelemostTransport(nil), g.lanes...)
		g.mu.Unlock()
		if after <= 0 {
			after = idleParkAfter()
		}
		if after <= 0 {
			continue
		}
		if len(lanes) < 2 {
			continue
		}
		var total uint64
		for _, l := range lanes {
			st := l.Stats()
			total += st.BytesSent + st.BytesReceived
		}
		// A lane that left and joined again (the park, a rejoin) starts its
		// counters from zero; treat that as no traffic rather than as a
		// huge unsigned difference.
		var delta uint64
		if total >= prev {
			delta = total - prev
		}
		rate := float64(delta) / 5 // bytes a second over the tick
		utils.Debugf("[Telemost] park tick: %d lanes, rate %.0f B/s, parked=%v", len(lanes), rate, parked)
		prev = total
		now := time.Now()
		if rate >= parkBusyRate {
			lastBusy = now
		}
		switch {
		case parked && rate >= parkBusyRate:
			utils.Infof("[Telemost] data again (%.0f KB/s): waking %d lanes", rate/1024, len(lanes)-1)
			parked = false
			for i, l := range lanes {
				if i == 0 || l.IsRunning() {
					continue
				}
				g.wakeLane(i, l)
			}
		case !parked && rate < parkIdleRate && parkDecision(now, lastBusy, after):
			utils.Infof("[Telemost] idle for %s: parking %d of %d lanes", after, len(lanes)-1, len(lanes))
			parked = true
			for i, l := range lanes {
				if i == 0 || !l.IsRunning() {
					continue
				}
				go l.Stop()
			}
		default:
			continue
		}
	}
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
