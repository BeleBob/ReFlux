package transport

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
	"time"
)

// Issue #121: does a stripe get a one-way lane back on its own, without the
// session above it handshaking again? The watchdog (reviveLoop) only sees a
// lane that keeps getting pieces, and sender.pull gives a dead lane its
// probe piece only while another lane is alive (dead := ls.dead(now) &&
// q.othersAlive(i, now)) and only from queued data (nextPiece). Two
// situations look suspect: every lane going one-way at once, and a lane
// going one-way while nothing is queued. These tests drive both through the
// real stripe and watchdog with the helpers of striped_revive_test.go. They
// assert recovery; a failure names the lane that stayed silent, for how
// long, and what was put on it meanwhile.
//
// Deadlines below are deliberately generous (waitDeadline = 30 s). A short
// one trips for reasons that are not the transport misbehaving: the sender
// hands the queued frames to whichever lane's pump asks first, so a lane
// can wait seconds for its turn when the machine is busy (measured: one
// lane took 0 pieces in 5 s while another took 1878), and a shared CI
// runner under -race is slow to start goroutines at all. A long deadline
// costs nothing on an idle machine - the polls return as soon as the
// condition holds - and still fails cleanly when a lane is never revived
// or never carries.
const waitDeadline = 30 * time.Second

// stripePair is two stripes over reviveLanes, A sending to B, wired like
// TestStripedRevivesALaneThatStopsCarrying.
type stripePair struct {
	A, B *StripedTransport

	// ends are A's ends of the lanes: muting one stops A->B on it, while
	// B's acks still come back.
	ends []*reviveLane

	// stop ends the running stream (nil while none runs); done is closed
	// once it has.
	stop, done chan struct{}
}

func newStripePair(t *testing.T, lanes int, opts ...StripeOptions) *stripePair {
	t.Helper()
	p := &stripePair{}
	var aLanes, bLanes []Transport
	for i := 0; i < lanes; i++ {
		a, b := &reviveLane{}, &reviveLane{}
		a.peer, b.peer = b, a
		aLanes, bLanes = append(aLanes, a), append(bLanes, b)
		p.ends = append(p.ends, a)
	}
	p.A, p.B = NewStripedTransport(aLanes), NewStripedTransport(bLanes)
	for _, o := range opts {
		p.A.SetOptions(o)
		p.B.SetOptions(o)
	}
	p.B.Receive(func([]byte) {})
	if err := p.A.Start(); err != nil {
		t.Fatal(err)
	}
	if err := p.B.Start(); err != nil {
		p.A.Stop()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.stopStream()
		p.A.Stop()
		p.B.Stop()
	})
	return p
}

// startStream has A send a 400-byte frame every ~2 ms until stopStream.
func (p *stripePair) startStream() {
	p.stop, p.done = make(chan struct{}), make(chan struct{})
	stop, done := p.stop, p.done
	go func() {
		defer close(done)
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			case <-time.After(2 * time.Millisecond):
			}
			f := make([]byte, 400)
			binary.BigEndian.PutUint32(f, uint32(i))
			_ = p.A.Send(f)
		}
	}()
}

func (p *stripePair) stopStream() {
	if p.stop == nil {
		return
	}
	close(p.stop)
	<-p.done
	p.stop, p.done = nil, nil
}

// received is how many pieces B has taken off each lane.
func (p *stripePair) received() []uint64 {
	out := make([]uint64, len(p.ends))
	for i := range out {
		out[i] = p.B.laneRecv[i].Load()
	}
	return out
}

// sent is how many pieces A has put on each lane, resends included - what
// the watchdog compares with the peer's counts.
func (p *stripePair) sent() []uint64 { return p.A.snd.piecesPerLane(len(p.ends)) }

