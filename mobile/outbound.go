package mobile

import (
	"fmt"

	"github.com/p1neappleXpress/OpenFlux/outbound"
)

// SetOutboundProxy makes the carriers leave through an HTTP proxy and trust
// the PEM certificates in caPEM next to the system roots: a filtered network
// that terminates TLS, such as a school's with a Rostelecom certificate and a
// proxy. proxy is "http://[user:pass@]host:port"; empty keeps direct
// connections and empty caPEM keeps the system roots. Returns "" on success
// or the reason it was refused; call it before Start*, it applies to every
// transport the app starts afterwards (extra channels too).
func SetOutboundProxy(proxy, caPEM string) string {
	if err := outbound.Set(proxy, []byte(caPEM)); err != nil {
		return fmt.Sprintf("профиль сети: %v", err)
	}
	return ""
}

// ClearOutboundProxy removes the proxy and the extra roots: direct
// connections and the system roots again.
func ClearOutboundProxy() {
	outbound.Clear()
}

// OutboundProxyActive reports whether SetOutboundProxy installed a profile.
func OutboundProxyActive() bool {
	return outbound.Active()
}

// OutboundProxyAddress is the proxy in use without a password, or "" when
// connections are direct.
func OutboundProxyAddress() string {
	return outbound.Proxy()
}
