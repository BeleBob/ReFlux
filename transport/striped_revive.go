package transport

import (
	"encoding/binary"
	"time"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// A lane can go one-way without saying so: its link stays up, it keeps taking
// what this side puts on it, and nothing of that ever reaches the peer. Two
// of a phone's four cups.online rooms did that for a whole session - the
// phone's per-lane figures read r0 on both while the other two carried
// ~95 KB/s, and the same rooms from another machine at the same time
// delivered on all four, so neither the rooms nor the far side were at fault.
// The stripe hides it (the pieces go again on the lanes that work) at the
// price of most of the throughput and a retransmission timeout per piece.
//
// Neither side can see this alone: the sender's lane looks fine, and the
// receiver cannot tell a lane the sender is not using from one whose pieces
// never arrive. So each side appends to its acks how many pieces it has taken
// off each lane (withLaneCounts), and the sender compares that with what it
// put there: a lane it keeps filling and the peer never hears from is
// one-way, and its carrier is asked to put the link back up - first a
// reconnect, then, if it stays dead, the expensive way.
//
// The counts ride the acks, which flow anyway, and sit behind the runs an ack
// names, where a peer from before this change never looks; a peer that never
// sends them leaves this side doing nothing, as before. Lane indices are the
// same on both ends (a cups room list is joined in the order the exit packed
// it, and a grown lane is mirrored), and a report for another number of lanes
// is ignored.

// LaneReviver is a lane whose carrier can put its link back up. hard asks for
// the expensive way (re-entering the room with fresh credentials) instead of
// a reconnect.
type LaneReviver interface {
	ReviveLane(hard bool)
}

// laneCountsMagic marks the ack trailer: one byte, then the number of lanes,
// then that many 4-byte counts, big-endian.
const laneCountsMagic = 0xAC

var (
	// laneQuietCheck is how often the lanes are sampled during a window
	// (to catch peer counts moving and the peak pieces in flight).
	laneQuietCheck = 5 * time.Second
	// laneQuietFor is the length of one silence window. Each window is
	// judged one window later so acks for pieces sent at its end have a
	// full window to arrive, so a one-way lane is revived between one and
	// two windows after it goes quiet (15-30 s here, 450-900 ms in tests).
	laneQuietFor = 15 * time.Second
	// laneQuietCooldown is the least time between two revivals of one lane:
	// re-entering a room costs page loads, and a storm of those is how an IP
	// gets rate-limited.
	laneQuietCooldown = time.Minute
	// laneQuietBusy is the least number of pieces put on a lane during one
	// window, or seen in flight on it during the window, for the peer
	// hearing none of them to mean anything. When the far end has acked
	// nothing at all for farSilentAfter, one piece is enough (see
	// reviveLoop).
	laneQuietBusy = uint64(8)
)

// withLaneCounts appends this side's per-lane piece counts to an ack.
func (s *StripedTransport) withLaneCounts(ack []byte) []byte {
	lanes, _ := s.snapshotLanes()
	n := min(len(lanes), maxStripeLanes)
	if n < 2 || len(ack) < ackHeader {
		return ack
	}
	ack = append(ack, laneCountsMagic, byte(n))
	for i := 0; i < n; i++ {
		ack = binary.BigEndian.AppendUint32(ack, uint32(s.laneRecv[i].Load()))
	}
	return ack
}

// takeLaneCounts keeps the counts an ack carries, if it carries any.
func (s *StripedTransport) takeLaneCounts(ack []byte) {
	at := ackHeader + 6*int(ack[9])
	if len(ack) < at+2 || ack[at] != laneCountsMagic {
		return
	}
	n := int(ack[at+1])
	if n < 2 || n > maxStripeLanes || len(ack) < at+2+4*n {
		return
	}
	got := make([]uint32, n)
	for i := range got {
		got[i] = binary.BigEndian.Uint32(ack[at+2+4*i:])
	}
	s.peerGotMu.Lock()
	s.peerGot = got
	s.peerGotMu.Unlock()
}

// peerGotCounts is the far side's last counts, or nil when it has sent none
// or counts a different number of lanes.
func (s *StripedTransport) peerGotCounts(lanes int) []uint32 {
	s.peerGotMu.Lock()
	defer s.peerGotMu.Unlock()
	if len(s.peerGot) != lanes {
		return nil
	}
	return append([]uint32(nil), s.peerGot...)
}

// piecesPerLane is how many pieces have left on each lane, retransmissions
// included: what the far side should have taken off it.
func (q *sender) piecesPerLane(n int) []uint64 {
	sent, _ := q.laneSendState(n)
	return sent
}

// laneSendState returns, per lane, total pieces sent (laneTx) and pieces
// still in flight on that lane (laneTx - laneAck).
func (q *sender) laneSendState(n int) (sent, flight []uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	sent = make([]uint64, n)
	flight = make([]uint64, n)
	for i := 0; i < n && i < maxStripeLanes; i++ {
		sent[i] = q.laneTx[i]
		flight[i] = q.laneTx[i] - q.laneAck[i]
	}
	return sent, flight
}

// isFarSilent reports whether the far end has acked nothing at all for
// farSilentAfter (see sender.farSilent).
func (q *sender) isFarSilent(now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.farSilent(now)
}

// reviveSettings is read where the stripe is started, not in the loop, so a
// test that shortens the waits never races it.
type reviveSettings struct {
	every, silence, cooldown time.Duration
	busy                     uint64
}

func newReviveSettings() reviveSettings {
	return reviveSettings{laneQuietCheck, laneQuietFor, laneQuietCooldown, laneQuietBusy}
}

// reviveLoop runs while the stripe does.
func (s *StripedTransport) reviveLoop(cfg reviveSettings) {
	if lanes, _ := s.snapshotLanes(); len(lanes) < 2 {
		return // one lane carries everything or nothing; there is nothing to revive
	}
	// winSent, peak and carried track the window being filled; prevPut,
	// prevPeak and prevCarried hold the window before it, which is the one
	// judged: acks for pieces sent near the end of a window can only arrive
	// a round trip later, so judging the window immediately would flag a
	// healthy lane fed in its last moment.
	var (
		theirs      [maxStripeLanes]uint32
		winSent     [maxStripeLanes]uint64
		peak        [maxStripeLanes]uint64
		carried     [maxStripeLanes]bool
		prevPut     [maxStripeLanes]uint64
		prevPeak    [maxStripeLanes]uint64
		prevCarried [maxStripeLanes]bool
		kicks       [maxStripeLanes]int
		kicked      [maxStripeLanes]time.Time
		havePrev    bool
	)
	tick := time.NewTicker(cfg.every)
	defer tick.Stop()
	window := time.Now()
	for {
		select {
		case <-s.done:
			return
		case <-tick.C:
		}
		// The stripe may have grown a lane since the last check.
		lanes, _ := s.snapshotLanes()
		n := min(len(lanes), maxStripeLanes)
		sent, flight := s.snd.laneSendState(n)
		peer := s.peerGotCounts(n)
		now := time.Now()
		for i := 0; i < n; i++ {
			if peer == nil {
				carried[i] = true // a peer that says nothing: as before this change
				continue
			}
			// The peer's count only grows; an ack that arrives out of order
			// (acks ride lanes with different round trips) must not read as
			// progress.
			up := int32(peer[i] - theirs[i])
			theirs[i] = peer[i]
			if up > 0 {
				carried[i], kicks[i] = true, 0
				continue
			}
			if flight[i] > peak[i] {
				peak[i] = flight[i]
			}
		}
		if now.Sub(window) < cfg.silence {
			continue
		}
		// The window is over. Judge the previous window now that its pieces
		// have had a full window for their acks to come back: a lane this
		// side kept putting pieces on - newly sent ones (prevPut[i]) or
		// ones still in flight on it (prevPeak[i]) - and the peer took none
		// of them off in either window is one-way, and its carrier is asked
		// to put the link back up. Counting over the whole window is what
		// makes this hold: a lane whose delay window is full takes no new
		// pieces for a round trip or two, a lane the sender has given up on
		// only gets a probe now and then, and a single check (or several in
		// a row) sees nothing (issue #121, 2026-11-30: an exit's lanes sat
		// DEAD for hours while the peer reported none of them).
		if havePrev {
			busy := cfg.busy
			if s.snd.isFarSilent(now) {
				// The far end has acked nothing at all for farSilentAfter:
				// the sender no longer resends and every lane's peer count
				// stands still. A lane with even one piece put on it and
				// none taken off is stuck, and a single piece is enough to
				// ask its carrier to put it back up - without sending
				// another byte on it.
				busy = 1
			}
			for i := 0; i < n; i++ {
				if prevCarried[i] || carried[i] {
					continue // the peer took pieces off it: the lane carries
				}
				outstanding := max(prevPut[i], prevPeak[i])
				if outstanding < busy {
					continue
				}
				rev, ok := lanes[i].(LaneReviver)
				if !ok || !lanes[i].IsConnected() || now.Sub(kicked[i]) < cfg.cooldown {
					continue
				}
				hard := kicks[i] > 0
				if hard {
					utils.Infof("[STRIPE] lane %d: %d piece(s) outstanding and the peer still takes none of them: re-entering it", i, outstanding)
				} else {
					utils.Infof("[STRIPE] lane %d: %d piece(s) outstanding and the peer has taken none of them for %s: reconnecting it", i, outstanding, cfg.silence)
				}
				rev.ReviveLane(hard)
				kicks[i]++
				kicked[i] = now
			}
		}
		for i := 0; i < n; i++ {
			prevPut[i], prevPeak[i], prevCarried[i] = sent[i]-winSent[i], peak[i], carried[i]
			peak[i], carried[i], winSent[i] = 0, false, sent[i]
		}
		havePrev = true
		window = now
	}
}
