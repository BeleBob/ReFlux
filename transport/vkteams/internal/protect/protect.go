// Package protect adapts the socket needs of the ported vkteams engine and
// media channel to ReFlux: netbind applies the process's socket binding and,
// for a carrier bound to a network, picks that network's interface (HTTP,
// WebSocket, ICE and TURN sockets alike); outbound puts the HTTP and
// WebSocket dialers behind the configured proxy and extra roots.
//
// It replaces olcRTC's protect package (Android VpnService protection, its
// own resolver ring and route probe). The ported engine code keeps calling
// protect.X so the files stay close to upstream (see NOTICE.md).
package protect

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/pion/transport/v5"
	"github.com/pion/transport/v5/stdnet"

	"github.com/p1neappleXpress/OpenFlux/netbind"
	"github.com/p1neappleXpress/OpenFlux/outbound"
)

const dialTimeout = 10 * time.Second

// HasProtector reports whether a socket protector is installed. ReFlux binds
// sockets through netbind instead of a separate Android protector.
func HasProtector() bool { return false }

// ProbeRoute reports whether the host accepts new sockets. netbind has no
// separate route probe to ask, so it is always true.
func ProbeRoute() bool { return true }

// tunnelInterfacePrefixes are interface names ICE must not gather candidates
// on: a tunnel carrying the traffic would loop it back into itself.
var tunnelInterfacePrefixes = []string{"tun", "utun", "ppp", "pptp"}

// IsTunnelInterface reports whether the interface called name is a tunnel
// the protected net hides from ICE.
func IsTunnelInterface(name string) bool {
	for _, p := range tunnelInterfacePrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// NewHTTPClient returns an http.Client whose connections go through netbind
// (network "" is the default route) and outbound's proxy and roots.
func NewHTTPClient(network string) *http.Client {
	t := &http.Transport{
		DialContext:           netbind.DialerFor(network, dialTimeout).DialContext,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          10,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 10 * time.Second,
	}
	return &http.Client{Transport: outbound.TuneHTTP(t), Timeout: 30 * time.Second}
}

// NewWebSocketDialer returns a WebSocket dialer whose connections go through
// netbind and outbound like NewHTTPClient's.
func NewWebSocketDialer(handshakeTimeout time.Duration, network string) websocket.Dialer {
	if handshakeTimeout <= 0 {
		handshakeTimeout = dialTimeout
	}
	d := websocket.Dialer{
		NetDialContext:   netbind.DialerFor(network, dialTimeout).DialContext,
		Proxy:            outbound.ProxyFunc,
		TLSClientConfig:  &tls.Config{MinVersion: tls.VersionTLS12},
		HandshakeTimeout: handshakeTimeout,
	}
	outbound.TuneWS(&d)
	return d
}

// ProtectedNet implements pion's transport.Net with netbind: every socket is
// created through netbind.ControlFor and tunnel interfaces are hidden from
// candidate gathering.
type ProtectedNet struct {
	base    *stdnet.Net
	network string
}

// NewProtectedNet builds the net for one carrier: network is the netbind
// network it binds its sockets to ("" is the default route).
func NewProtectedNet(network string) (*ProtectedNet, error) {
	base, err := stdnet.NewNet()
	if err != nil {
		return nil, err
	}
	return &ProtectedNet{base: base, network: network}, nil
}

func (n *ProtectedNet) control() func(network, address string, c syscall.RawConn) error {
	return netbind.ControlFor(n.network)
}

// Interfaces returns the host interfaces without the tunnels.
func (n *ProtectedNet) Interfaces() ([]*transport.Interface, error) {
	ifs, err := n.base.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]*transport.Interface, 0, len(ifs))
	for _, ifc := range ifs {
		if !IsTunnelInterface(ifc.Name) {
			out = append(out, ifc)
		}
	}
	return out, nil
}

// InterfaceByIndex returns the interface with the index, hiding tunnels.
func (n *ProtectedNet) InterfaceByIndex(index int) (*transport.Interface, error) {
	ifc, err := n.base.InterfaceByIndex(index)
	if err != nil {
		return nil, err
	}
	if IsTunnelInterface(ifc.Name) {
		return nil, fmt.Errorf("%w: index=%d", transport.ErrInterfaceNotFound, index)
	}
	return ifc, nil
}

// InterfaceByName returns the interface with the name, hiding tunnels.
func (n *ProtectedNet) InterfaceByName(name string) (*transport.Interface, error) {
	if IsTunnelInterface(name) {
		return nil, fmt.Errorf("%w: %s", transport.ErrInterfaceNotFound, name)
	}
	return n.base.InterfaceByName(name)
}

// ListenPacket listens on a socket created with netbind's control.
func (n *ProtectedNet) ListenPacket(network, address string) (net.PacketConn, error) {
	lc := net.ListenConfig{Control: n.control()}
	return lc.ListenPacket(context.Background(), network, address)
}

// ListenUDP listens on a UDP socket created with netbind's control.
func (n *ProtectedNet) ListenUDP(network string, locAddr *net.UDPAddr) (transport.UDPConn, error) {
	addr := ":0"
	if locAddr != nil {
		addr = locAddr.String()
	}
	pc, err := n.ListenPacket(network, addr)
	if err != nil {
		return nil, err
	}
	uc, ok := pc.(transport.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("protect: %T is not a UDP connection", pc)
	}
	return uc, nil
}

