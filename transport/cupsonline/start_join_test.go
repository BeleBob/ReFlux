package cupsonline

import (
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// A room slow to answer its join page must not hold the rooms that already
// joined: the first room's channel is up and carries traffic while the slow
// room is still being entered, well before its 3 s page answers.
func TestFirstRoomRunsWhileAnotherRoomJoinsSlowly(t *testing.T) {
	f := newFakeCups(t)
	cfg := fastConfig()
	exit := mustStart(t, "", false, cfg)
	waitFor(t, 5*time.Second, "exit up", func() bool { return allConnected(exit) })
	ids := exit.RoomUUIDs()
	slow := ids[1]
	f.locked(func() { f.pageDelay[slow] = 3 * time.Second })

	tr := NewCupsonlineTransport(clientList(exit), transport.DefaultConfig(), true)
	tr.config = cfg
	got := make(chan []byte, 16)
	tr.Receive(func(b []byte) { got <- append([]byte(nil), b...) })
	t.Cleanup(func() { tr.Stop() })
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- tr.Start() }()

	// The fast room is subscribed long before the slow room's page answers.
	waitFor(t, 2*time.Second, "first room subscribed", func() bool {
		return f.subscribers(ids[0]) >= 2
	})
	if n := f.subscribers(slow); n > 1 {
		t.Fatalf("slow room has %d subscribers before its page answered; want only the exit", n)
	}
	client := &peer{CupsonlineTransport: tr, got: got}
	deliver(t, exit, client, []byte("while second joins"), 2*time.Second)
	if took := time.Since(started); took >= 3*time.Second {
		t.Fatalf("first room took %v to connect and receive, past the slow page", took)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("start: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("start did not return after the slow room answered")
	}
}

// Start must return as soon as the first room is in, without waiting for
// the other rooms or the join deadline: a room whose page never answers
// must not hold the handshake.
func TestStartReturnsWithFirstRoomWhileAnotherIsSilent(t *testing.T) {
	f := newFakeCups(t)
	cfg := fastConfig()
	exit := mustStart(t, "", false, cfg)
	waitFor(t, 5*time.Second, "exit up", func() bool { return allConnected(exit) })
	ids := exit.RoomUUIDs()
	silent := ids[1]
	f.locked(func() { f.pageDelay[silent] = 30 * time.Second })

	tr := NewCupsonlineTransport(listFor(exit, []string{ids[0], silent}), transport.DefaultConfig(), true)
	tr.config = cfg
	got := make(chan []byte, 16)
	tr.Receive(func(b []byte) { got <- append([]byte(nil), b...) })
	t.Cleanup(func() { tr.Stop() })
	started := time.Now()
	done := make(chan error, 1)
	go func() { done <- tr.Start() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("start: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Start did not return with the first room while the second was silent")
	}
	if took := time.Since(started); took >= roomJoinDeadline {
		t.Fatalf("Start took %v; want it back before the %v deadline", took, roomJoinDeadline)
	}
	if n := f.subscribers(silent); n > 1 {
		t.Fatalf("silent room has %d subscribers while its page is silent; want only the exit", n)
	}
	// The joined room carries traffic right after Start returned.
	waitFor(t, 2*time.Second, "first room subscribed", func() bool {
		return f.subscribers(ids[0]) >= 2
	})
	client := &peer{CupsonlineTransport: tr, got: got}
	deliver(t, exit, client, []byte("only the first room"), 2*time.Second)
}
