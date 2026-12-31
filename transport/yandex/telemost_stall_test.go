package yandex

import (
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// A lane whose watched peer streams but whose media never arrives joins the
// room again as a new participant: the SFU stopped forwarding to its old
// subscription, and only fresh PeerConnections and a fresh place in the
// peer's slots bring the media back (2026-12-09, a fresh client against a
// VPS: the subscription was set, the peer published, nothing arrived).
func TestTelemostStalledLaneRejoins(t *testing.T) {
	f := newFakeTelemost(t)

	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 2, false, transport.DefaultConfig())
	g.SetStall(100*time.Millisecond, time.Hour)
	swaps := make(chan transport.Transport, 4)
	g.SetSwapHook(func(idx int, l transport.Transport) { swaps <- l })
	for _, l := range g.Lanes() {
		if err := l.(*TelemostTransport).Start(); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		for _, l := range g.Lanes() {
			_ = l.Stop()
		}
	})

	deadline := time.Now().Add(3 * time.Second)
	for len(f.helloList()) < 2 {
		if time.Now().After(deadline) {
			t.Fatalf("the lanes never said hello: %v", f.helloList())
		}
		time.Sleep(10 * time.Millisecond)
	}

	tag := laneTag{role: "exit", group: "deadbeef", start: time.Now().UnixMilli(), index: 0}
	f.describe(participantName+tag.hidden(), true)

	select {
	case nl := <-swaps:
		if nl == nil {
			t.Fatal("a nil lane was swapped in")
		}
		t.Cleanup(func() { _ = nl.Stop() })
	case <-time.After(8 * time.Second):
		t.Fatalf("the stalled lane did not join again; hellos: %v", f.helloList())
	}
}

// One rejoin per lane index per 20 s (9 s after the stall is noticed): fast
// enough to recover a lane in seconds, slow enough not to pile up ghosts.
func TestTelemostStallDefaults(t *testing.T) {
	if laneStallAfter != 9*time.Second {
		t.Errorf("laneStallAfter = %v, want 9s", laneStallAfter)
	}
	if laneStallCooldown != 20*time.Second {
		t.Errorf("laneStallCooldown = %v, want 20s", laneStallCooldown)
	}
	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 2, false, transport.DefaultConfig())
	t.Cleanup(g.StopGroup)
	g.mu.Lock()
	after, cooldown := g.stallAfter, g.stallCooldown
	g.mu.Unlock()
	if after != laneStallAfter || cooldown != laneStallCooldown {
		t.Errorf("group defaults = %v / %v, want %v / %v", after, cooldown, laneStallAfter, laneStallCooldown)
	}
}