// ListenTCP listens on a TCP socket created with netbind's control.
func (n *ProtectedNet) ListenTCP(network string, laddr *net.TCPAddr) (transport.TCPListener, error) {
	lc := net.ListenConfig{Control: n.control()}
	addr := ":0"
	if laddr != nil {
		addr = laddr.String()
	}
	l, err := lc.Listen(context.Background(), network, addr)
	if err != nil {
		return nil, err
	}
	tl, ok := l.(*net.TCPListener)
	if !ok {
		_ = l.Close()
		return nil, fmt.Errorf("protect: listener is %T, not a TCP listener", l)
	}
	return tcpListener{tl}, nil
}

type tcpListener struct{ *net.TCPListener }

func (l tcpListener) AcceptTCP() (transport.TCPConn, error) {
	c, err := l.TCPListener.AcceptTCP()
	if err != nil {
		return nil, err
	}
	return c, nil
}

// Dial dials a socket created with netbind's control.
func (n *ProtectedNet) Dial(network, address string) (net.Conn, error) {
	return netbind.DialerFor(n.network, dialTimeout).Dial(network, address)
}

func (n *ProtectedNet) dialer(local net.Addr) *net.Dialer {
	d := netbind.WrapFor(n.network, &net.Dialer{Timeout: dialTimeout})
	if local != nil {
		d.LocalAddr = local
	}
	return d
}

// DialUDP dials a UDP socket created with netbind's control.
func (n *ProtectedNet) DialUDP(network string, laddr, raddr *net.UDPAddr) (transport.UDPConn, error) {
	if raddr == nil {
		return nil, fmt.Errorf("protect: dial udp: no remote address")
	}
	var local net.Addr
	if laddr != nil {
		local = laddr
	}
	conn, err := n.dialer(local).Dial(network, raddr.String())
	if err != nil {
		return nil, err
	}
	uc, ok := conn.(transport.UDPConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("protect: %T is not a UDP connection", conn)
	}
	return uc, nil
}

// DialTCP dials a TCP socket created with netbind's control.
func (n *ProtectedNet) DialTCP(network string, laddr, raddr *net.TCPAddr) (transport.TCPConn, error) {
	if raddr == nil {
		return nil, fmt.Errorf("protect: dial tcp: no remote address")
	}
	var local net.Addr
	if laddr != nil {
		local = laddr
	}
	conn, err := n.dialer(local).Dial(network, raddr.String())
	if err != nil {
		return nil, err
	}
	tc, ok := conn.(transport.TCPConn)
	if !ok {
		_ = conn.Close()
		return nil, fmt.Errorf("protect: %T is not a TCP connection", conn)
	}
	return tc, nil
}

// ResolveIPAddr resolves through the system resolver.
func (n *ProtectedNet) ResolveIPAddr(network, address string) (*net.IPAddr, error) {
	return net.ResolveIPAddr(network, address)
}

// ResolveUDPAddr resolves through the system resolver.
func (n *ProtectedNet) ResolveUDPAddr(network, address string) (*net.UDPAddr, error) {
	return net.ResolveUDPAddr(network, address)
}

// ResolveTCPAddr resolves through the system resolver.
func (n *ProtectedNet) ResolveTCPAddr(network, address string) (*net.TCPAddr, error) {
	return net.ResolveTCPAddr(network, address)
}

// CreateDialer makes a dialer on a socket created with netbind's control.
func (n *ProtectedNet) CreateDialer(d *net.Dialer) transport.Dialer {
	if d == nil {
		d = &net.Dialer{}
	}
	cloned := *d
	own := d.Control
	ctrl := n.control()
	cloned.Control = func(network, address string, c syscall.RawConn) error {
		if own != nil {
			if err := own(network, address, c); err != nil {
				return err
			}
		}
		return ctrl(network, address, c)
	}
	return &protectedDialer{d: &cloned}
}

type protectedDialer struct{ d *net.Dialer }

func (d *protectedDialer) Dial(network, address string) (net.Conn, error) {
	return d.d.Dial(network, address)
}

// CreateListenConfig makes a listen config on sockets created with netbind's
// control.
func (n *ProtectedNet) CreateListenConfig(lc *net.ListenConfig) transport.ListenConfig {
	if lc == nil {
		lc = &net.ListenConfig{}
	}
	cloned := *lc
	own := lc.Control
	ctrl := n.control()
	cloned.Control = func(network, address string, c syscall.RawConn) error {
		if own != nil {
			if err := own(network, address, c); err != nil {
				return err
			}
		}
		return ctrl(network, address, c)
	}
	return &protectedListenConfig{lc: &cloned}
}

type protectedListenConfig struct{ lc *net.ListenConfig }

func (p *protectedListenConfig) Listen(ctx context.Context, network, address string) (net.Listener, error) {
	return p.lc.Listen(ctx, network, address)
}

func (p *protectedListenConfig) ListenPacket(ctx context.Context, network, address string) (net.PacketConn, error) {
	return p.lc.ListenPacket(ctx, network, address)
}
