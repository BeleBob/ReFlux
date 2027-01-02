package mobile

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/tunnel"
)

// idleTransport is a Transport that goes nowhere: enough to hand a
// PortDemux to startPacket when no session packets are needed.
type idleTransport struct {
	cb func([]byte)
}

func (t *idleTransport) Start() error            { return nil }
func (t *idleTransport) Stop() error             { return nil }
func (t *idleTransport) Send([]byte) error       { return nil }
func (t *idleTransport) Receive(cb func([]byte)) { t.cb = cb }
func (t *idleTransport) IsConnected() bool       { return true }
func (t *idleTransport) Stats() transport.TransportStats {
	return transport.TransportStats{Connected: true}
}

// recordingTransport is an idleTransport that keeps the packets a side
// stack sends and delivers packets injected into PortDemux.
type recordingTransport struct {
	mu   sync.Mutex
	cb   func([]byte)
	sent chan []byte
}

func newRecordingTransport() *recordingTransport {
	return &recordingTransport{sent: make(chan []byte, 64)}
}

func (t *recordingTransport) Start() error { return nil }
func (t *recordingTransport) Stop() error  { return nil }
func (t *recordingTransport) Send(p []byte) error {
	select {
	case t.sent <- append([]byte(nil), p...):
	default:
	}
	return nil
}
func (t *recordingTransport) Receive(cb func([]byte)) {
	t.mu.Lock()
	t.cb = cb
	t.mu.Unlock()
}
func (t *recordingTransport) IsConnected() bool { return true }
func (t *recordingTransport) Stats() transport.TransportStats {
	return transport.TransportStats{Connected: true}
}
func (t *recordingTransport) inject(p []byte) {
	t.mu.Lock()
	cb := t.cb
	t.mu.Unlock()
	if cb != nil {
		cb(p)
	}
}

// tcpSynTo builds a TCP SYN from 1.2.3.4:443 to the tunnel address at port.
func tcpSynTo(port uint16) []byte {
	b := make([]byte, 40)
	b[0] = 0x45
	binary.BigEndian.PutUint16(b[2:4], uint16(len(b)))
	b[8] = 64
	b[9] = protoTCP
	copy(b[12:16], []byte{1, 2, 3, 4})
	copy(b[16:20], []byte{10, 10, 10, 2})
	l4 := b[20:]
	binary.BigEndian.PutUint16(l4[0:2], 443)
	binary.BigEndian.PutUint16(l4[2:4], port)
	l4[12] = 5 << 4 // data offset
	l4[13] = 0x02   // SYN
	binary.BigEndian.PutUint16(l4[14:16], 65535)
	fixChecksums(b, 20, protoTCP)
	return b
}

// expectSideRST waits for the TCP RST a live side stack sends back for a
// SYN to a closed port (a detached dead side is never asked and sends none).
func expectSideRST(t *testing.T, inner *recordingTransport, what string) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case b := <-inner.sent:
			if len(b) < 40 || b[0]>>4 != 4 || b[9] != protoTCP {
				continue
			}
			ihl := int(b[0]&0x0f) * 4
			if ihl < 20 || len(b)-ihl < 20 {
				continue
			}
			if b[ihl+13]&0x04 == 0 { // not RST
				continue
			}
			src := binary.BigEndian.Uint16(b[ihl : ihl+2])
			if src < tunnelProxyPortLo || src > tunnelProxyPortHi {
				t.Fatalf("%s: RST from port %d is not from the side stack", what, src)
			}
			return
		case <-deadline:
			t.Fatalf("%s: no RST from the side stack", what)
		}
	}
}

