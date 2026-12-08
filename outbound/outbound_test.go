package outbound

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// testCA makes a root and a leaf for the hosts the tests dial (school.test,
// localhost, 127.0.0.1), returning the root's PEM and the leaf.
func testCA(t *testing.T) ([]byte, tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("ca key: %v", err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "outbound test root"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("ca cert: %v", err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatalf("parse ca: %v", err)
	}

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("leaf key: %v", err)
	}
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "school.test"},
		DNSNames:     []string{"school.test", "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatalf("leaf cert: %v", err)
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	return caPEM, tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafKey}
}

// proxyServer is a minimal HTTP proxy that only speaks CONNECT and counts
// the tunnels it opens; route maps a CONNECT target to the address it dials.
type proxyServer struct {
	ln       net.Listener
	connects atomic.Int32
	mu       sync.Mutex
	targets  []string
	route    func(target string) string
}

func newProxy(t *testing.T, route func(string) string) *proxyServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("proxy listen: %v", err)
	}
	p := &proxyServer{ln: ln, route: route}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go p.handle(c)
		}
	}()
	t.Cleanup(func() { ln.Close() })
	return p
}

func (p *proxyServer) addr() string { return p.ln.Addr().String() }

func (p *proxyServer) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

func (p *proxyServer) handle(c net.Conn) {
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		fmt.Fprint(c, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	p.connects.Add(1)
	p.mu.Lock()
	p.targets = append(p.targets, req.Host)
	p.mu.Unlock()

	addr := req.Host
	if p.route != nil {
		addr = p.route(req.Host)
	}
	up, err := net.Dial("tcp", addr)
	if err != nil {
		fmt.Fprint(c, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer up.Close()
	fmt.Fprint(c, "HTTP/1.1 200 Connection established\r\n\r\n")
	go func() {
		_, _ = io.Copy(up, br)
		up.Close()
	}()
	_, _ = io.Copy(c, up)
}

// samePortToLoopback keeps the CONNECT port and dials it on loopback: the
// tests' servers listen there, the names are the filtered network's.
func samePortToLoopback(target string) string {
	_, port, err := net.SplitHostPort(target)
	if err != nil {
		return target
	}
	return net.JoinHostPort("127.0.0.1", port)
}

func tlsHTTPServer(t *testing.T, cert tls.Certificate, h http.Handler) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: h, TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}}}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	return ln.Addr().String(), func() { _ = srv.Close() }
}

func TestHTTPThroughProxyAndExtraRoot(t *testing.T) {
	caPEM, cert := testCA(t)
	addr, stop := tlsHTTPServer(t, cert, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "ok")
	}))
	defer stop()
	_, port, _ := net.SplitHostPort(addr)
	target := net.JoinHostPort("school.test", port)

	proxy := newProxy(t, samePortToLoopback)

	client := &http.Client{Transport: TuneHTTP(&http.Transport{}), Timeout: 5 * time.Second}
	if _, err := client.Get("https://" + target + "/"); err == nil {
		t.Fatal("without a profile the unknown root was accepted")
	}
	if n := proxy.connects.Load(); n != 0 {
		t.Fatalf("without a profile the proxy was used %d times", n)
	}

	if err := Set("http://"+proxy.addr(), caPEM); err != nil {
		t.Fatalf("Set: %v", err)
	}
	defer Clear()
	client = &http.Client{Transport: TuneHTTP(&http.Transport{}), Timeout: 5 * time.Second}
	resp, err := client.Get("https://" + target + "/")
	if err != nil {
		t.Fatalf("through the proxy: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(body) != "ok" {
		t.Fatalf("body %q", body)
	}
	if n := proxy.connects.Load(); n != 1 {
		t.Fatalf("proxy tunnels %d, want 1", n)
	}
	if got := proxy.seen(); len(got) != 1 || got[0] != target {
		t.Fatalf("proxy saw %q, want [%q]", got, target)
	}
}

func TestWebsocketThroughProxyAndExtraRoot(t *testing.T) {
	caPEM, cert := testCA(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	up := websocket.Upgrader{}
	srv := &http.Server{
		TLSConfig: &tls.Config{Certificates: []tls.Certificate{cert}},
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := up.Upgrade(w, r, nil)
			if err != nil {
				return
			}
			defer conn.Close()
			for {
				mt, data, err := conn.ReadMessage()
				if err != nil {
					return
				}
				if err := conn.WriteMessage(mt, data); err != nil {
					return
				}
			}
		}),
	}
	go func() { _ = srv.ServeTLS(ln, "", "") }()
	defer srv.Close()

	_, port, _ := net.SplitHostPort(ln.Addr().String())
	target := net.JoinHostPort("school.test", port)
	proxy := newProxy(t, samePortToLoopback)

	if err := Set("http://"+proxy.addr(), caPEM); err != nil {
		t.Fatalf("Set: %v", err)
	}
	defer Clear()

	d := TuneWS(&websocket.Dialer{HandshakeTimeout: 5 * time.Second})
	conn, _, err := d.Dial("wss://"+target+"/ws", nil)
	if err != nil {
		t.Fatalf("wss dial: %v", err)
	}
	defer conn.Close()
	if err := conn.WriteMessage(websocket.TextMessage, []byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, data, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(data) != "ping" {
		t.Fatalf("echo %q", data)
	}
	if n := proxy.connects.Load(); n != 1 {
		t.Fatalf("proxy tunnels %d, want 1", n)
	}
}

