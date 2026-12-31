package transport

import (
	"math/rand"
	"sync/atomic"
	"testing"
	"time"
)

// simLane drives a laneState at 50 ms steps, optionally delivering a share of
// the pieces, and returns the lane state and the pieces sent.
func simLane(seconds float64, deliver func(seq int) bool) (*laneState, int) {
	l := &laneState{}
	return l, simLaneState(l, seconds, deliver)
}

// simLaneState is simLane over a lane the caller set up (options, window).
func simLaneState(l *laneState, seconds float64, deliver func(seq int) bool) int {
	t0 := time.Now()
	now := t0
	sent := 0
	steps := int(seconds / 0.05)
	for i := 1; i <= steps; i++ {
		now = t0.Add(time.Duration(i) * 50 * time.Millisecond)
		n := l.allow(now)
		if n > 0 {
			l.sentN(n, true, now)
			for k := 0; k < n; k++ {
				if deliver == nil || deliver(sent) {
					l.got(now)
				} else {
					l.lostOne()
				}
				sent++
			}
		}
		l.tick(now)
	}
	return sent
}

// A fresh lane probes at paceRampRate (about two dozen pieces a second), not at
// its full rate, until a window shows the far end taking most of it; a clean
// lane then gets its full rate back.
func TestLaneProbesAtRampRateUntilConfirmed(t *testing.T) {
	if !pacingOn {
		t.Skip("pacing off")
	}
	oldFixed := paceFixed
	paceFixed = 0
	defer func() { paceFixed = oldFixed }()

	// First half second: the probe rate only (24/s plus the 3-piece token
	// burst), not 1200/s.
	l := &laneState{}
	t0 := time.Now()
	now := t0
	sent := 0
	for i := 1; i <= 10; i++ {
		now = t0.Add(time.Duration(i) * 50 * time.Millisecond)
		n := l.allow(now)
		if n > 0 {
			l.sentN(n, true, now)
			sent += n
			for k := 0; k < n; k++ {
				l.got(now)
			}
		}
		l.tick(now)
	}
	if sent > 25 {
		t.Fatalf("sent %d pieces in the first 0.5 s, want the ~24/s ramp probe", sent)
	}
	if l.rampUntil.IsZero() {
		t.Fatal("ramp lifted before a whole window was measured")
	}

	// Let the clean window close: the ramp lifts and the lane returns to its
	// full rate (up to the token burst).
	for i := 11; i <= 30; i++ {
		now = t0.Add(time.Duration(i) * 50 * time.Millisecond)
		n := l.allow(now)
		if n > 0 {
			l.sentN(n, true, now)
			for k := 0; k < n; k++ {
				l.got(now)
			}
		}
		l.tick(now)
	}
	if !l.rampUntil.IsZero() {
		t.Fatalf("ramp still on after a clean window (rate %v)", l.rate)
	}
	sent = 0
	for i := 0; i < 4; i++ { // 200 ms at full rate
		now = now.Add(50 * time.Millisecond)
		n := l.allow(now)
		if n > 0 {
			l.sentN(n, true, now)
			sent += n
		}
	}
	if sent < 40 {
		t.Fatalf("sent only %d pieces in 200 ms after the ramp lifted (rate %v)", sent, l.rate)
	}
}

// A lane losing almost everything must not keep sending at its old rate: after
// the ramp window it crawls at paceMinBadRate, so an 88%-loss lane offers about
// a dozen good pieces a second, not hundreds of sends per delivered byte.
func TestLaneCrawlsWhenItLosesMostOfWhatItSends(t *testing.T) {
	if !pacingOn {
		t.Skip("pacing off")
	}
	oldFixed := paceFixed
	paceFixed = 0
	defer func() { paceFixed = oldFixed }()

	l, sent := simLane(10, func(seq int) bool { return seq%8 == 0 }) // 88% lost
	if sent > 400 {
		t.Fatalf("a lane losing 88%% sent %d pieces in 10 s, want the 24/s crawl", sent)
	}
	if l.rate > paceMinBadRate+0.01 {
		t.Fatalf("rate after heavy loss = %v, want <= %v", l.rate, paceMinBadRate)
	}
	if !l.rampUntil.IsZero() {
		t.Fatal("ramp not over after 10 s")
	}
	// And it keeps crawling while the loss stays out of the probe's range.
	now := time.Now()
	var after int
	for i := 0; i < 20; i++ { // 1 s
		now = now.Add(50 * time.Millisecond)
		n := l.allow(now)
		if n > 0 {
			l.sentN(n, true, now)
			after += n
			for k := 0; k < n; k++ {
				if seq := i*30 + k; seq%8 == 0 {
					l.got(now)
				} else {
					l.lostOne()
				}
			}
		}
		l.tick(now)
	}
	if after > 60 {
		t.Fatalf("a lane still losing 88%% sent %d pieces in a second, want ~24", after)
	}
}

