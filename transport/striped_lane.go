package transport

import (
	"math"
	"os"
	"time"
)

// laneState is what the sender knows about one lane: whether what it sends
// arrives at all, how fast it may send, and its recent loss for the stats.
//
// The SFU forwards a lane only up to an allowance and drops the rest, and the
// allowance differs from lane to lane (two lanes of one stripe, same SFU, same
// rate: 6% and 64% lost) and with the rate (one lane between two phones: 5%
// lost at 1000 pieces/s, 8% at 1200, 20% at the full clock of ~1400). Every
// loss costs a retransmission and, worse for the tunnel's TCP, the round trip
// it waits for it. So each lane is paced. Its loss is averaged over the
// windows (paceWindow, and at least paceMinSamples pieces) - the SFU loses
// 5-15% in bursts even far below the allowance, too noisy to act on one
// window - and only a window in which the rate held the lane back says
// anything about the rate:
//
//   - losing much (paceBackoffLoss): back off by paceBackoff, harder when
//     the lane loses more than half (paceBadLoss), down to paceMinRate or
//     paceMinBadRate;
//   - losing little (paceGrowLoss) in a window that itself lost little:
//     grow, quickly back up to the last rate that lost little (good),
//     gently above it;
//   - the SFU's ramp (a stream starts or resumes after paceIdle), or no
//     confirmation for paceNoDelivery: do not keep pouring at the old rate.
//     A fresh or resumed lane probes at paceRampRate (a couple of dozen
//     pieces a second) for up to paceRamp, and only a window in which the
//     far end delivered most of the probe lifts the cap. A lane that loses
//     most of what it sends then crawls at paceMinBadRate instead of
//     saturating a weak uplink with eight sends per delivered byte.
//
// The ramp probe and the crawl floor belong to a lossy SFU. A delay-windowed
// lane (StripeOptions.LaneWindow) is reliable and loses nothing but queue
// time, so its late acks keep the ordinary backoff and the ordinary floor.
//
// The data the lanes cannot take waits in the send queue, where CoDel turns
// it into the signal TCP reads.
type laneState struct {
	started              bool
	sent, lost           uint64 // this second, for the stats
	sentAll, lostAll     uint64 // since start, for DeliveryLoss per lane
	loss                 float64
	unanswered           int // pieces sent since the last delivery
	deliveredAt, probeAt time.Time
	statAt               time.Time

	rate      float64 // pieces/s the lane may send
	good      float64 // the last rate that lost little
	lossAvg   float64
	tokens    float64
	tokenAt   time.Time
	wSent     int // the pacing window: pieces sent, found lost, delivered
	wLost     int
	wGot      int
	wLimited  bool // the lane had more to send than its rate allowed
	wAt       time.Time
	busyAt    time.Time // the last window that carried traffic
	limitedAt time.Time // the last window the rate held the lane back
	rampUntil time.Time

	deadAfter time.Duration // 0: deadAfterDefault
	noPace    bool          // StripeOptions.NoPacing
	noProbe   bool          // StripeOptions.NoRampProbe

	// The delay-based window (StripeOptions.LaneWindow), for lanes that lose
	// nothing but queue: how many pieces may be sent and not yet acked, grown
	// while the lane's round trip stays near its best and cut once the
	// carrier's queue shows up in it. A slow lane then holds few pieces and a
	// fast one many, so lanes of very different speed add up.
	winOn     bool
	win       float64
	slowStart bool
	baseRTT   time.Duration
	baseAt    time.Time
	lrtt      time.Duration
	cutAt     time.Time
}

const (
	laneWinMin  = 8
	laneWinMax  = 4096
	laneWinInit = 24
)

// winRoom is how many more pieces the lane may take now, given how many it
// has in flight; a large number when the window is off.
func (l *laneState) winRoom(inflight int) int {
	if !l.winOn {
		return math.MaxInt32
	}
	if l.win == 0 {
		l.win, l.slowStart = laneWinInit, true
	}
	if r := int(l.win) - inflight; r > 0 {
		return r
	}
	return 0
}

