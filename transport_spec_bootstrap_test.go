package main

import (
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
)

// A node whose config carries a vkteams room starts with it alongside its
// other carriers: the carrier is built from the room link (nothing dials
// before Start) and joins the Session like any other document.
func TestBootstrapTransportsWireVKTeams(t *testing.T) {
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
		t.Fatalf("bootstrap transports with vkteams: %v", err)
	}
	if got := sess.Transports(); len(got) != 2 || got[0] != "mailru" || got[1] != "vkteams" {
		t.Fatalf("session transports = %v, want [mailru vkteams]", got)
	}
	if got := m.Transports(); len(got) != 2 || got[0] != "mailru" || got[1] != "vkteams" {
		t.Fatalf("manager transports = %v, want [mailru vkteams]", got)
	}

	// A build error stays fatal.
	bad := []transportSpec{{Name: "bogus", Type: "no-such-type", URL: "x", Priority: 50},
		{Name: "vkteams", Type: "vkteams", URL: "https://evil.example/join/AbCdEf123456", Priority: 50}}
	if err := registerBootstrapTransports(m, bad, transport.DefaultConfig(), secret, "ctx", map[string]roomLister{}); err == nil {
		t.Fatal("a bad transport link was not an error")
	}
}
