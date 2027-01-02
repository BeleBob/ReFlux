// Proxy mode exposes a local SOCKS5 listener backed by the same encrypted
// document transport as the tunnel packet mode, but routed through an
// in-process gVisor TCP/IP stack (tunnel.TCPTunnel) instead of an Android
// VpnService TUN.
// This mirrors exactly what the desktop CLI's client mode already does in
// main.go, so it needs no changes on the exit node / VDS side.
package mobile

import (
	"fmt"
	"strings"
	"sync"

	"github.com/p1neappleXpress/OpenFlux/socks5"
	"github.com/p1neappleXpress/OpenFlux/streamproxy"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/tunnel"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

var proxy = proxyState{}

type proxyState struct {
	mu        sync.Mutex
	running   bool
	transport transport.Transport
	tun       *tunnel.TCPTunnel
	server    *socks5.SOCKS5Server
	// gen counts starts and stops, as packetClient.gen does.
	gen uint64
	// stream is the phpbox stream-mode proxy (StartStreamProxy) when that is what runs.
	stream *streamproxy.Proxy
}

// StartProxy launches the local SOCKS5 proxy in classic single-transport
// mode. Returns "" once the listener is bound and the transport handshake
// has started, or a user-readable error. Call ProxyIsConnected to learn when
// the tunnel itself is actually up. Hostname lookups are resolved locally by
// TCPTunnel (the same as the desktop CLI client), so no exit-node changes are
// required. When username is non-empty, the SOCKS5 server requires that
// username/password (e.g. for a proxy bound to 0.0.0.0 and reachable from
// the local network); an empty username leaves it open, as appropriate for a
// loopback-only bind. bypassDomains is a newline-separated list (from the
// Android "Маршрутизация" settings tab) of domains to dial directly instead
// of through the tunnel; pass "" for none.
func StartProxy(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid, listenAddr, username, password, bypassDomains string) string {
	return StartProxyWithParams(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid, listenAddr, username, password, bypassDomains, "")
}

// StartProxyWithParams is StartProxy with carrier parameters as a JSON
// object, like StartWithParams.
func StartProxyWithParams(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid, listenAddr, username, password, bypassDomains, paramsJSON string) string {
	if msg := validateClassic(transportType, documentURL, encryptionSecret, false); msg != "" {
		return msg
	}
	extra, err := parseCarrierParams(paramsJSON)
	if err != nil {
		return err.Error()
	}
	return startProxyWithMTU(func() (transport.Transport, error) {
		return classicTransport(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid, extra, false)
	}, uint32(ClassicTunMTU(transportType)), listenAddr, username, password, bypassDomains)
}

// StartSessionProxy is StartProxy in Session mode, see StartSession.
func StartSessionProxy(specsJSON, encryptionSecret, listenAddr, username, password, bypassDomains string) string {
	return startProxyWithMTU(func() (transport.Transport, error) {
		return buildSession(specsJSON, encryptionSecret, false)
	}, uint32(TunMTU(specsJSON)), listenAddr, username, password, bypassDomains)
}

// startProxyWith is startProxyWithMTU without a tunnel MTU rule.
func startProxyWith(build func() (transport.Transport, error), listenAddr, username, password, bypassDomains string) string {
	return startProxyWithMTU(build, 0, listenAddr, username, password, bypassDomains)
}

// startProxyWithMTU is startProxyWith with the profile's tunnel MTU rule
// (TunMTU / ClassicTunMTU): the local SOCKS5/HTTP proxy ends the device's
// connections in a gVisor stack, like the CLI's --inbound=socks5 client, so
// the Telemost single-piece rule lowers its MTU to 1150 as well; 0 keeps the
// stack default (1500).
func startProxyWithMTU(build func() (transport.Transport, error), mtu uint32, listenAddr, username, password, bypassDomains string) string {
	proxy.mu.Lock()
	if proxy.running {
		proxy.mu.Unlock()
		return ""
	}
	proxy.gen++
	gen := proxy.gen
	proxy.mu.Unlock()
	current := func() bool {
		proxy.mu.Lock()
		defer proxy.mu.Unlock()
		return proxy.gen == gen
	}

	utils.SetLevel(int(debugLevel.Load()))
	utils.SetLogSink(appendLog)
	appendLog("[ANDROID] Запуск прокси-транспорта")

	trans, err := build()
	if err != nil {
		appendLog(fmt.Sprintf("[ERROR] Ошибка запуска прокси: %v", err))
		detachCaptcha()
		setAuthProxy(nil)
		return err.Error()
	}
	if err := trans.Start(); err != nil {
		appendLog(fmt.Sprintf("[ERROR] Ошибка запуска прокси: %v", err))
		if !current() {
			return err.Error()
		}
		detachCaptcha()
		setAuthProxy(nil)
		return err.Error()
	}
	// Stopped while the carriers were starting: the port is the next
	// start's, and nobody would stop this transport later.
	if !current() {
		_ = trans.Stop()
		return errStartStopped
	}

	tun := tunnel.NewTCPTunnel(trans, false)
	if mtu > 0 {
		tun.SetMTU(mtu)
	}
	var dialer socks5.Dialer = tun
	if r := newRouter(); r != nil {
		dialer = &routerDialer{tunnel: tun, router: r}
	} else if strings.TrimSpace(bypassDomains) != "" {
		dialer = newSplitDialer(tun, strings.Split(bypassDomains, "\n"))
	}
	server := socks5.NewSOCKS5Server(listenAddr, dialer)
	if username != "" {
		server.SetAuth(username, password)
	}
	if err := server.Bind(); err != nil {
		_ = trans.Stop()
		appendLog(fmt.Sprintf("[ERROR] Не удалось занять %s: %v", listenAddr, err))
		detachCaptcha()
		setAuthProxy(nil)
		return fmt.Sprintf("Порт %s уже занят", listenAddr)
	}

	proxy.mu.Lock()
	if proxy.gen != gen {
		proxy.mu.Unlock()
		_ = server.Close()
		_ = trans.Stop()
		return errStartStopped
	}
	proxy.running = true
	proxy.transport = trans
	proxy.tun = tun
	proxy.server = server
	proxy.mu.Unlock()

	utils.SafeGo("mobile.proxyServe", func() {
		err := server.Start()
		proxy.mu.Lock()
		stillRunning := proxy.running
		proxy.mu.Unlock()
		if stillRunning && err != nil {
			appendLog(fmt.Sprintf("[ERROR] Прокси остановлен: %v", err))
		}
	})

	appendLog(fmt.Sprintf("[SUCCESS] SOCKS5-прокси слушает %s", listenAddr))
	return ""
}

func StopProxy() {
	proxy.mu.Lock()
	server := proxy.server
	trans := proxy.transport
	stream := proxy.stream
	proxy.running = false
	proxy.gen++
	proxy.transport = nil
	proxy.tun = nil
	proxy.server = nil
	proxy.stream = nil
	proxy.mu.Unlock()
	detachCaptcha()
	CancelCaptcha()
	setConfigProfile(nil)
	setAuthProxy(nil)
	clearRoute()
	appendLog("[ANDROID] Остановка прокси-транспорта")
	if server != nil {
		_ = server.Close()
	}
	if trans != nil {
		_ = trans.Stop()
	}
	if stream != nil {
		stream.Stop()
	}
}

func ProxyIsRunning() bool {
	proxy.mu.Lock()
	defer proxy.mu.Unlock()
	return proxy.running
}

func ProxyIsConnected() bool {
	proxy.mu.Lock()
	trans := proxy.transport
	stream := proxy.stream
	proxy.mu.Unlock()
	if stream != nil {
		return stream.Connected()
	}
	return trans != nil && trans.IsConnected()
}

// ProxyBytesSent and ProxyBytesReceived return running totals relayed
// through the local SOCKS5 server (client -> internet and internet ->
// client respectively) across every connection since StartProxy, for a live
// speed indicator. Both are 0 if the proxy isn't running.
func ProxyBytesSent() int64 {
	proxy.mu.Lock()
	server := proxy.server
	stream := proxy.stream
	proxy.mu.Unlock()
	if stream != nil {
		return stream.BytesSent()
	}
	if server == nil {
		return 0
	}
	return server.BytesSent()
}

func ProxyBytesReceived() int64 {
	proxy.mu.Lock()
	server := proxy.server
	stream := proxy.stream
	proxy.mu.Unlock()
	if stream != nil {
		return stream.BytesReceived()
	}
	if server == nil {
		return 0
	}
	return server.BytesReceived()
}
