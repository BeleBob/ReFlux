package mobile

import "testing"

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