// waitCarry waits until B has taken a piece off every lane since from (a
// received() snapshot), and otherwise fails naming each lane that stayed
// silent.
func (p *stripePair) waitCarry(t *testing.T, within time.Duration, what string, from []uint64) {
	t.Helper()
	start, sentFrom := time.Now(), p.sent()
	for {
		got := p.received()
		var silent []int
		for i := range got {
			if got[i] <= from[i] {
				silent = append(silent, i)
			}
		}
		if len(silent) == 0 {
			return
		}
		if time.Since(start) >= within {
			sent := p.sent()
			var b strings.Builder
			for _, i := range silent {
				fmt.Fprintf(&b, "\n  lane %d stayed silent for %s: B took nothing off it (still %d), A put %d piece(s) on it meanwhile, revivals (true: hard) %v",
					i, time.Since(start).Round(time.Millisecond), got[i], sent[i]-sentFrom[i], p.ends[i].revivals())
			}
			t.Fatalf("waited %s for %s:%s", within, what, b.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitRevived waits until every lane has been revived at least once since
// they all went one-way at mutedAt (sentAtMute: sent() then).
func (p *stripePair) waitRevived(t *testing.T, within time.Duration, mutedAt time.Time, sentAtMute []uint64) {
	t.Helper()
	for {
		var never []int
		for i, e := range p.ends {
			if len(e.revivals()) == 0 {
				never = append(never, i)
			}
		}
		if len(never) == 0 {
			return
		}
		if time.Since(mutedAt) >= within {
			ss := p.A.snd.snapshot()
			sent, got := p.sent(), p.received()
			var b strings.Builder
			for _, i := range never {
				fmt.Fprintf(&b, "\n  lane %d one-way for %s and never revived: A put %d piece(s) on it since, %d in flight (win %.0f), B has taken %d off it in all",
					i, time.Since(mutedAt).Round(time.Millisecond), sent[i]-sentAtMute[i], ss.laneFlight[i], ss.laneWin[i], got[i])
			}
			t.Fatalf("waited %s for every one-way lane to be revived (checks every %s, %s of quiet, busy %d):%s",
				within, laneQuietCheck, laneQuietFor, laneQuietBusy, b.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// waitDrained waits until A has nothing queued and nothing in flight.
func (p *stripePair) waitDrained(t *testing.T, within time.Duration) {
	t.Helper()
	q := &p.A.snd
	var inflight, frames, rest int
	deadline := time.Now().Add(within)
	for time.Now().Before(deadline) {
		q.mu.Lock()
		inflight, frames, rest = int(q.seq+1-q.low), len(q.queue), len(q.cur)
		q.mu.Unlock()
		if inflight == 0 && frames == 0 && rest == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("waited %s for A to drain: %d piece(s) in flight, %d frame(s) queued, %d byte(s) of a frame left to cut",
		within, inflight, frames, rest)
}

// Every lane goes one-way at once. No lane is left alive to compare with,
// so sender.pull stops treating the dead lanes as dead (no probes, but no
// probe throttling either): they are filled like live lanes, and the
// watchdog should still see pieces going onto each that the peer never
// takes off. This pins down that the stripe revives all of them on its own
// - first with the cheap reconnect - and carries again.
func TestStripedRevivesWhenEveryLaneGoesOneWay(t *testing.T) {
	t.Cleanup(shortRevival(t))

	const lanes = 3
	p := newStripePair(t, lanes)
	p.startStream()
	p.waitCarry(t, waitDeadline, "every lane to carry", make([]uint64, lanes))

	mutedAt, sentAtMute := time.Now(), p.sent()
	for _, e := range p.ends {
		e.setMute(true)
	}
	p.waitRevived(t, waitDeadline, mutedAt, sentAtMute)
	for i, e := range p.ends {
		if e.revivals()[0] {
			t.Errorf("lane %d: the first revival was the hard re-entry, want the cheap reconnect", i)
		}
	}

	// reviveLane.ReviveLane puts delivery back, as the carrier's reconnect
	// does for real.
	p.waitCarry(t, waitDeadline, "the revived lanes to carry again", p.received())
}

// A lane goes one-way while the stripe is idle: everything sent has been
// acked and nothing is queued, so nothing - probes included - goes onto any
// lane and the watchdog has nothing to notice. Once data flows again, every
// lane must carry again, with one lane muted and with all.
func TestStripedLaneGoesOneWayWithAnEmptyQueue(t *testing.T) {
	const lanes = 3
	for _, c := range []struct {
		name  string
		muted []int
	}{
		{"one lane", []int{0}},
		{"every lane", []int{0, 1, 2}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Cleanup(shortRevival(t))

			p := newStripePair(t, lanes)
			p.startStream()
			p.waitCarry(t, waitDeadline, "every lane to carry", make([]uint64, lanes))
			p.stopStream()
			p.waitDrained(t, waitDeadline)

			muted := map[int]bool{}
			for _, i := range c.muted {
				muted[i] = true
				p.ends[i].setMute(true)
			}
			// Idle for longer than the watchdog's quiet period.
			time.Sleep(2 * laneQuietFor)
			for _, i := range c.muted {
				if r := p.ends[i].revivals(); len(r) > 0 {
					t.Logf("lane %d was revived %d time(s) while nothing went onto it", i, len(r))
				}
			}

			from := p.received()
			p.startStream()
			p.waitCarry(t, waitDeadline, "every lane to carry once data flows again", from)
			for i := 0; i < lanes; i++ {
				r := p.ends[i].revivals()
				switch {
				case muted[i] && len(r) > 0 && r[0]:
					t.Errorf("lane %d: the first revival was the hard re-entry, want the cheap reconnect", i)
				case !muted[i] && len(r) > 0:
					t.Errorf("lane %d was carrying and was revived %d time(s) anyway", i, len(r))
				}
			}
		})
	}
}

// Regression test for issue #121: with the per-lane delay window on (as
// cups.online runs it) and an RTO longer than the watchdog's check
// interval, a one-way lane fills its window and stops taking new pieces
// until the RTO frees it via detectLocked -> leftLaneLocked; with every
// lane one-way at once, dead := ls.dead(now) && q.othersAlive(i, now) is
// false too, so the 100 ms probe never runs either. A rate-only check
// reset quiet[i] on every tick with put == 0 and never revived the lane;
// counting pieces still in flight on the lane revives every lane promptly.
func TestStripedRevivesALaneWhenItsWindowIsFullAndItsRTOIsLong(t *testing.T) {
	t.Cleanup(shortRevival(t))

	const lanes = 3
	opts := StripeOptions{
		PieceBytes:    2036,
		DeadAfter:     3 * time.Second,
		NoDups:        true,
		InitRTO:       12 * time.Second,
		MinRTO:        12 * time.Second,
		MaxRTO:        24 * time.Second,
		NoPacing:      true,
		CodelTarget:   1500 * time.Millisecond,
		CodelInterval: 6 * time.Second,
		AckInterval:   100 * time.Millisecond,
		HoleDeadline:  10 * time.Second,
		LaneWindow:    true,
	}
	p := newStripePair(t, lanes, opts)
	p.startStream()
	p.waitCarry(t, waitDeadline, "every lane to carry", make([]uint64, lanes))

	mutedAt, sentAtMute := time.Now(), p.sent()
	for _, e := range p.ends {
		e.setMute(true)
	}
	p.waitRevived(t, waitDeadline, mutedAt, sentAtMute)
	for i, e := range p.ends {
		if e.revivals()[0] {
			t.Errorf("lane %d: the first revival was the hard re-entry, want the cheap reconnect", i)
		}
	}
}
