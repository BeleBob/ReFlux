package mobile

import (
	"errors"
	"fmt"
	"net"
	"sync"

	"github.com/p1neappleXpress/OpenFlux/socks5"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/tunnel"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// Local TCP ports of the side stack that carries the app's own connections
// (its update check and APK download) through the tunnel. Like
// authProxyPortLo/Hi they sit below gVisor's ephemeral range (16000+) and
// Android's (32768+), next to the captcha proxy's range, so the regular
// traffic of the device never uses them.
const (
	tunnelProxyPortLo = 13000
	tunnelProxyPortHi = 13999
)

// tunnelProxy is a loopback SOCKS5 proxy over the running Session tunnel:
// the app is outside its own VPN (so the core's carriers do not loop), and
// its own connections enter here and leave through the tunnel and the exit.
// Connections go to a side stack confined to tunnelProxyPortLo-Hi and share
// the tunnel's client address; PortDemux tells the exit's replies apart by
// the local port.
type tunnelProxy struct {
	mu      sync.Mutex
	server  *socks5.SOCKS5Server
	side    *tunnel.TCPTunnel
	sideEnd transport.Transport // the demux side of the reserved port range
	addr    string
	closed  bool
}

// tunnelProxyListen is where the SOCKS5 proxy listens; a variable so tests
// can make the bind fail and check the retry.
var tunnelProxyListen = "127.0.0.1:0"

// startTunnelProxy binds a loopback port for the SOCKS5 proxy of the
// Session tunnel whose demux is given. The address is ready when it returns.
func startTunnelProxy(demux *transport.PortDemux) (*tunnelProxy, error) {
	se := demux.AddSide(tunnelProxyPortLo, tunnelProxyPortHi)
	side, err := tunnel.NewSideTunnel(se, tunnelProxyPortLo, tunnelProxyPortHi)
	if err != nil {
		// Detach: a side that stays attached would take the replies of
		// its port range away from the next, working proxy.
		se.Receive(nil)
		return nil, err
	}
	server := socks5.NewSOCKS5Server(tunnelProxyListen, side)
	if err := server.Bind(); err != nil {
		se.Receive(nil)
		side.Close()
		return nil, err
	}
	p := &tunnelProxy{server: server, side: side, sideEnd: se, addr: server.Addr().String()}
	utils.SafeGo("mobile.tunnelProxy", func() {
		if err := server.Start(); err != nil && !errors.Is(err, net.ErrClosed) {
			p.mu.Lock()
			closed := p.closed
			p.mu.Unlock()
			if !closed {
				appendLog(fmt.Sprintf("[ERROR] Прокси обновлений остановлен: %v", err))
			}
		}
	})
	return p, nil
}

// Addr is the loopback address the proxy listens on ("127.0.0.1:port").
func (p *tunnelProxy) Addr() string { return p.addr }

// Close stops the listener and the side stack and detaches the port range,
// so its replies are not taken by the dead stack. Safe to call more than
// once.
func (p *tunnelProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	p.mu.Unlock()
	p.sideEnd.Receive(nil)
	_ = p.server.Close()
	p.side.Close()
}

// tunnelProxyCreate serializes the lazy creation: two callers must not
// reserve the same port range twice on one PortDemux.
var tunnelProxyCreate sync.Mutex

// TunnelProxyAddr returns the loopback SOCKS5 proxy over the running tunnel
// ("127.0.0.1:port"), through which the app's own connections go out via
// the tunnel and the exit. It is "" when the tunnel is not running in
// Session mode (proxy mode, stream mode, classic without a key, no tunnel):
// the app then connects directly, as before. The proxy is created on first
// use and closed by Stop; ask only while the tunnel is connected.
func TunnelProxyAddr() string {
	client.mu.Lock()
	running, trans, proxy, gen := client.running, client.transport, client.tunnelProxy, client.gen
	client.mu.Unlock()
	if !running || trans == nil {
		return ""
	}
	demux, ok := trans.(*transport.PortDemux)
	if !ok {
		return ""
	}
	if proxy != nil {
		return proxy.Addr()
	}

	tunnelProxyCreate.Lock()
	defer tunnelProxyCreate.Unlock()
	client.mu.Lock()
	proxy = client.tunnelProxy
	same := client.gen == gen && client.running && client.transport == trans
	client.mu.Unlock()
	if proxy != nil {
		return proxy.Addr()
	}
	if !same {
		return ""
	}
	created, err := startTunnelProxy(demux)
	if err != nil {
		appendLog(fmt.Sprintf("[ERROR] Прокси обновлений: %v", err))
		return ""
	}
	client.mu.Lock()
	if client.gen != gen || !client.running || client.transport != trans {
		// Stopped (or restarted) while the proxy was starting.
		client.mu.Unlock()
		created.Close()
		return ""
	}
	client.tunnelProxy = created
	client.mu.Unlock()
	appendLog(fmt.Sprintf("[ANDROID] Обновления через туннель: SOCKS5 на %s", created.Addr()))
	return created.Addr()
}