// A delay-windowed lane (LaneWindow) is reliable: heavy "loss" there is a late
// ack, not the SFU dropping the stream. It keeps the ordinary floor and never
// uses the ramp probe, so a busy queue does not pin it at the 24/s crawl.
func TestWindowedLaneDoesNotCrawlOnHeavyLoss(t *testing.T) {
	if !pacingOn {
		t.Skip("pacing off")
	}
	oldFixed := paceFixed
	paceFixed = 0
	defer func() { paceFixed = oldFixed }()

	l := &laneState{winOn: true}
	sent := simLaneState(l, 10, func(seq int) bool { return seq%8 == 0 }) // 88% marked lost
	if !l.rampUntil.IsZero() {
		t.Fatal("a delay-windowed lane started the ramp probe")
	}
	if l.rate < paceMinRate-0.01 {
		t.Fatalf("rate after heavy loss = %v, want >= %v", l.rate, paceMinRate)
	}
	if sent < 500 {
		t.Fatalf("a delay-windowed lane sent only %d pieces in 10 s, want the ordinary rate", sent)
	}
}

// Moderate loss is not a dead lane: ordinary pacing backs off to paceMinRate
// and grows there, instead of being mistaken for an almost dead lane and
// sticking at the 24/s crawl.
func TestLaneWithModerateLossSettlesAtMinRateNotCrawl(t *testing.T) {
	if !pacingOn {
		t.Skip("pacing off")
	}
	oldFixed := paceFixed
	paceFixed = 0
	defer func() { paceFixed = oldFixed }()

	for _, lost := range []int{4, 2} { // 25% and 50% of the pieces lost
		l, sent := simLane(10, func(seq int) bool { return seq%lost != 0 })
		if l.rate < paceMinRate-0.01 {
			t.Fatalf("a lane losing 1/%d stayed at rate %v, want >= %v", lost, l.rate, paceMinRate)
		}
		if sent < 500 {
			t.Fatalf("a lane losing 1/%d sent only %d pieces in 10 s", lost, sent)
		}
	}
}

// A pause of a few seconds between bursts on a weak link must not restart the
// 8 s SFU ramp every time: only an idle spelling longer than paceIdle does.
func TestLaneDoesNotRestartRampAfterShortPauses(t *testing.T) {
	if !pacingOn {
		t.Skip("pacing off")
	}
	oldFixed := paceFixed
	paceFixed = 0
	defer func() { paceFixed = oldFixed }()

	l, _ := simLane(2, nil) // clean lane, ramp lifted, full rate
	if !l.rampUntil.IsZero() {
		t.Fatalf("ramp not lifted on a clean lane: rate %v", l.rate)
	}
	now := time.Now()
	busy := func(d time.Duration, deliver func(int) bool) {
		end := now.Add(d)
		for now.Before(end) {
			now = now.Add(50 * time.Millisecond)
			n := l.allow(now)
			if n > 0 {
				l.sentN(n, true, now)
				for k := 0; k < n; k++ {
					if deliver == nil || deliver(k) {
						l.got(now)
					} else {
						l.lostOne()
					}
				}
			}
			l.tick(now)
		}
	}
	// Set busyAt into the recent past, as a real busy period does.
	busy(300*time.Millisecond, nil)
	if l.rampUntil.IsZero() == false {
		t.Fatal("a busy window restarted the ramp within paceIdle")
	}
	// A 3 s pause: a packet burst after it must not start the ramp again.
	for i := 0; i < 60; i++ {
		now = now.Add(50 * time.Millisecond)
		l.tick(now)
	}
	busy(300*time.Millisecond, nil)
	if !l.rampUntil.IsZero() {
		t.Fatalf("ramp restarted after a 3 s pause: rate %v", l.rate)
	}
	// A long idle (over paceIdle) is followed by the ramp again.
	for i := 0; i < int((paceIdle+2*time.Second)/(50*time.Millisecond)); i++ {
		now = now.Add(50 * time.Millisecond)
		l.tick(now)
	}
	busy(300*time.Millisecond, func(k int) bool { return k%2 == 0 }) // half delivered: no instant confirm
	if l.rampUntil.IsZero() {
		t.Fatalf("no ramp after an idle longer than %v", paceIdle)
	}
	before := l.allow(now.Add(100 * time.Millisecond))
	if before > 12 {
		t.Fatalf("allow = %d pieces 100 ms into the ramp, want the probe rate", before)
	}
}

func newDupSender() *sender {
	q := &sender{}
	q.init()
	q.srtt = 100 * time.Millisecond
	q.pieceBytes = 1000
	q.low = 1
	now := time.Now()
	for seq := uint32(1); seq <= 4; seq++ {
		q.ring[seq%txRingSize] = txEntry{seq: seq, buf: []byte{byte(seq)}, ok: true, at: now.Add(-time.Second), lane: 0}
		q.seq = seq
	}
	return q
}

