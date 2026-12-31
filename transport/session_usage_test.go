package transport

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// usageWire is a negotiationWire that records NotifyUsage calls, as a carrier
// whose idle park wakes on real IPv4 data does.
type usageWire struct {
	*negotiationWire
	usage atomic.Int32
}

func (w *usageWire) NotifyUsage() { w.usage.Add(1) }

// A session that comes up and carries its first real IPv4 data tells the
// carrier underneath (UsageNotifier) that the tunnel is in use; keepalive
// control traffic does not, so an idle tunnel stays parked.
func TestSessionNotifiesUsageOnDataOnly(t *testing.T) {
	wa := &usageWire{negotiationWire: &negotiationWire{}}
	wb := &usageWire{negotiationWire: &negotiationWire{}}
	wa.peer, wb.peer = wb.negotiationWire, wa.negotiationWire

	pa := PeerParameters{
		Capabilities: control.CapabilityIPv4 | control.CapabilityTCP |
			control.CapabilityUDP | control.CapabilityICMPErrors,
		MaxPacketSize: 1500,
	}
	client, err := NewSession(pa, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.AddTransport("primary", wa, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	pb := pa
	pb.MaxPacketSize = 1280
	server, err := NewSession(pb, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.AddTransport("primary", wb, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Stop(); _ = server.Stop() })

	got := make(chan []byte, 1)
	server.Receive(func(p []byte) { got <- append([]byte(nil), p...) })
	errs := make(chan error, 2)
	go func() { errs <- client.Start() }()
	go func() { errs <- server.Start() }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("handshake timeout")
		}
	}
	// Starting the session wakes parked lanes even before the first packet.
	eventually(t, "session start to announce usage", func() bool {
		return wa.usage.Load() > 0 && wb.usage.Load() > 0
	})
	wa.usage.Store(0)
	wb.usage.Store(0)

	if err := client.SendControl(control.SubtypeLinkPing, nil); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if wa.usage.Load() != 0 || wb.usage.Load() != 0 {
		t.Fatalf("control traffic notified usage: client=%d server=%d", wa.usage.Load(), wb.usage.Load())
	}

	if err := client.Send(testIPv4(1280, 17)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the IPv4 packet did not arrive")
	}
	deadline := time.Now().Add(2 * time.Second)
	for (wa.usage.Load() == 0 || wb.usage.Load() == 0) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if wa.usage.Load() == 0 || wb.usage.Load() == 0 {
		t.Fatalf("IPv4 data did not notify usage: client=%d server=%d", wa.usage.Load(), wb.usage.Load())
	}
}

// The first packet may go over one transport while another (Telemost on a
// weak LTE link) has parked lanes. Both session start and the first IPv4
// packet announce the whole session to every carrier, so those lanes wake
// instead of waiting for traffic that may never come to them.
func TestSessionWakesEveryCarrierOnStartAndFirstData(t *testing.T) {
	pa := PeerParameters{
		Capabilities:  control.CapabilityIPv4 | control.CapabilityTCP | control.CapabilityUDP,
		MaxPacketSize: 1500,
	}
	client, err := NewSession(pa, false)
	if err != nil {
		t.Fatal(err)
	}
	server, err := NewSession(pa, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Stop(); _ = server.Stop() })

	type pair struct{ c, s *usageWire }
	pairs := map[string]pair{}
	for name, prio := range map[string]int{"cups": 100, "telemost": 50} {
		cw := &usageWire{negotiationWire: &negotiationWire{}}
		sw := &usageWire{negotiationWire: &negotiationWire{}}
		cw.peer, sw.peer = sw.negotiationWire, cw.negotiationWire
		if err := client.AddTransport(name, cw, testSessionSecret, testSessionCtx, prio); err != nil {
			t.Fatal(err)
		}
		if err := server.AddTransport(name, sw, testSessionSecret, testSessionCtx, prio); err != nil {
			t.Fatal(err)
		}
		pairs[name] = pair{c: cw, s: sw}
	}
	got := make(chan []byte, 1)
	server.Receive(func(p []byte) { got <- append([]byte(nil), p...) })
	errs := make(chan error, 2)
	go func() { errs <- client.Start() }()
	go func() { errs <- server.Start() }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("handshake timeout")
		}
	}
	eventually(t, "session start to announce usage to every carrier", func() bool {
		for _, p := range pairs {
			if p.c.usage.Load() == 0 || p.s.usage.Load() == 0 {
				return false
			}
		}
		return true
	})
	for _, p := range pairs {
		p.c.usage.Store(0)
		p.s.usage.Store(0)
	}

	if err := client.Send(testIPv4(60, 17)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("the IPv4 packet did not arrive")
	}
	eventually(t, "the first IPv4 data to announce usage to every carrier", func() bool {
		for _, p := range pairs {
			if p.c.usage.Load() == 0 || p.s.usage.Load() == 0 {
				return false
			}
		}
		return true
	})
	if pairs["cups"].c.usage.Load() <= pairs["telemost"].c.usage.Load() {
		t.Fatalf("the packet went elsewhere: cups=%d telemost=%d",
			pairs["cups"].c.usage.Load(), pairs["telemost"].c.usage.Load())
	}
	if pairs["cups"].s.usage.Load() <= pairs["telemost"].s.usage.Load() {
		t.Fatalf("the packet arrived elsewhere: cups=%d telemost=%d",
			pairs["cups"].s.usage.Load(), pairs["telemost"].s.usage.Load())
	}
}
