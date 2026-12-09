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
	oldAfter, oldCooldown := laneStallAfter, laneStallCooldown
	laneStallAfter, laneStallCooldown = 100*time.Millisecond, time.Hour
	t.Cleanup(func() { laneStallAfter, laneStallCooldown = oldAfter, oldCooldown })

	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 2, false, transport.DefaultConfig())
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
