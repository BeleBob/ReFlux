package outbound

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/textproto"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/netbind"
)

// defaultProxyPort is where a proxy URL without a port is taken to be.
func defaultProxyPort(scheme string) string {
	if scheme == "https" {
		return "443"
	}
	return "80"
}

// dialCONNECT opens a connection to target through the HTTP proxy: a CONNECT
// request does not resolve the target locally, which is what a filtered
// network's DNS needs.
func dialCONNECT(ctx context.Context, p *profile, bind string, timeout time.Duration, target string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	proxy := p.proxy
	addr := proxy.Host
	if proxy.Port() == "" {
		addr = net.JoinHostPort(proxy.Hostname(), defaultProxyPort(proxy.Scheme))
	}
	conn, err := netbind.DialerFor(bind, timeout).DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("proxy %s: %w", addr, err)
	}
	if proxy.Scheme == "https" {
		tc := tls.Client(conn, &tls.Config{
			ServerName: proxy.Hostname(),
			RootCAs:    p.roots,
			MinVersion: tls.VersionTLS12,
		})
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, fmt.Errorf("proxy %s: tls: %w", addr, err)
		}
		conn = tc
	}

	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	} else {
		_ = conn.SetDeadline(time.Now().Add(timeout))
	}

	var req strings.Builder
	fmt.Fprintf(&req, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target)
	if u := proxy.User; u != nil {
		pass, _ := u.Password()
		cred := base64.StdEncoding.EncodeToString([]byte(u.Username() + ":" + pass))
		fmt.Fprintf(&req, "Proxy-Authorization: Basic %s\r\n", cred)
	}
	req.WriteString("\r\n")
	if _, err := io.WriteString(conn, req.String()); err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy %s: %w", addr, err)
	}

	br := bufio.NewReader(conn)
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy %s: %w", addr, err)
	}
	if _, err := tp.ReadMIMEHeader(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("proxy %s: %w", addr, err)
	}
	status := strings.TrimSpace(line)
	if !strings.HasPrefix(status, "HTTP/") {
		conn.Close()
		return nil, fmt.Errorf("proxy %s: bad response %q", addr, status)
	}
	if f := strings.Fields(status); len(f) < 2 || f[1] != "200" {
		conn.Close()
		return nil, fmt.Errorf("proxy %s: %s", addr, status)
	}

	_ = conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

// bufferedConn keeps what the proxy sent after its CONNECT response, so a
// caller reading the tunnel at once does not lose the first bytes.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// errProxyUnsupported is returned for a network the proxy cannot carry.
var errProxyUnsupported = errors.New("outbound: only TCP connections go through a proxy")