func TestRawDialThroughProxy(t *testing.T) {
	echoLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("echo listen: %v", err)
	}
	defer echoLn.Close()
	go func() {
		for {
			c, err := echoLn.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				c.Close()
			}()
		}
	}()

	proxy := newProxy(t, func(string) string { return echoLn.Addr().String() })
	if err := Set("http://"+proxy.addr(), nil); err != nil {
		t.Fatalf("Set: %v", err)
	}
	defer Clear()

	d := NewDialer("", 5*time.Second)
	conn, err := d.Dial("tcp", "school.test:7000")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("hi")); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, 2)
	if _, err := io.ReadFull(conn, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != "hi" {
		t.Fatalf("echo %q", buf)
	}
	if n := proxy.connects.Load(); n != 1 {
		t.Fatalf("proxy tunnels %d, want 1", n)
	}

	// A loopback target is the machine's own service and stays direct.
	direct, err := d.Dial("tcp", echoLn.Addr().String())
	if err != nil {
		t.Fatalf("loopback dial: %v", err)
	}
	direct.Close()
	if n := proxy.connects.Load(); n != 1 {
		t.Fatalf("proxy tunnels after loopback dial %d, want 1", n)
	}
}

func TestLoopbackBypassesProxy(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "local")
	})}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	proxy := newProxy(t, samePortToLoopback)
	if err := Set("http://"+proxy.addr(), nil); err != nil {
		t.Fatalf("Set: %v", err)
	}
	defer Clear()

	client := &http.Client{Transport: TuneHTTP(&http.Transport{}), Timeout: 5 * time.Second}
	resp, err := client.Get("http://" + ln.Addr().String() + "/")
	if err != nil {
		t.Fatalf("localhost: %v", err)
	}
	resp.Body.Close()
	if n := proxy.connects.Load(); n != 0 {
		t.Fatalf("loopback went through the proxy %d times", n)
	}
}

func TestSetRejectsBadInput(t *testing.T) {
	if err := Set("socks5://127.0.0.1:1080", nil); err == nil {
		t.Fatal("a socks proxy was accepted")
	}
	if err := Set("http://", nil); err == nil {
		t.Fatal("a proxy without a host was accepted")
	}
	if err := Set("http://127.0.0.1:1", []byte("not a certificate")); err == nil {
		t.Fatal("garbage PEM was accepted")
	}
	if Active() {
		t.Fatal("a rejected profile stayed active")
	}
}

func TestProxyHidesPasswordAndClear(t *testing.T) {
	if err := Set("http://user:secret@10.1.2.3:3128", nil); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got := Proxy(); got != "http://10.1.2.3:3128" {
		t.Fatalf("Proxy() = %q", got)
	}
	if !Active() {
		t.Fatal("not active")
	}
	Clear()
	if Active() || Proxy() != "" {
		t.Fatal("Clear left the profile")
	}
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		if dt.TLSClientConfig != nil {
			t.Fatal("extra roots stayed on the default transport")
		}
		if dt.Proxy == nil || reflect.ValueOf(dt.Proxy).Pointer() != reflect.ValueOf(http.ProxyFromEnvironment).Pointer() {
			t.Fatal("the default transport's proxy is not the standard ProxyFromEnvironment")
		}
	}
}

func TestBareHostPortIsHTTP(t *testing.T) {
	u, err := parseProxy("10.1.2.3:3128")
	if err != nil {
		t.Fatalf("parseProxy: %v", err)
	}
	if u.Scheme != "http" || u.Host != "10.1.2.3:3128" {
		t.Fatalf("parsed %q", u.String())
	}
}

// The package's dialers must be usable without a profile at all: that is
// what the exit side and every CLI deployment run.
func TestDialerWithoutProfile(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		c, err := ln.Accept()
		if err == nil {
			c.Close()
		}
	}()
	d := NewDialer("", 5*time.Second)
	conn, err := d.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("direct dial: %v", err)
	}
	conn.Close()
}
