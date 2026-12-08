// Package outbound routes the core's own connections (the carriers, the
// direct port) through an HTTP proxy and trusts extra root certificates. It
// exists for filtered networks that terminate TLS and hand out a root to
// install: a school network with a Rostelecom certificate and a proxy. The
// tunnel's payload is not affected: the filter only sees the carriers' outer
// TLS, and the same encrypted Session runs inside it.
//
// A profile is process-wide and is meant to be set before the carriers start:
// Set installs it, Clear takes it away. The zero state (no profile) is what
// every deployment had before this package: direct connections and the system
// roots.
//
// The profile covers the core's own connections and nothing else: the
// carriers' TLS is the only layer the extra roots verify. The tunnel's
// payload is already sealed by the Session, and the embedding app's own
// traffic (its updater, its web views) never sees these roots — a filtered
// network's root must not become the app's trust anchor for everything.
package outbound

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"

	"github.com/gorilla/websocket"
)

// profile is one active setting: a proxy, extra roots, or both.
type profile struct {
	proxy *url.URL
	roots *x509.CertPool // system roots plus the extra ones; nil = system only
}

var current atomic.Pointer[profile]

// Set makes the core's own connections go through proxyURL and trusts the
// PEM certificates in caPEM next to the system roots. proxyURL is
// "http://[user:pass@]host:port" (https:// is accepted; a bare host:port is
// http). Empty proxyURL keeps direct connections, empty caPEM keeps the
// system roots; both empty clear the profile.
//
// TLS clients that use the standard library's defaults (http.DefaultTransport,
// websocket.DefaultDialer) follow the profile at once; carriers that build
// their own transports and dialers call TuneHTTP, TuneWS and NewDialer.
func Set(proxyURL string, caPEM []byte) error {
	if proxyURL == "" && len(caPEM) == 0 {
		Clear()
		return nil
	}
	p := &profile{}
	if proxyURL != "" {
		u, err := parseProxy(proxyURL)
		if err != nil {
			return err
		}
		p.proxy = u
	}
	if len(caPEM) > 0 {
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			// No usable system bundle (a stripped container, a test): the
			// extra roots are better than none.
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(caPEM) {
			return errors.New("outbound: no certificate found in the PEM data")
		}
		p.roots = roots
	}
	current.Store(p)
	applyDefaults(p)
	return nil
}

// Clear removes the profile: direct connections and the system roots again.
func Clear() {
	current.Store(nil)
	applyDefaults(nil)
}

// Active reports whether a profile is installed.
func Active() bool { return current.Load() != nil }

// Proxy returns the proxy the profile uses, without a password, or "" when
// connections are direct.
func Proxy() string {
	p := current.Load()
	if p == nil || p.proxy == nil {
		return ""
	}
	u := *p.proxy
	u.User = nil
	return strings.TrimSuffix(u.String(), "/")
}

// ProxyFunc is what http.Transport.Proxy wants: the profile's proxy, or
// nothing for a direct or bypassed connection.
func ProxyFunc(req *http.Request) (*url.URL, error) {
	p := current.Load()
	if p == nil || p.proxy == nil {
		return nil, nil
	}
	if req != nil && req.URL != nil && bypassHost(req.URL.Hostname()) {
		return nil, nil
	}
	return p.proxy, nil
}

// TuneHTTP applies the profile to a carrier's own transport: the proxy, and
// the extra roots when it has no pool of its own. Returns t for chaining; a
// nil t becomes an empty transport.
func TuneHTTP(t *http.Transport) *http.Transport {
	if t == nil {
		t = &http.Transport{}
	}
	p := current.Load()
	if p == nil {
		return t
	}
	if p.proxy != nil && t.Proxy == nil {
		t.Proxy = ProxyFunc
	}
	if p.roots != nil && (t.TLSClientConfig == nil || t.TLSClientConfig.RootCAs == nil) {
		if t.TLSClientConfig == nil {
			t.TLSClientConfig = &tls.Config{RootCAs: p.roots}
		} else {
			cfg := t.TLSClientConfig.Clone()
			cfg.RootCAs = p.roots
			t.TLSClientConfig = cfg
		}
	}
	return t
}

// TuneWS is TuneHTTP for a carrier's websocket dialer (CONNECT carries wss,
// as it does for HTTPS). Returns d for chaining; a nil d becomes an empty
// dialer.
func TuneWS(d *websocket.Dialer) *websocket.Dialer {
	if d == nil {
		d = &websocket.Dialer{}
	}
	p := current.Load()
	if p == nil {
		return d
	}
	if p.proxy != nil && d.Proxy == nil {
		d.Proxy = ProxyFunc
	}
	if p.roots != nil && (d.TLSClientConfig == nil || d.TLSClientConfig.RootCAs == nil) {
		if d.TLSClientConfig == nil {
			d.TLSClientConfig = &tls.Config{RootCAs: p.roots}
		} else {
			cfg := d.TLSClientConfig.Clone()
			cfg.RootCAs = p.roots
			d.TLSClientConfig = cfg
		}
	}
	return d
}

// applyDefaults puts the profile on the standard library's defaults, which
// clients that never name a transport or a dialer use.
func applyDefaults(p *profile) {
	if dt, ok := http.DefaultTransport.(*http.Transport); ok {
		if p != nil && p.proxy != nil {
			dt.Proxy = ProxyFunc
		} else {
			// Not nil: the standard library's default is
			// http.ProxyFromEnvironment, and the profile must not take
			// HTTP_PROXY away from a deployment that relied on it.
			dt.Proxy = http.ProxyFromEnvironment
		}
		if p != nil && p.roots != nil {
			dt.TLSClientConfig = &tls.Config{RootCAs: p.roots}
		} else {
			dt.TLSClientConfig = nil
		}
	}
	if p != nil && p.proxy != nil {
		websocket.DefaultDialer.Proxy = ProxyFunc
	} else {
		websocket.DefaultDialer.Proxy = http.ProxyFromEnvironment
	}
	if p != nil && p.roots != nil {
		websocket.DefaultDialer.TLSClientConfig = &tls.Config{RootCAs: p.roots}
	} else {
		websocket.DefaultDialer.TLSClientConfig = nil
	}
}

// parseProxy accepts "http://[user:pass@]host:port", the same with https, and
// a bare "[user:pass@]host:port" (plain HTTP).
func parseProxy(raw string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		s = "http://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("outbound: proxy %q: %w", raw, err)
	}
	switch u.Scheme {
	case "http", "https":
	default:
		return nil, fmt.Errorf("outbound: proxy %q: only http and https proxies are supported", raw)
	}
	if u.Hostname() == "" {
		return nil, fmt.Errorf("outbound: proxy %q: no host", raw)
	}
	return u, nil
}

// bypassHost keeps the machine's own services out of the proxy: loopback,
// private, link-local and unspecified addresses, literal or by name.
func bypassHost(host string) bool {
	if host == "" {
		return true
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	if ip == nil {
		return false
	}
	return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified()
}

// roots returns the pool a TLS client should use: the profile's when it has
// extra roots, nil for the system default.
func roots() *x509.CertPool {
	if p := current.Load(); p != nil {
		return p.roots
	}
	return nil
}