// Spare copies only go onto a healthy lane (under paceGrowLoss loss) and only
// one per tick, never one per overdue piece.
func TestDuplicatesOnlyOnAHealthyLaneAndOnePerTick(t *testing.T) {
	now := time.Now()
	healthy := func() *sender {
		q := newDupSender()
		q.lane[1] = laneState{started: true, deliveredAt: now, loss: 0, lossAvg: 0}
		return q
	}
	if out := healthy().duplicates(1, 12, now, nil); len(out) != 1 {
		t.Fatalf("duplicates on a healthy lane = %d, want exactly 1 per tick", len(out))
	}
	lossyAvg := newDupSender()
	lossyAvg.lane[1] = laneState{started: true, deliveredAt: now, loss: 0, lossAvg: 0.2}
	if out := lossyAvg.duplicates(1, 12, now, nil); len(out) != 0 {
		t.Fatalf("duplicates with averaged loss 20%% = %d, want 0", len(out))
	}
	lossyNow := newDupSender()
	lossyNow.lane[1] = laneState{started: true, deliveredAt: now, loss: 0.15, lossAvg: 0}
	if out := lossyNow.duplicates(1, 12, now, nil); len(out) != 0 {
		t.Fatalf("duplicates with this-second loss 15%% = %d, want 0", len(out))
	}
	stale := newDupSender()
	stale.lane[1] = laneState{started: true, deliveredAt: now.Add(-3 * time.Second)}
	if out := stale.duplicates(1, 12, now, nil); len(out) != 0 {
		t.Fatalf("duplicates with no delivery for 3 s = %d, want 0", len(out))
	}
	ramping := newDupSender()
	ramping.lane[1] = laneState{started: true, deliveredAt: now, rampUntil: now.Add(time.Second)}
	if out := ramping.duplicates(1, 12, now, nil); len(out) != 0 {
		t.Fatalf("duplicates while the lane is ramping = %d, want 0", len(out))
	}
}

// Keep-warm copies for a dead lane stop once it is losing half or more of what
// is sent on it: repeating other lanes' bytes into a failing path is waste.
func TestCopiesStopWhenTheLaneLosesHalf(t *testing.T) {
	now := time.Now()
	dead := func(loss, lossAvg float64) *sender {
		q := newDupSender()
		q.lane[0] = laneState{started: true, deliveredAt: now}
		q.lane[1] = laneState{
			started: true, unanswered: 30, deliveredAt: now.Add(-time.Second),
			loss: loss, lossAvg: lossAvg, rate: 1440, tokens: 100, tokenAt: now, wAt: now,
		}
		return q
	}
	if out := dead(0.8, 0.8).pull(1, 12, now); len(out) != 0 {
		t.Fatalf("copies into a lane losing 80%% = %d, want 0", len(out))
	}
	if out := dead(0.2, 0.2).pull(1, 12, now); len(out) == 0 {
		t.Fatal("no keep-warm copies into a dead lane that loses little")
	}
}

type countingLane struct {
	Transport
	sent atomic.Int64
}

func (l *countingLane) Send(b []byte) error {
	l.sent.Add(1)
	return l.Transport.Send(b)
}

// Through a whole stripe: a lane that drops 88% of what it is sent is offered
// about the probe rate, while a clean lane still gets its full rate.
func TestStripedLossyLaneDoesNotFlood(t *testing.T) {
	if raceEnabled {
		t.Skip("a pacing measurement: meaningless under the race detector")
	}
	if !pacingOn {
		t.Skip("pacing off")
	}
	oldFixed := paceFixed
	paceFixed = 0
	defer func() { paceFixed = oldFixed }()

	run := func(loss float64) int64 {
		var aLanes, bLanes []Transport
		for i := 0; i < 1; i++ {
			a := &lossyLane{loss: loss, delay: 10 * time.Millisecond, rnd: rand.New(rand.NewSource(1))}
			b := &lossyLane{loss: loss, delay: 10 * time.Millisecond, rnd: rand.New(rand.NewSource(2))}
			a.peer, b.peer = b, a
			cl := &countingLane{Transport: a}
			aLanes = append(aLanes, cl)
			bLanes = append(bLanes, b)
		}
		A, B := NewStripedTransport(aLanes), NewStripedTransport(bLanes)
		B.Receive(func([]byte) {})
		if err := A.Start(); err != nil {
			t.Fatal(err)
		}
		if err := B.Start(); err != nil {
			t.Fatal(err)
		}
		defer A.Stop()
		defer B.Stop()
		stop := time.Now().Add(3 * time.Second)
		for time.Now().Before(stop) {
			_ = A.Send(make([]byte, 200))
			time.Sleep(2 * time.Millisecond)
		}
		return aLanes[0].(*countingLane).sent.Load()
	}

	lossy := run(0.88)
	if lossy > 150 {
		t.Fatalf("an 88%%-loss lane was sent %d pieces in 3 s, want ~72 (24/s)", lossy)
	}
	clean := run(0)
	if clean < 500 {
		t.Fatalf("a clean lane was sent only %d pieces in 3 s, want its full rate", clean)
	}
}
