package tunnel

import (
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// mtuPipe is one end of an in-memory transport pair that delivers packets
// asynchronously, so a gVisor stack's packet bursts do not recurse into the
// peer stack on the same call stack, and records the largest IPv4 packet
// sent from this end.
type mtuPipe struct {
	peer    *mtuPipe
	mu      sync.Mutex
	cb      func([]byte)
	q       chan []byte
	maxSent atomic.Int64
}

func newMTUPipePair() (*mtuPipe, *mtuPipe) {
	a := &mtuPipe{q: make(chan []byte, 1<<16)}
	b := &mtuPipe{q: make(chan []byte, 1<<16)}
	a.peer, b.peer = b, a
	go a.deliver()
	go b.deliver()
	return a, b
}

func (p *mtuPipe) deliver() {
	for data := range p.q {
		p.mu.Lock()
		cb := p.cb
		p.mu.Unlock()
		if cb != nil {
			cb(data)
		}
	}
}

func (p *mtuPipe) Start() error { return nil }
func (p *mtuPipe) Stop() error  { return nil }
func (p *mtuPipe) Send(data []byte) error {
	for {
		cur := p.maxSent.Load()
		if n := int64(len(data)); n <= cur || p.maxSent.CompareAndSwap(cur, n) {
			break
		}
	}
	p.peer.q <- append([]byte(nil), data...)
	return nil
}
func (p *mtuPipe) Receive(cb func([]byte))         { p.mu.Lock(); p.cb = cb; p.mu.Unlock() }
func (p *mtuPipe) IsConnected() bool               { return true }
func (p *mtuPipe) Stats() transport.TransportStats { return transport.TransportStats{} }

// The explicit MTU wins over the negotiated packet limit and may go below
// the 1280-byte protocol floor: the Telemost top-carrier rule asks for 1150
// (transport.TelemostTunMTU), so one IPv4 packet fits one Telemost piece.
func TestTunnelLinkEndpointSetMTUAllowsTelemostMTU(t *testing.T) {
	limits := &fakeLimits{ready: true, max: 65000}
	ep := NewTunnelLinkEndpoint()
	ep.limits = limits
	if got := ep.MTU(); got != 1500 {
		t.Fatalf("MTU with a 65000-byte limit = %d, want 1500", got)
	}
	ep.SetMTU(1150)
	if got := ep.MTU(); got != 1150 {
		t.Fatalf("SetMTU(1150): MTU = %d, want 1150", got)
	}
	// The negotiated limit is still consulted when no explicit MTU is set,
	// and a nonsensical explicit value is ignored.
	limits.max = 1400
	if got := ep.MTU(); got != 1150 {
		t.Fatalf("explicit MTU lost to the negotiated limit: MTU = %d", got)
	}
	other := NewTunnelLinkEndpoint()
	other.limits = limits
	other.SetMTU(minTunnelMTU - 1)
	if got := other.MTU(); got != 1400 {
		t.Fatalf("SetMTU below %d changed the MTU to %d, want the negotiated 1400", minTunnelMTU, got)
	}
	other.SetMTU(minTunnelMTU)
	if got := other.MTU(); got != minTunnelMTU {
		t.Fatalf("SetMTU(%d): MTU = %d", minTunnelMTU, got)
	}
}

// The SOCKS5 client's gVisor stack takes the Telemost rule's MTU: with
// SetMTU(1150) its TCP advertises the matching MSS and its own segments stay
// within the MTU, and the far end answers within the same limit (the exit's
// gVisor honours the client's SYN MSS even though its own stack keeps the
// default 1500). Without the rule the same exchange sends full-size 1500-MTU
// packets, which is the two-piece case the rule exists for.
func TestClientTunnelMTULimitsPacketsBothWays(t *testing.T) {
	localIP := testLANIPv4(t)
	echo, err := net.Listen("tcp4", net.JoinHostPort(localIP.String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			c, err := echo.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); _, _ = io.Copy(c, c) }()
		}
	}()

	for _, tc := range []struct {
		name    string
		mtu     uint32
		wantMax uint32 // 0: only the upper bound below is checked
	}{
		{"default MTU", 0, 0},
		{"Telemost MTU", 1150, 1150},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, b := newMTUPipePair()
			exit := NewTCPTunnelMode(b, true, ExitModeL4)
			defer exit.Close()
			client := NewTCPTunnelMode(a, false, ExitModeL4)
			defer client.Close()

			if got := client.MTU(); got != 1500 {
				t.Fatalf("client MTU before the rule = %d, want 1500", got)
			}
			if tc.mtu > 0 {
				client.SetMTU(tc.mtu)
				if got := client.MTU(); got != tc.mtu {
					t.Fatalf("client MTU after SetMTU(%d) = %d", tc.mtu, got)
				}
			}
			if got := exit.MTU(); got != 1500 {
				t.Fatalf("exit MTU = %d, want the default 1500", got)
			}

			conn, err := client.DialTCP(echo.Addr().String())
			if err != nil {
				t.Fatalf("DialTCP: %v", err)
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			const total = 64 << 10
			buf := make([]byte, total)
			for i := range buf {
				buf[i] = byte(i)
			}
			if _, err := conn.Write(buf); err != nil {
				t.Fatalf("write: %v", err)
			}
			got := make([]byte, total)
			if _, err := io.ReadFull(conn, got); err != nil {
				t.Fatalf("read echo: %v", err)
			}
			for i := range got {
				if got[i] != byte(i) {
					t.Fatalf("echo differs at byte %d", i)
				}
			}
			cmax, emax := a.maxSent.Load(), b.maxSent.Load()
			t.Logf("largest IPv4 packet: client -> exit %d bytes, exit -> client %d bytes", cmax, emax)
			if cmax == 0 || emax == 0 {
				t.Fatal("no IPv4 packets captured")
			}
			if tc.wantMax == 0 {
				if cmax <= 1150 || emax <= 1150 {
					t.Fatalf("default MTU sent %d/%d bytes: want full-size packets over 1150, or the test proves nothing", cmax, emax)
				}
				return
			}
			if cmax > int64(tc.wantMax) {
				t.Errorf("client sent a %d-byte IPv4 packet, want <= %d (Telemost MTU rule)", cmax, tc.wantMax)
			}
			if emax > int64(tc.wantMax) {
				t.Errorf("exit sent a %d-byte IPv4 packet, want <= %d (client SYN MSS)", emax, tc.wantMax)
			}
		})
	}
}
