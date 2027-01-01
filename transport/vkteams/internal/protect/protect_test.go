package protect

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/p1neappleXpress/OpenFlux/netbind"
	"github.com/p1neappleXpress/OpenFlux/outbound"
)

func TestIsTunnelInterface(t *testing.T) {
	for _, name := range []string{"tun0", "utun6", "ppp0", "pptp0"} {
		if !IsTunnelInterface(name) {
			t.Errorf("IsTunnelInterface(%q) = false, want true", name)
		}
	}
	for _, name := range []string{"eth0", "wlan0", "lo", "reflux0"} {
		if IsTunnelInterface(name) {
			t.Errorf("IsTunnelInterface(%q) = true, want false", name)
		}
	}
}

type binderRecorder struct {
	mu    sync.Mutex
	calls []string
	fail  error
}

func (b *binderRecorder) install(t *testing.T) {
	t.Helper()
	netbind.SetNetworkBinder(func(network string, fd uintptr) error {
		b.mu.Lock()
		b.calls = append(b.calls, network)
		b.mu.Unlock()
		if b.fail != nil {
			return b.fail
		}
		if fd == 0 {
			return errors.New("binder called without an fd")
		}
		return nil
	})
	t.Cleanup(func() { netbind.SetNetworkBinder(nil) })
}

func (b *binderRecorder) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.calls)
}

func (b *binderRecorder) networks() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.calls...)
}

// The protected net creates ICE/TURN sockets through netbind: a carrier
// bound to a network asks the binder for each UDP/TCP socket it opens.
func TestProtectedNetBindsSocketsWithFakeBinder(t *testing.T) {
	rec := &binderRecorder{}
	rec.install(t)
	pn, err := NewProtectedNet("cellular")
	if err != nil {
		t.Fatal(err)
	}

	// UDP listen (ICE host candidate) goes through the binder; loopback dial
	// stays local and carries data.
	uc, err := pn.ListenUDP("udp4", nil)
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer uc.Close()
	if rec.count() == 0 {
		t.Fatal("ListenUDP did not go through the binder")
	}
	for _, n := range rec.networks() {
		if n != "cellular" {
			t.Errorf("binder network = %q, want cellular", n)
		}
	}
	port := uc.LocalAddr().(*net.UDPAddr).Port
	client, err := pn.DialUDP("udp4", nil, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port})
	if err != nil {
		t.Fatalf("DialUDP loopback: %v", err)
	}
	defer client.Close()
	if _, err := client.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	_ = uc.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, from, err := uc.ReadFromUDP(buf)
	if err != nil || string(buf[:n]) != "ping" || from.Port != client.LocalAddr().(*net.UDPAddr).Port {
		t.Fatalf("udp read = %q from %v, err %v", buf[:n], from, err)
	}

	// TCP listen (ICE-TCP) goes through the binder too; loopback dial and
	// accept carry data.
	before := rec.count()
	tl, err := pn.ListenTCP("tcp4", nil)
	if err != nil {
		t.Fatalf("ListenTCP: %v", err)
	}
	defer tl.Close()
	if rec.count() == before {
		t.Fatal("ListenTCP did not go through the binder")
	}
	tcpPort := tl.Addr().(*net.TCPAddr).Port
	tc, err := pn.DialTCP("tcp4", nil, &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: tcpPort})
	if err != nil {
		t.Fatalf("DialTCP loopback: %v", err)
	}
	defer tc.Close()
	accepted, err := tl.AcceptTCP()
	if err != nil {
		t.Fatalf("AcceptTCP: %v", err)
	}
	defer accepted.Close()
	if _, err := tc.Write([]byte("ping")); err != nil {
		t.Fatal(err)
	}
	_ = accepted.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(accepted, buf[:4]); err != nil || string(buf[:4]) != "ping" {
		t.Fatalf("tcp read = %q, err %v", buf[:4], err)
	}

	// A dial to a remote address asks the binder first: its refusal stops
	// the dial.
	rec.fail = errors.New("binder says no")
	if _, err := pn.DialTCP("tcp4", nil, &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9}); err == nil || !strings.Contains(err.Error(), "binder says no") {
		t.Errorf("DialTCP with refusing binder = %v", err)
	}
	if _, err := pn.DialUDP("udp4", nil, &net.UDPAddr{IP: net.ParseIP("192.0.2.1"), Port: 9}); err == nil || !strings.Contains(err.Error(), "binder says no") {
		t.Errorf("DialUDP with refusing binder = %v", err)
	}
	if _, err := pn.Dial("tcp", "192.0.2.1:9"); err == nil || !strings.Contains(err.Error(), "binder says no") {
		t.Errorf("Dial with refusing binder = %v", err)
	}
}

