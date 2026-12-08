package outbound

import (
	"context"
	"net"
	"time"

	"github.com/p1neappleXpress/OpenFlux/netbind"
)

// Dialer dials like netbind's, except that with a profile installed a TCP
// connection is opened through the HTTP proxy (and a non-TCP one is
// refused). It is for carriers that speak their own protocol over a raw
// socket, the direct port above all.
type Dialer struct {
	network string
	timeout time.Duration
}

// NewDialer is a Dialer on network (netbind's "", "wifi", "cellular",
// "ethernet") with timeout for the connection (30 s when zero).
func NewDialer(network string, timeout time.Duration) *Dialer {
	return &Dialer{network: network, timeout: timeout}
}

// Dial is DialContext without a context.
func (d *Dialer) Dial(network, address string) (net.Conn, error) {
	return d.DialContext(context.Background(), network, address)
}

// DialContext dials address: through the proxy for TCP when the profile is
// active, directly otherwise.
func (d *Dialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	p := current.Load()
	host, _, _ := net.SplitHostPort(address)
	if p == nil || p.proxy == nil || bypassHost(host) {
		return netbind.DialerFor(d.network, d.timeout).DialContext(ctx, network, address)
	}
	if network != "tcp" && network != "tcp4" && network != "tcp6" {
		return nil, errProxyUnsupported
	}
	return dialCONNECT(ctx, p, d.network, d.timeout, address)
}