// winSample feeds the window one round trip of the lane (a piece sent once
// and acked).
func (l *laneState) winSample(d time.Duration, now time.Time) {
	if !l.winOn {
		return
	}
	if l.win == 0 {
		l.win, l.slowStart = laneWinInit, true
	}
	if l.baseRTT == 0 || d < l.baseRTT || now.Sub(l.baseAt) > 20*time.Second {
		l.baseRTT, l.baseAt = d, now
	}
	if l.lrtt == 0 {
		l.lrtt = d
	} else {
		l.lrtt = (7*l.lrtt + d) / 8
	}
	grow := l.baseRTT*2 + 80*time.Millisecond
	switch {
	case l.lrtt <= grow && l.slowStart:
		l.win++ // doubles per round trip
	case l.lrtt <= l.baseRTT+l.baseRTT/2+60*time.Millisecond:
		l.slowStart = false
		l.win += 1 / l.win // one piece per round trip
	case l.lrtt > l.baseRTT*3+150*time.Millisecond:
		l.slowStart = false
		if now.Sub(l.cutAt) > l.baseRTT {
			l.cutAt = now
			l.win *= 0.90
		}
	default:
		l.slowStart = false
	}
	l.win = math.Min(math.Max(l.win, laneWinMin), laneWinMax)
}

// pacingOn: STRIPE_PACE=0 lets every lane send all its clock allows.
var pacingOn = os.Getenv("STRIPE_PACE") != "0"

// paceFixed (STRIPE_PACE_FIXED, pieces/s) holds every lane at one rate, for
// measuring what a lane loses at a given rate.
var paceFixed = float64(envIntOr("STRIPE_PACE_FIXED", 0))

const (
	paceWindow      = 200 * time.Millisecond
	paceMinSamples  = 20          // a window waits for this many pieces...
	paceMaxWindow   = time.Second // ...up to this long
	paceStartRate   = 1200.0
	paceMinRate     = 300.0
	paceMaxRate     = 1440.0          // ~16 Mbit/s of lane packets, what the SFU gives one subscriber
	paceRampRate    = 24.0            // a lane not yet proven carries a gentle probe
	paceMinBadRate  = 24.0            // floor for a lane that loses almost everything
	paceNoDelivery  = 2 * time.Second // nothing delivered for this long: probe rate
	paceBackoffLoss = 0.2
	paceBadLoss     = 0.5 // losing more than half: crawl, do not retransmit-storm
	paceGrowLoss    = 0.1
	paceBackoff     = 0.92
	paceBackoffHard = 0.6
	paceLossWeight  = 0.3  // of a full window in the average
	paceRecover     = 1.15 // growth per window below the good rate
	paceGrow        = 1.03 // growth per window above it
	paceGoodDecay   = 0.999
	paceBusyRate    = 50.0             // pieces/s that count as traffic
	paceIdle        = 15 * time.Second // a pause this long...
	paceRamp        = 8 * time.Second  // ...is followed by the SFU's ramp
)

func (l *laneState) start(now time.Time) {
	l.started, l.statAt = true, now
	l.rate, l.good, l.tokens, l.tokenAt, l.wAt = paceStartRate, paceStartRate, 3, now, now
	l.busyAt = now
	if paceFixed > 0 {
		l.rate = paceFixed
		return
	}
	if l.probes() {
		l.rampUntil = now.Add(paceRamp)
	}
}

// probes reports whether the lane uses the SFU ramp probe and the crawl
// floor: a lane paced by a lossy SFU. A delay-windowed lane (LaneWindow) is
// reliable and loses nothing but queue time, so its late acks must not be
// taken for the SFU dropping the stream.
func (l *laneState) probes() bool { return !l.noProbe && !l.winOn }

