package mobile

import (
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// proxyFakeTransport lets the local SOCKS5 proxy start without a network
// carrier: the proxy's gVisor stack is what the MTU test looks at.
type proxyFakeTransport struct{}

func (proxyFakeTransport) Start() error                    { return nil }
func (proxyFakeTransport) Stop() error                     { return nil }
func (proxyFakeTransport) Send([]byte) error               { return nil }
func (proxyFakeTransport) Receive(func([]byte))            {}
func (proxyFakeTransport) IsConnected() bool               { return true }
func (proxyFakeTransport) Stats() transport.TransportStats { return transport.TransportStats{} }

// The local SOCKS5/HTTP proxy ends the device's connections in a gVisor
// stack like the CLI's SOCKS5 client, so it takes the Telemost rule's MTU:
// 1150 with Telemost on top, the stack default (1500) otherwise.
func TestProxyTunnelMTUFromRule(t *testing.T) {
	t.Setenv("TELEMOST_TUN_MTU", "")
	StopProxy()
	t.Cleanup(StopProxy)
	start := func(mtu int) uint32 {
		t.Helper()
		build := func() (transport.Transport, error) { return proxyFakeTransport{}, nil }
		if msg := startProxyWithMTU(build, uint32(mtu), "127.0.0.1:0", "", "", ""); msg != "" {
			t.Fatalf("proxy start: %s", msg)
		}
		proxy.mu.Lock()
		tun := proxy.tun
		proxy.mu.Unlock()
		got := tun.MTU()
		StopProxy()
		return got
	}
	if got := start(ClassicTunMTU("telemost")); got != 1150 {
		t.Fatalf("Telemost proxy gVisor MTU = %d, want 1150", got)
	}
	if got := start(ClassicTunMTU("mailru")); got != 1500 {
		t.Fatalf("mail.ru proxy gVisor MTU = %d, want the default 1500", got)
	}
	if got := start(0); got != 1500 {
		t.Fatalf("no rule: proxy gVisor MTU = %d, want 1500", got)
	}
}

func TestMobileTunMTU(t *testing.T) {
	t.Setenv("TELEMOST_TUN_MTU", "")
	cases := []struct {
		name  string
		specs string
		want  int
	}{
		{
			name: "telemost on top",
			specs: `[{"name":"mailru","type":"mailru","priority":50},` +
				`{"name":"mailru-2","type":"mailru","priority":50},` +
				`{"name":"telemost","type":"telemost","priority":120},` +
				`{"name":"cupsonline","type":"cupsonline","priority":100}]`,
			want: 1150,
		},
		{
			name:  "wrapped session profile",
			specs: `{"context":"http://#","transports":[{"name":"telemost","type":"telemost","priority":120}]}`,
			want:  1150,
		},
		{
			name: "telemost in standby",
			specs: `[{"name":"mailru","type":"mailru","priority":100},` +
				`{"name":"telemost","type":"telemost","priority":50}]`,
			want: 0,
		},
		{"no telemost", `[{"name":"mailru","type":"mailru","priority":100}]`, 0},
		{"bad json", `{`, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TunMTU(tc.specs); got != tc.want {
				t.Fatalf("TunMTU = %d, want %d", got, tc.want)
			}
		})
	}
	const telemostSpecs = `[{"name":"telemost","type":"telemost","priority":120}]`
	t.Setenv("TELEMOST_TUN_MTU", "1200")
	if got := TunMTU(telemostSpecs); got != 1200 {
		t.Fatalf("TELEMOST_TUN_MTU=1200: TunMTU = %d, want 1200", got)
	}
	for _, bad := range []string{"0", "575", "65001", "x"} {
		t.Setenv("TELEMOST_TUN_MTU", bad)
		if got := TunMTU(telemostSpecs); got != 1150 {
			t.Fatalf("TELEMOST_TUN_MTU=%s: TunMTU = %d, want the rule's 1150", bad, got)
		}
	}
}

func TestMobileClassicTunMTU(t *testing.T) {
	t.Setenv("TELEMOST_TUN_MTU", "")
	for _, tc := range []struct {
		typ  string
		want int
	}{
		{"telemost", 1150},
		{"Telemost", 1150},
		{"mailru", 0},
		{"yandex", 0},
		{"", 0},
	} {
		if got := ClassicTunMTU(tc.typ); got != tc.want {
			t.Errorf("ClassicTunMTU(%q) = %d, want %d", tc.typ, got, tc.want)
		}
	}
}
