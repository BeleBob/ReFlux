package main

import (
	"errors"
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
)

// A node whose config carries a carrier this build lists but cannot run yet
// (vkteams answers vkteams.ErrCarrierNotReady while the carrier lands in its
// own stage) must keep starting with its other carriers: the unready one is
// skipped with a log line, not fatal. Before this, a single vkteams document
// in a client's config took the whole node down in a restart loop.
func TestBootstrapTransportsSkipCarrierNotReady(t *testing.T) {
	const (
		secret = "bootstrap transports test secret"
		room   = "https://calls.myteam.mail.ru/join/AbCdEf123456"
	)
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	m := manager.New(sess, nil, secret, "ctx")
	specs := []transportSpec{
		{Name: "mailru", Type: "mailru", URL: "https://cloud.mail.ru/public/AA/bb", Priority: 100},
		{Name: "vkteams", Type: "vkteams", URL: room, Priority: 50},
	}
	rooms := map[string]roomLister{}
	if err := registerBootstrapTransports(m, specs, transport.DefaultConfig(), secret, "ctx", rooms); err != nil {
		t.Fatalf("bootstrap transports with an unready carrier: %v", err)
	}
	if got := sess.Transports(); len(got) != 1 || got[0] != "mailru" {
		t.Fatalf("session transports = %v, want [mailru]", got)
	}
	if got := m.Transports(); len(got) != 1 || got[0] != "mailru" {
		t.Fatalf("manager transports = %v, want [mailru]", got)
	}
	if _, ok := rooms["vkteams"]; ok {
		t.Error("the unready carrier was registered as a room lister")
	}

	// Any other build error stays fatal.
	bad := []transportSpec{{Name: "bogus", Type: "no-such-type", URL: "x", Priority: 50}}
	if err := registerBootstrapTransports(m, bad, transport.DefaultConfig(), secret, "ctx", map[string]roomLister{}); err == nil {
		t.Fatal("an unknown transport type was not an error")
	}

	// The registry names the unready carrier clearly (the classic path and
	// the apps show this error).
	if _, err := makeRawTransport(transportSpec{Name: "vkteams", Type: "vkteams", URL: room, Priority: 50}, transport.DefaultConfig(), false); !errors.Is(err, vkteams.ErrCarrierNotReady) {
		t.Fatalf("makeRawTransport(vkteams) = %v, want ErrCarrierNotReady", err)
	}
}
