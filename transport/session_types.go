package transport

import (
	"errors"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// MaxNegotiatedPacket leaves space for the envelope and AES overhead in a
// 65535-byte record.
const MaxNegotiatedPacket = 65000

// ErrNegotiationPending is returned by Session.Send / SendControl before the
// handshake has completed.
var ErrNegotiationPending = errors.New("authenticated peer negotiation is not complete")

// PeerParameters carries the peer's advertised capabilities.
type PeerParameters struct {
	Capabilities  control.Capabilities
	MaxPacketSize int
}

// PeerParameterProvider is implemented by Session and exposes the negotiated
// peer parameters to upper layers (e.g. gVisor link MTU).
type PeerParameterProvider interface {
	PeerParameters() (PeerParameters, bool)
}

// ControlHandler receives decoded control packets from the peer. It runs in
// its own goroutine, so it may block without stalling the receive loop.
type ControlHandler func(subtype control.Subtype, payload []byte)

// InflightBytes implements WindowHinter: what the carriers data goes over now
// (the live ones of the highest priority) can have in flight, the smallest
// they declare. A carrier of that group that declares nothing may be a fast
// one, so then there is no hint at all and the tunnel keeps its usual buffers.
func (s *Session) InflightBytes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	live := s.liveLinksLocked()
	if len(live) == 0 {
		return 0
	}
	n := 0
	for _, l := range topLinks(live) {
		w, ok := l.raw.(WindowHinter)
		if !ok || w.InflightBytes() <= 0 {
			return 0
		}
		if n == 0 || w.InflightBytes() < n {
			n = w.InflightBytes()
		}
	}
	return n
}