// allow returns how many pieces the lane may send at this tick.
func (l *laneState) allow(now time.Time) int {
	if !l.started {
		l.start(now)
	}
	if !pacingOn || l.noPace {
		return math.MaxInt32
	}
	rate := l.rate
	if !l.rampUntil.IsZero() {
		rate = math.Min(rate, paceRampRate)
	}
	l.tokens += rate * now.Sub(l.tokenAt).Seconds()
	l.tokenAt = now
	if burst := math.Max(rate*0.03, 3); l.tokens > burst {
		l.tokens = burst
	}
	return int(l.tokens)
}

// sentN records a tick's pieces; limited: the rate, not the data, set how
// many.
func (l *laneState) sentN(n int, limited bool, now time.Time) {
	if !l.started {
		l.start(now)
	}
	if n > 0 {
		// Traffic resuming after a long idle comes back through the ramp
		// before the next pieces leave, not after a full-rate window.
		if l.rampUntil.IsZero() && paceFixed <= 0 && l.probes() && !l.busyAt.IsZero() && now.Sub(l.busyAt) > paceIdle {
			l.rampUntil = now.Add(paceRamp)
		}
		l.busyAt = now
	}
	l.tokens -= float64(n)
	l.sent += uint64(n)
	l.sentAll += uint64(n)
	l.wSent += n
	l.unanswered += n
	if limited {
		l.wLimited = true
	}
}

// got records that the far end received a piece this lane sent.
func (l *laneState) got(now time.Time) {
	l.unanswered, l.deliveredAt = 0, now
	l.wGot++
}

func (l *laneState) lostOne() {
	l.lost++
	l.lostAll++
	l.wLost++
}

// dead: the lane keeps sending and nothing it sends arrives - the SFU is not
// forwarding it (a subscription that never started or broke). Such a lane
// only gets a probe now and then until something arrives again.
func (l *laneState) dead(now time.Time) bool {
	after := l.deadAfter
	if after <= 0 {
		after = deadAfterDefault
	}
	return l.started && l.unanswered >= 20 && now.Sub(l.deliveredAt) > after
}

const deadAfterDefault = 600 * time.Millisecond

// pace adjusts the rate after a window that lost loss of what it sent.
func (l *laneState) pace(loss float64, now time.Time) {
	l.good *= paceGoodDecay
	if paceFixed > 0 || !l.rampUntil.IsZero() {
		return // the SFU's ramp: no rate fixes yet
	}
	if l.winOn {
		// A delay-windowed lane loses nothing but queue time: a timeout it
		// sees is a late ack, not the SFU dropping the stream. Back off
		// gently and never hold it at the crawl floor.
		if l.wGot == 0 {
			return
		}
		l.lossAvg += math.Min(float64(l.wSent)/100, 1) * paceLossWeight * (loss - l.lossAvg)
		if !l.wLimited {
			return
		}
		switch {
		case l.lossAvg > paceBackoffLoss:
			l.rate = math.Max(l.rate*paceBackoff, paceMinRate)
		case l.lossAvg < paceGrowLoss:
			l.good = math.Max(l.good, l.rate)
			if l.rate < l.good*0.95 {
				l.rate = math.Min(l.rate*paceRecover, l.good)
			} else {
				l.rate *= paceGrow
			}
			l.rate = math.Min(l.rate, paceMaxRate)
		}
		return
	}
	if l.wGot == 0 {
		// Nothing came back. A window whose pieces are already marked lost
		// (the lane missed everything for a round trip), or one where
		// nothing has been delivered for paceNoDelivery, must drop to the
		// probe rate instead of pouring the old rate into a failing path.
		lostAll := l.wSent >= 8 && l.wLost*2 >= l.wSent
		stale := l.wSent >= 8 && (l.deliveredAt.IsZero() || now.Sub(l.deliveredAt) > paceNoDelivery)
		if lostAll || stale {
			l.rate = math.Min(l.rate, paceMinBadRate)
		}
		return
	}
	// wSent is at least paceMinSamples in a short window and about a second
	// of pieces in a long one; scale the weight by the sample count so a
	// slow lane (a few dozen pieces a second) learns loss in a few windows
	// instead of dozens.
	l.lossAvg += math.Min(float64(l.wSent)/20, 1) * paceLossWeight * (loss - l.lossAvg)
	if !l.wLimited {
		return // the lane sent less than its rate: nothing learned about it
	}
	switch {
	case l.lossAvg > paceBackoffLoss:
		if l.rate <= paceMinBadRate && l.lossAvg < paceBadLoss && loss < paceBadLoss {
			// The lane was crawling from a bad spell but the recent windows
			// are no longer near-total loss: return to the ordinary floor
			// instead of staying at the probe rate forever.
			l.rate = paceMinRate
			return
		}
		step, floor := paceBackoff, paceMinRate
		if l.lossAvg > paceBadLoss && loss >= paceBadLoss {
			step, floor = paceBackoffHard, paceMinBadRate
		}
		l.rate = math.Max(l.rate*step, math.Min(floor, l.rate))
	case l.lossAvg < paceGrowLoss && loss < paceBackoffLoss:
		l.good = math.Max(l.good, l.rate)
		if l.rate < l.good*0.95 {
			l.rate = math.Min(l.rate*paceRecover, l.good)
		} else {
			l.rate *= paceGrow
		}
		l.rate = math.Min(l.rate, paceMaxRate)
	}
}