func loopbackPort(t *testing.T, addr string) int {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("addr %q: %v", addr, err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("proxy address %q is not loopback", addr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port <= 0 {
		t.Fatalf("proxy address %q has no port", addr)
	}
	return port
}

// Without a Session tunnel there is no proxy: the app connects directly.
func TestTunnelProxyAddrWithoutSession(t *testing.T) {
	Stop()
	t.Cleanup(Stop)

	if addr := TunnelProxyAddr(); addr != "" {
		t.Fatalf("TunnelProxyAddr without a tunnel = %q, want empty", addr)
	}

	// A classic transport without a key is not a Session: no proxy either.
	idle := &idleTransport{}
	if msg := startPacket(func() (transport.Transport, error) { return idle, nil }); msg != "" {
		t.Fatalf("startPacket: %s", msg)
	}
	if addr := TunnelProxyAddr(); addr != "" {
		t.Fatalf("TunnelProxyAddr for a non-Session transport = %q, want empty", addr)
	}
	Stop()
	if addr := TunnelProxyAddr(); addr != "" {
		t.Fatalf("TunnelProxyAddr after Stop = %q, want empty", addr)
	}
}

// A Session packet tunnel gets a loopback SOCKS5 proxy, created on first use
// and closed by Stop.
func TestTunnelProxyLifecycle(t *testing.T) {
	Stop()
	t.Cleanup(Stop)

	inner := &idleTransport{}
	demux := transport.NewPortDemux(inner, authProxyPortLo, authProxyPortHi)
	if msg := startPacket(func() (transport.Transport, error) { return demux, nil }); msg != "" {
		t.Fatalf("startPacket: %s", msg)
	}
	addr := TunnelProxyAddr()
	if addr == "" {
		t.Fatal("TunnelProxyAddr for a Session tunnel is empty")
	}
	loopbackPort(t, addr)
	if again := TunnelProxyAddr(); again != addr {
		t.Fatalf("second TunnelProxyAddr = %q, want %q", again, addr)
	}
	if conn, err := net.DialTimeout("tcp", addr, 2*time.Second); err != nil {
		t.Fatalf("proxy is not listening on %s: %v", addr, err)
	} else {
		conn.Close()
	}

	Stop()
	if got := TunnelProxyAddr(); got != "" {
		t.Fatalf("TunnelProxyAddr after Stop = %q, want empty", got)
	}
	if conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
		conn.Close()
		t.Fatal("the proxy listener is still open after Stop")
	}
}

// socks5ConnectTo asks proxyAddr for a SOCKS5 CONNECT to host:port and
// returns the tunneled connection once the server accepted it.
func socks5ConnectTo(t *testing.T, proxyAddr, host string, port int) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", proxyAddr, 3*time.Second)
	if err != nil {
		t.Fatalf("dial proxy %s: %v", proxyAddr, err)
	}
	_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
	if _, err := conn.Write([]byte{5, 1, 0}); err != nil {
		t.Fatalf("greeting: %v", err)
	}
	method := make([]byte, 2)
	if _, err := io.ReadFull(conn, method); err != nil || method[0] != 5 || method[1] != 0 {
		t.Fatalf("method reply %x: %v", method, err)
	}
	ip := net.ParseIP(host).To4()
	if ip == nil {
		t.Fatalf("test needs an IPv4 target, got %q", host)
	}
	req := []byte{5, 1, 0, 1, ip[0], ip[1], ip[2], ip[3], byte(port >> 8), byte(port)}
	if _, err := conn.Write(req); err != nil {
		t.Fatalf("connect request: %v", err)
	}
	reply := make([]byte, 10)
	if _, err := io.ReadFull(conn, reply); err != nil || reply[0] != 5 || reply[1] != 0 {
		t.Fatalf("connect reply %x: %v", reply, err)
	}
	return conn
}

// The update proxy carries a request over a real Session to an HTTP server
// reached by the exit, and stops with Stop.
func TestTunnelProxyCarriesHTTPThroughSession(t *testing.T) {
	Stop()
	t.Cleanup(Stop)

	web := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "update-through-the-tunnel")
	}))
	ln, err := net.Listen("tcp4", net.JoinHostPort(lanIPv4(t).String(), "0"))
	if err != nil {
		t.Fatal(err)
	}
	web.Listener = ln
	web.Start()
	defer web.Close()
	u, err := url.Parse(web.URL)
	if err != nil {
		t.Fatal(err)
	}
	webPort, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatal(err)
	}

	const (
		secret = "mobile session test secret"
		ctx    = "https://doc.example/context"
	)
	clientA, exitA := newSwapPair()
	clientB, exitB := newSwapPair()
	wires := map[string]*swapWire{
		"https://doc.example/a": clientA,
		"https://doc.example/b": clientB,
	}
	origBuild := buildCarrier
	t.Cleanup(func() { buildCarrier = origBuild })
	buildCarrier = func(typ, url string, params map[string]interface{}, config transport.TransportConfig, exit bool) (transport.Transport, error) {
		if exit {
			return nil, fmt.Errorf("unexpected exit build for %s", url)
		}
		w, ok := wires[url]
		if !ok {
			return nil, fmt.Errorf("unexpected carrier %s %s", typ, url)
		}
		return w, nil
	}

	params := transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}
	exitSess, err := transport.NewSession(params, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := exitSess.AddTransport("a", exitA, secret, ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := exitSess.AddTransport("b", exitB, secret, ctx, 90); err != nil {
		t.Fatal(err)
	}
	exitTunnel := tunnel.NewTCPTunnelMode(exitSess, true, tunnel.ExitModeL4)
	defer exitTunnel.Close()
	if err := exitSess.Start(); err != nil {
		t.Fatal(err)
	}
	defer exitSess.Stop()

	specs := fmt.Sprintf(`{"context":%q,"transports":[
		{"name":"a","type":"yandex","url":"https://doc.example/a","priority":100},
		{"name":"b","type":"mailru","url":"https://doc.example/b","priority":90}]}`, ctx)
	if msg := StartSession(specs, secret); msg != "" {
		t.Fatalf("StartSession: %s", msg)
	}
	waitUntil(t, "the tunnel to connect", IsConnected)

	addr := TunnelProxyAddr()
	if addr == "" {
		t.Fatal("TunnelProxyAddr with a connected Session tunnel is empty")
	}
	loopbackPort(t, addr)

	conn := socks5ConnectTo(t, addr, u.Hostname(), webPort)
	defer conn.Close()
	if _, err := io.WriteString(conn, "GET / HTTP/1.1\r\nHost: "+u.Host+"\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "update-through-the-tunnel") {
		t.Fatalf("response %d %q, want the update page through the tunnel", resp.StatusCode, body)
	}

	Stop()
	if got := TunnelProxyAddr(); got != "" {
		t.Fatalf("TunnelProxyAddr after Stop = %q, want empty", got)
	}
	// The saved port is free again: nothing listens there now.
	if c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond); err == nil {
		c.Close()
		t.Fatal("the proxy listener is still open after Stop")
	}
}