// HTTP and WebSocket dialers are built on netbind (the fake binder sees a
// bound network's sockets) and outbound (a proxy with an extra root CA
// carries both).
func TestHTTPAndWebSocketDialersUseBinderAndProxy(t *testing.T) {
	if outbound.Active() {
		outbound.Clear()
	}
	t.Cleanup(outbound.Clear)

	// Binder path: a refusing binder fails an HTTP and a WS dial on the
	// bound network.
	rec := &binderRecorder{fail: errors.New("binder says no")}
	rec.install(t)
	client := NewHTTPClient("cellular")
	if resp, err := client.Get("http://192.0.2.1:80/"); err == nil {
		resp.Body.Close()
		t.Fatal("HTTP GET reached a remote address without the binder")
	} else if !strings.Contains(err.Error(), "binder says no") {
		t.Errorf("HTTP GET error = %v, want the binder refusal", err)
	}
	if rec.count() == 0 {
		t.Error("HTTP client did not go through the binder")
	}
	wsd := NewWebSocketDialer(2*time.Second, "cellular")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, _, err := wsd.DialContext(ctx, "ws://192.0.2.1:80/ws", nil); err == nil || !strings.Contains(err.Error(), "binder says no") {
		t.Errorf("WS dial error = %v, want the binder refusal", err)
	}
	netbind.SetNetworkBinder(nil)

	// Extra roots: a TLS server the system does not trust is reached through
	// the outbound profile by both dialers (plain GET and WebSocket).
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			conn, err := upgrader.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			mt, msg, err := conn.ReadMessage()
			if err == nil {
				_ = conn.WriteMessage(mt, msg)
			}
			return
		}
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := outbound.Set("", caPEM); err != nil {
		t.Fatalf("outbound.Set roots: %v", err)
	}

	client = NewHTTPClient("")
	httpClient := &http.Client{Transport: client.Transport, Timeout: 5 * time.Second}
	resp, err := httpClient.Get(srv.URL + "/")
	if err != nil {
		t.Fatalf("GET with the extra root: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("GET with the extra root = %d %q", resp.StatusCode, body)
	}

	wsd = NewWebSocketDialer(5*time.Second, "")
	wsURL := "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws"
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	conn, _, err := wsd.DialContext(ctx2, wsURL, nil)
	if err != nil {
		t.Fatalf("WS with the extra root: %v", err)
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if err := conn.WriteMessage(websocket.TextMessage, []byte("hello")); err != nil {
		t.Fatal(err)
	}
	_, msg, err := conn.ReadMessage()
	if err != nil || string(msg) != "hello" {
		t.Fatalf("WS echo = %q, err %v", msg, err)
	}

	// Proxy: both dialers take the profile's proxy for hosts it does not
	// bypass, and a plain HTTP request actually goes through it.
	var hits atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodConnect {
			http.Error(w, "unexpected CONNECT", http.StatusMethodNotAllowed)
			return
		}
		hits.Add(1)
		_, _ = io.WriteString(w, "via-proxy")
	}))
	defer proxy.Close()
	if err := outbound.Set(proxy.URL, nil); err != nil {
		t.Fatalf("outbound.Set proxy: %v", err)
	}
	client = NewHTTPClient("")
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatal("HTTP client transport has no proxy function")
	}
	probe, _ := http.NewRequest(http.MethodGet, "http://example.com/", nil)
	gotProxy, err := tr.Proxy(probe)
	if err != nil || gotProxy == nil || gotProxy.String() != proxy.URL {
		t.Fatalf("HTTP transport proxy = %v, %v; want %s", gotProxy, err, proxy.URL)
	}
	resp, err = client.Get("http://example.com/")
	if err != nil {
		t.Fatalf("GET through the proxy: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "via-proxy" || hits.Load() != 1 {
		t.Fatalf("GET through the proxy = %q, hits %d", body, hits.Load())
	}

	wsd = NewWebSocketDialer(5*time.Second, "")
	if wsd.Proxy == nil {
		t.Fatal("WebSocket dialer has no proxy function")
	}
	gotProxy, err = wsd.Proxy(probe)
	if err != nil || gotProxy == nil || gotProxy.String() != proxy.URL {
		t.Fatalf("WebSocket dialer proxy = %v, %v; want %s", gotProxy, err, proxy.URL)
	}
}

func TestBinderErrorMentionsNetwork(t *testing.T) {
	rec := &binderRecorder{fail: fmt.Errorf("refused")}
	rec.install(t)
	pn, err := NewProtectedNet("wifi")
	if err != nil {
		t.Fatal(err)
	}
	_, err = pn.ListenUDP("udp4", nil)
	if err == nil || !strings.Contains(err.Error(), "wifi") {
		t.Errorf("ListenUDP with refusing binder = %v, want the network named", err)
	}
}
