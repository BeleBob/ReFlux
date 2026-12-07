package transport

import (
	"sync"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// A control message with no acknowledgement of its own (the exit's
// ConfigOffer) rides one carrier with SendControl, so a carrier that carries
// one way loses it - and a channel whose documents changed never tells the
// phone. SendControlEverywhere puts it on every carrier the peer is heard on.
func TestSendControlEverywhereReachesAOneWayPeer(t *testing.T) {
	client, exit, _, ew := linkedSessions(t, "direct", "yandex")
	var mu sync.Mutex
	var got []control.Subtype
	client.SetControlHandler(func(sub control.Subtype, _ []byte) {
		mu.Lock()
		got = append(got, sub)
		mu.Unlock()
	})
	startPair(t, client, exit)
	// The exit's frames on the preferred carrier never arrive; its pings on
	// the other still do, so both carriers count as heard on the exit.
	blackhole(ew["direct"])
	for i := 0; i < 50; i++ {
		time.Sleep(10 * time.Millisecond)
		if got := heardNames(exit); len(got) == 2 {
			break
		}
	}
	if got := heardNames(exit); len(got) != 2 {
		t.Fatalf("the exit hears the client on %v, want both carriers", got)
	}

	body, _ := (&control.ConfigOffer{Version: 7}).Encode()
	deadline := time.Now().Add(2 * time.Second)
	for {
		if err := exit.SendControlEverywhere(control.SubtypeConfigOffer, body); err != nil {
			t.Fatalf("send: %v", err)
		}
		start := time.Now()
		for time.Since(start) < 100*time.Millisecond {
			mu.Lock()
			seen := len(got)
			mu.Unlock()
			if seen > 0 {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		if time.Now().After(deadline) {
			t.Fatal("the offer never arrived over the carrier that works")
		}
	}
}

// heardNames lists the carriers the peer was heard on, in the Session's order.
func heardNames(s *Session) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, name := range s.order {
		if l := s.links[name]; s.heardLocked(l) {
			out = append(out, name)
		}
	}
	return out
}
