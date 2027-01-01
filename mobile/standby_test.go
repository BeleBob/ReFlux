package mobile

import (
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// While standby is active IsConnected reports the state captured when the
// phone went into standby, so the app keeps CONNECTED; clearing standby (Wake
// or Stop) goes back to the real transport state.
func TestStandbyKeepsConnectedStatus(t *testing.T) {
	standby.clear()
	t.Cleanup(standby.clear)
	standby.mu.Lock()
	standby.active, standby.connected = true, true
	standby.mu.Unlock()
	if !IsConnected() {
		t.Fatal("IsConnected is false during standby after a connected state")
	}
	standby.clear()
	if IsConnected() {
		t.Fatal("IsConnected is true without a transport after standby cleared")
	}
}

// Standby and Wake are safe without a running tunnel.
func TestStandbyWakeWithoutTransport(t *testing.T) {
	Standby()
	Wake()
	if IsConnected() {
		t.Fatal("IsConnected is true with no tunnel")
	}
}

type fakeTransport struct{ connected bool }

func (f *fakeTransport) Start() error                    { return nil }
func (f *fakeTransport) Stop() error                     { return nil }
func (f *fakeTransport) Send([]byte) error               { return nil }
func (f *fakeTransport) Receive(func([]byte))            {}
func (f *fakeTransport) IsConnected() bool               { return f.connected }
func (f *fakeTransport) Stats() transport.TransportStats { return transport.TransportStats{} }

// Standby is not entered while the Session is still CONNECTING: freezing
// hellos then would stall the handshake until the next Wake.
func TestStandbyIgnoredWhileSessionNotReady(t *testing.T) {
	standby.clear()
	client.mu.Lock()
	oldTrans, oldRunning := client.transport, client.running
	client.transport, client.running = &fakeTransport{connected: true}, true
	client.mu.Unlock()
	route.mu.Lock()
	oldSess, oldTypes, oldClassic := route.session, route.types, route.classic
	route.mu.Unlock()
	s, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  control.CapabilityIPv4 | control.CapabilityTCP | control.CapabilityUDP,
		MaxPacketSize: 1500,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	setSessionRoute(s, nil)
	t.Cleanup(func() {
		standby.clear()
		client.mu.Lock()
		client.transport, client.running = oldTrans, oldRunning
		client.mu.Unlock()
		route.mu.Lock()
		route.session, route.types, route.classic = oldSess, oldTypes, oldClassic
		route.mu.Unlock()
		_ = s.Stop()
	})
	Standby()
	if active, _ := standby.status(); active {
		t.Fatal("Standby was entered while the session was not ready")
	}
}
