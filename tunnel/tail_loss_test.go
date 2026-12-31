package tunnel

import (
	"context"
	"io"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

// tcpPayloadLen returns the TCP payload size of an IPv4 packet, or 0.
func tcpPayloadLen(p []byte) int {
	if len(p) < 40 || p[0]>>4 != 4 || p[9] != 6 {
		return 0
	}
	ihl := int(p[0]&0x0f) * 4
	if len(p) < ihl+20 {
		return 0
	}
	thl := int(p[ihl+12]>>4) * 4
	if thl < 20 || len(p) < ihl+thl {
		return 0
	}
	return len(p) - ihl - thl
}

// The tunnel TCP's minimum RTO is 1 s (not 3 s), RACK/TLP stay off so late
// packets are not read as loss, and the option actually reaches the stack.
func TestTunnelTCPMinRTODefault(t *testing.T) {
	if os.Getenv("OPENFLUX_TCP_MIN_RTO_MS") == "" && tcpMinRTO != time.Second {
		t.Fatalf("tcpMinRTO = %v, want 1s", tcpMinRTO)
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcpProtocol()},
	})
	TuneTCP(s)
	var got tcpip.TCPMinRTOOption
	if err := s.TransportProtocolOption(tcp.ProtocolNumber, &got); err != nil {
		t.Fatalf("read min RTO: %v", err)
	}
	if time.Duration(got) != tcpMinRTO {
		t.Fatalf("stack min RTO = %v, want %v", time.Duration(got), tcpMinRTO)
	}
	var recovery tcpip.TCPRecovery
	if err := s.TransportProtocolOption(tcp.ProtocolNumber, &recovery); err != nil {
		t.Fatalf("read loss recovery: %v", err)
	}
	if recovery != 0 {
		t.Fatalf("loss recovery = %d, want RACK/TLP off", recovery)
	}
}

// A lost last packet has no duplicate ACKs to repair it: the sender waits
// for its RTO. With the old 3 s floor that stall was >= 3 s; with the 1 s
// floor the packet is retransmitted once after ~1 s, not in a burst.
func TestTunnelTailLossRecoversAfterOneRTO(t *testing.T) {
	if os.Getenv("OPENFLUX_TCP_MIN_RTO_MS") != "" {
		t.Skip("OPENFLUX_TCP_MIN_RTO_MS overrides the RTO")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	peerAddr := tcpip.AddrFrom4([4]byte{10, 0, 0, 1})
	peer := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol},
	})
	peerLink := channel.New(4096, 1500, "")
	if err := peer.CreateNIC(1, peerLink); err != nil {
		t.Fatalf("peer CreateNIC: %v", err)
	}
	if err := peer.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: peerAddr.WithPrefix(),
	}, stack.AddressProperties{}); err != nil {
		t.Fatalf("peer AddProtocolAddress: %v", err)
	}
	peer.AddRoute(tcpip.Route{Destination: header.IPv4EmptySubnet, NIC: 1})

	var dropped atomic.Bool
	var dataPkts atomic.Int32
	trans := &pipeTransport{}
	trans.up = newStallingPipe(ctx, 5*time.Millisecond, 0, 0, func(data []byte) {
		if tcpPayloadLen(data) > 0 {
			dataPkts.Add(1)
			if dropped.CompareAndSwap(false, true) {
				return // the only data packet is lost once
			}
		}
		peerLink.InjectInbound(ipv4.ProtocolNumber, stack.NewPacketBuffer(stack.PacketBufferOptions{
			Payload: buffer.MakeWithData(data),
		}))
	})
	down := newStallingPipe(ctx, 5*time.Millisecond, 0, 0, trans.deliver)
	go func() {
		for {
			pkt := peerLink.ReadContext(ctx)
			if pkt == nil {
				return
			}
			data := pkt.ToView().ToSlice()
			pkt.DecRef()
			down.send(data)
		}
	}()

	tun := NewTCPTunnelMode(trans, false, ExitModeL4)
	ln, err := gonet.ListenTCP(peer, tcpip.FullAddress{NIC: 1, Addr: peerAddr, Port: 9001}, ipv4.ProtocolNumber)
	if err != nil {
		t.Fatalf("peer listen: %v", err)
	}
	defer ln.Close()
	got := make(chan []byte, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		buf := make([]byte, 4)
		if _, err := io.ReadFull(c, buf); err == nil {
			got <- buf
		}
	}()

	conn, err := tun.DialTCP("10.0.0.1:9001")
	if err != nil {
		t.Fatalf("DialTCP: %v", err)
	}
	defer conn.Close()
	payload := []byte("tail")
	started := time.Now()
	if _, err := conn.Write(payload); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case b := <-got:
		if string(b) != string(payload) {
			t.Fatalf("peer got %q, want %q", b, payload)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the tail packet was never retransmitted")
	}
	took := time.Since(started)
	if took > 2500*time.Millisecond {
		t.Fatalf("tail loss recovered in %v, want under 2.5s (3s RTO floor?)", took)
	}
	if n := dataPkts.Load(); n != 2 {
		t.Fatalf("%d data packets for one lost segment, want exactly 2 (no retransmit storm)", n)
	}
	if n := tun.gvisorStack.Stats().TCP.Timeouts.Value(); n != 1 {
		t.Fatalf("RTO timeouts = %d, want 1", n)
	}
}
