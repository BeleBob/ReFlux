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

// Real IPv4 data tells the carrier underneath (UsageNotifier) that the tunnel
// is in use; keepalive control traffic does not, so an idle tunnel stays
// parked.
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
	if wa.usage.Load() != 0 || wb.usage.Load() != 0 {
		t.Fatalf("usage notified before any IPv4 data: client=%d server=%d", wa.usage.Load(), wb.usage.Load())
	}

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
