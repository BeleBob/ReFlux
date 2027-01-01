package mobile

import (
	"sync"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// standbyState is the phone's standby (screen off, network about to sleep).
// While it is on, IsConnected keeps reporting the last state so the app can
// stay CONNECTED and not arm a restart timer, and the Session pauses its
// keepalive/hello/silence rules so standby does not look like a dead exit.
type standbyState struct {
	mu        sync.Mutex
	active    bool
	connected bool
}

var standby standbyState

func (s *standbyState) status() (active, connected bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.active, s.connected
}

func (s *standbyState) clear() {
	s.mu.Lock()
	s.active, s.connected = false, false
	s.mu.Unlock()
}

// routeSession returns the running client Session, if there is one.
func routeSession() *transport.Session {
	route.mu.Lock()
	s := route.session
	route.mu.Unlock()
	return s
}

// Standby tells the core the phone is going into standby (screen off, Doze,
// network about to be cut). Call it from the Android app when the screen
// turns off or the network goes away on standby:
//   - the app should not start its 45 s restart timer and should leave the
//     kill-switch alone (when off, its 30 s threshold too);
//   - it should keep the UI status CONNECTED and skip failover;
//   - checkTunnel already runs only while isConnected, so Standby's sticky
//     IsConnected keeps it from probing during standby.
//
// The core pauses idle keepalive pings, hellos and silence-timeout resets
// until Wake (or Stop), so the session is not reset or failed over while
// the phone's network sleeps.
func Standby() {
	client.mu.Lock()
	trans, running := client.transport, client.running
	client.mu.Unlock()
	if !running || trans == nil {
		return
	}
	s := routeSession()
	if s != nil {
		// CONNECTING (handshake not done yet): freezing hellos here would
		// stall the connection until the next Wake, so standby does not
		// start while the session is not ready.
		if _, ready := s.PeerParameters(); !ready {
			return
		}
	} else if !trans.IsConnected() {
		return
	}
	connected := trans.IsConnected()
	standby.mu.Lock()
	standby.active, standby.connected = true, connected
	standby.mu.Unlock()
	if s != nil {
		s.SetStandby(true)
	}
}

// Wake tells the core the phone is awake or its network is back (screen on,
// network change): it leaves standby, wakes parked carrier lanes and resets
// the hello pace so a pending handshake goes out at once. The first packets
// may be lost while lanes rejoin (TCP retries them). Call it from the app on
// screen-on and on every network change, before sending traffic.
func Wake() {
	standby.clear()
	s := routeSession()
	woke := false
	if s != nil && !s.Stopped() {
		s.Wake()
		woke = true
	}
	client.mu.Lock()
	trans, running := client.transport, client.running
	client.mu.Unlock()
	if running && trans != nil && !woke {
		if w, ok := trans.(transport.Waker); ok {
			w.Wake()
		}
	}
	proxy.mu.Lock()
	ptrans, prunning := proxy.transport, proxy.running
	proxy.mu.Unlock()
	if prunning && ptrans != nil && ptrans != trans && !woke {
		if w, ok := ptrans.(transport.Waker); ok {
			w.Wake()
		}
	}
}