// A Session built outside the packet tunnel (proxy mode, StartSessionProxy)
// gets no tunnel proxy: updates there go direct, as before.
func TestTunnelProxyNotCreatedOutsidePacketTunnel(t *testing.T) {
	Stop()
	t.Cleanup(Stop)

	clientA, exitA := newSwapPair()
	clientB, exitB := newSwapPair()
	wires := map[string]*swapWire{
		"https://doc.example/a": clientA,
		"https://doc.example/b": clientB,
	}
	origBuild := buildCarrier
	t.Cleanup(func() { buildCarrier = origBuild })
	buildCarrier = func(typ, url string, params map[string]interface{}, config transport.TransportConfig, exit bool) (transport.Transport, error) {
		if exit {
			return nil, fmt.Errorf("unexpected exit build for %s", url)
		}
		w, ok := wires[url]
		if !ok {
			return nil, fmt.Errorf("unexpected carrier %s %s", typ, url)
		}
		return w, nil
	}

	const (
		secret = "mobile session test secret"
		ctx    = "https://doc.example/context"
	)
	params := transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}
	exitSess, err := transport.NewSession(params, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := exitSess.AddTransport("a", exitA, secret, ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := exitSess.AddTransport("b", exitB, secret, ctx, 90); err != nil {
		t.Fatal(err)
	}
	if err := exitSess.Start(); err != nil {
		t.Fatal(err)
	}
	defer exitSess.Stop()

	specs := fmt.Sprintf(`{"context":%q,"transports":[
		{"name":"a","type":"yandex","url":"https://doc.example/a","priority":100},
		{"name":"b","type":"mailru","url":"https://doc.example/b","priority":90}]}`, ctx)
	phone, err := buildSession(specs, secret, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = phone.Stop(); setAuthProxy(nil) })
	waitUntil(t, "the Session to connect", phone.IsConnected)
	if addr := TunnelProxyAddr(); addr != "" {
		t.Fatalf("TunnelProxyAddr for a Session outside the packet tunnel = %q, want empty", addr)
	}
}

// A failed bind detaches the reserved range, and a later TunnelProxyAddr
// retry works: the dead side must not keep taking the range's packets.
func TestTunnelProxyRetriesAfterBindFailure(t *testing.T) {
	Stop()
	t.Cleanup(Stop)

	origListen := tunnelProxyListen
	t.Cleanup(func() { tunnelProxyListen = origListen })
	tunnelProxyListen = "127.0.0.1:70000" // invalid port: Bind fails

	inner := newRecordingTransport()
	demux := transport.NewPortDemux(inner, authProxyPortLo, authProxyPortHi)
	demux.Receive(func([]byte) {})
	if msg := startPacket(func() (transport.Transport, error) { return demux, nil }); msg != "" {
		t.Fatalf("startPacket: %s", msg)
	}
	if addr := TunnelProxyAddr(); addr != "" {
		t.Fatalf("TunnelProxyAddr after a failed bind = %q, want empty", addr)
	}

	tunnelProxyListen = origListen
	addr := TunnelProxyAddr()
	if addr == "" {
		t.Fatal("TunnelProxyAddr retry after a failed bind is empty")
	}
	loopbackPort(t, addr)
	inner.inject(tcpSynTo(tunnelProxyPortLo))
	expectSideRST(t, inner, "retry after failed bind")
}

// A closed proxy detaches its range, so a new proxy on the same demux and
// range gets the packets instead of the closed side stack.
func TestTunnelProxyDetachesClosedSide(t *testing.T) {
	Stop()
	t.Cleanup(Stop)

	inner := newRecordingTransport()
	demux := transport.NewPortDemux(inner, authProxyPortLo, authProxyPortHi)
	demux.Receive(func([]byte) {})
	if msg := startPacket(func() (transport.Transport, error) { return demux, nil }); msg != "" {
		t.Fatalf("startPacket: %s", msg)
	}
	if addr := TunnelProxyAddr(); addr == "" {
		t.Fatal("TunnelProxyAddr for a Session tunnel is empty")
	}

	Stop()
	if msg := startPacket(func() (transport.Transport, error) { return demux, nil }); msg != "" {
		t.Fatalf("second startPacket: %s", msg)
	}
	addr := TunnelProxyAddr()
	if addr == "" {
		t.Fatal("TunnelProxyAddr after a restart on the same tunnel is empty")
	}
	loopbackPort(t, addr)
	inner.inject(tcpSynTo(tunnelProxyPortLo))
	expectSideRST(t, inner, "after the old proxy closed")
}
