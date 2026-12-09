package yandex

import (
	"time"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// A lane can be up, be subscribed to a peer that publishes, and still receive
// nothing: the SFU stops forwarding a participant's media to a subscriber it
// made earlier, its WebSocket keeps answering, and the peer's slots name the
// lane - so nothing in the transport asks the SFU again. Measured 2026-12-05
// (two of six lanes died that way) and again 2026-12-09 (a fresh client
// against a VPS: exit's lanes tx ~30 RTP/s with the SFU reporting no loss, the
// client's lanes received two pieces in thirty seconds and the client's own
// pieces were given up while the exit saw one RTP).
//
// The stripe's revive (striped_revive.go) only judges lanes whose pieces the
// peer takes none of, and a trickle of acks every ten seconds keeps it quiet.
// The media itself cannot be quiet like that: a peer lane publishes filler
// many times a second. So a group watches its own lanes: one whose target
// streams but sends no video for laneStallAfter joins the room again as a new
// participant (telemost_rejoin.go), which gives it fresh PeerConnections and
// a fresh place in the peer's slots. The cooldown bounds the churn - one new
// participant per lane per laneStallCooldown, never a storm.
var (
	laneStallAfter    = 9 * time.Second
	laneStallCooldown = 45 * time.Second
)

// reviveStalled joins the room again for every lane whose watched peer
// streams but whose media does not arrive. Called from recompute, which
// already holds no locks.
func (g *TelemostGroup) reviveStalled(lanes []*TelemostTransport, seen map[string]tmPart) {
	type dueLane struct {
		transport *TelemostTransport
		target    string
	}
	var due []dueLane
	for _, l := range lanes {
		ln := l.lane
		ln.mu.Lock()
		target, at := ln.target, ln.targetAt
		ln.mu.Unlock()
		if target == "" || l.receiving() {
			continue
		}
		// Only our own transports publish filler many times a second; a
		// real participant's camera can be quiet for seconds without the
		// SFU being at fault.
		p, ok := seen[target]
		if !ok || !p.streaming || p.gone || !p.tagged {
			continue
		}
		if time.Since(at) < laneStallAfter {
			continue
		}
		// The cooldown is per lane index, not per lane object: a rejoin
		// replaces the lane with a fresh one (a new participant), and the
		// fresh lane must not revive again right after its own 9 s.
		g.stallMu.Lock()
		recent := time.Since(g.revived[l.lane.index]) < laneStallCooldown
		if !recent {
			if g.revived == nil {
				g.revived = map[int]time.Time{}
			}
			g.revived[l.lane.index] = time.Now()
		}
		g.stallMu.Unlock()
		if recent {
			continue
		}
		due = append(due, dueLane{l, target})
	}
	for _, l := range due {
		if l.transport.lane == nil {
			continue
		}
		utils.Infof("[Telemost] lane %d: %q streams but nothing arrives for %s: joining the room again as a new participant",
			l.transport.lane.index, short(l.target), laneStallAfter)
		l.transport.ReviveLane(true)
	}
}
