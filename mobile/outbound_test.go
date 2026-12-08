package mobile

import "testing"

func TestSetOutboundProxy(t *testing.T) {
	defer ClearOutboundProxy()

	if msg := SetOutboundProxy("http://user:secret@10.0.0.1:3128", ""); msg != "" {
		t.Fatalf("SetOutboundProxy: %s", msg)
	}
	if !OutboundProxyActive() {
		t.Fatal("profile not active")
	}
	if got := OutboundProxyAddress(); got != "http://10.0.0.1:3128" {
		t.Fatalf("address %q, want the one without the password", got)
	}

	ClearOutboundProxy()
	if OutboundProxyActive() || OutboundProxyAddress() != "" {
		t.Fatal("profile survived ClearOutboundProxy")
	}

	if msg := SetOutboundProxy("socks5://10.0.0.1:1080", ""); msg == "" {
		t.Fatal("a socks proxy was accepted")
	}
	if msg := SetOutboundProxy("http://10.0.0.1:3128", "not a certificate"); msg == "" {
		t.Fatal("garbage PEM was accepted")
	}
	if OutboundProxyActive() {
		t.Fatal("a refused profile stayed active")
	}
}