// full: past the SFU's ramp, not losing heavily, and held back by its rate
// within the last second - the lane carries what the SFU lets it, at
// whatever rate that is. (Pacing keeps a lane's loss around
// paceBackoffLoss, so the bound sits above it.)
func (l *laneState) full(now time.Time) bool {
	return l.started && l.rampUntil.IsZero() && l.lossAvg < 1.5*paceBackoffLoss && now.Sub(l.limitedAt) < time.Second
}

// tick closes the pacing window and folds the last second into the loss
// figure.
func (l *laneState) tick(now time.Time) {
	if !l.started {
		return
	}
	if el := now.Sub(l.wAt); el >= paceWindow && (l.wSent >= paceMinSamples || el >= paceMaxWindow) {
		if float64(l.wSent)/el.Seconds() >= paceBusyRate {
			if l.busyAt.IsZero() || now.Sub(l.busyAt) > paceIdle+el {
				if paceFixed <= 0 && l.probes() {
					l.rampUntil = now.Add(paceRamp)
				}
			}
			l.busyAt = now
		}
		if l.wLimited {
			l.limitedAt = now
		}
		if l.wSent > 0 {
			loss := float64(l.wLost) / float64(l.wSent)
			if !l.rampUntil.IsZero() {
				switch {
				case l.wGot*5 >= l.wSent*3:
					// The far end took most of the probe: the lane works,
					// lift the ramp cap.
					l.rampUntil = time.Time{}
					l.pace(loss, now)
				case !now.Before(l.rampUntil):
					// The ramp window is over without a clean enough probe.
					// Only a lane that delivered little (under half) has to
					// crawl; a moderate loss is left to the ordinary pacing
					// so it settles at paceMinRate instead of the crawl floor.
					l.rampUntil = time.Time{}
					if l.wGot*2 < l.wSent || loss > paceBadLoss {
						l.rate = math.Min(l.rate, paceMinBadRate)
					}
					l.pace(loss, now)
				}
			} else {
				l.pace(loss, now)
			}
		}
		l.wSent, l.wLost, l.wGot, l.wLimited, l.wAt = 0, 0, 0, false, now
	}
	if now.Sub(l.statAt) >= time.Second {
		if l.sent >= 20 {
			l.loss = float64(l.lost) / float64(l.sent)
		}
		l.sent, l.lost, l.statAt = 0, 0, now
	}
}
