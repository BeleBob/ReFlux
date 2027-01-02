package main

import (
	"testing"

	"github.com/p1neappleXpress/OpenFlux/tunnel"
)

func TestClientTunMTUFromSpecs(t *testing.T) {
	t.Setenv("TELEMOST_TUN_MTU", "")
	cases := []struct {
		name  string
		specs string
		want  uint32
	}{
		{"telemost on top", "telemost:120,cupsonline:100,mailru:50,mailru:50", 1150},
		{"telemost standby", "cupsonline:100,telemost:50", 0},
		{"mailru only", "mailru:100,mailru:50", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			specs, err := parseTransportList(tc.specs)
			if err != nil {
				t.Fatal(err)
			}
			if got := clientTunMTU(specs); got != tc.want {
				t.Fatalf("clientTunMTU(%s) = %d, want %d", tc.specs, got, tc.want)
			}
		})
	}
}

// The SOCKS5/HTTP-proxy client's gVisor tunnel takes the Telemost MTU from
// the rule and keeps the stack default for any other top carrier.
func TestSocks5ClientGVisorMTU(t *testing.T) {
	t.Setenv("TELEMOST_TUN_MTU", "")
	cases := []struct {
		specs string
		want  uint32
	}{
		{"telemost:120,cupsonline:100,mailru:50", 1150},
		{"mailru:100,telemost:50", 1500},
	}
	for _, tc := range cases {
		specs, err := parseTransportList(tc.specs)
		if err != nil {
			t.Fatal(err)
		}
		trans := &e2eTransport{connected: true}
		tun := tunnel.NewTCPTunnelMode(trans, false, tunnel.ExitModeL4)
		if err := tun.Err(); err != nil {
			t.Fatalf("%s: %v", tc.specs, err)
		}
		if mtu := clientTunMTU(specs); mtu > 0 {
			tun.SetMTU(mtu)
		}
		got := tun.MTU()
		tun.Close()
		if got != tc.want {
			t.Errorf("%s: gVisor MTU = %d, want %d", tc.specs, got, tc.want)
		}
	}
}
