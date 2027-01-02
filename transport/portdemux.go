package transport

import (
	"encoding/binary"
	"sync"
)

// PortDemux splits a Transport's inbound IPv4 packets between the main
// consumer and side stacks that own reserved ranges of local TCP ports.
//
// The exit only ever answers one client address (the L3 exit drops other
// sources and rewrites replies to 10.10.10.2), so a second in-process stack
// on the client has to share that address; it is told apart by the local
// ports it is confined to instead.
type PortDemux struct {
	Transport

	mu    sync.RWMutex
	main  func([]byte)
	sides []*portSide
}

// portSide is one reserved port range and the callback of its side stack.
type portSide struct {
	lo, hi uint16
	cb     func([]byte)
}

// NewPortDemux takes over inner's receive path. TCP packets addressed to a
// local port in [lo, hi] go to Side(); everything else to Receive.
func NewPortDemux(inner Transport, lo, hi uint16) *PortDemux {
	d := &PortDemux{Transport: inner}
	d.AddSide(lo, hi)
	inner.Receive(d.dispatch)
	return d
}

// AddSide reserves another local TCP port range [lo, hi] for a second side
// stack, whose inbound packets go to the returned Transport's Receive. The
// ranges must not overlap the main path's ports; a matching port goes to the
// first side of that range that has attached its Receive (a range reserved
// again after a failed setup keeps working), and nowhere when none has.
func (d *PortDemux) AddSide(lo, hi uint16) Transport {
	d.mu.Lock()
	s := &portSide{lo: lo, hi: hi}
	d.sides = append(d.sides, s)
	d.mu.Unlock()
	return &sideEnd{d: d, s: s}
}

// Receive installs the main consumer.
func (d *PortDemux) Receive(cb func([]byte)) {
	d.mu.Lock()
	d.main = cb
	d.mu.Unlock()
}

// InflightBytes forwards the window hint of the transport underneath, when it gives one.
func (d *PortDemux) InflightBytes() int {
	if w, ok := d.Transport.(WindowHinter); ok {
		return w.InflightBytes()
	}
	return 0
}

// Wake forwards the wake to the transport underneath (transport.Waker).
func (d *PortDemux) Wake() {
	if w, ok := d.Transport.(Waker); ok {
		w.Wake()
	}
}

// Side returns a Transport for the side stack of the first reserved range:
// it sends through the inner transport and receives only the reserved-port
// traffic.
func (d *PortDemux) Side() Transport {
	d.mu.RLock()
	s := d.sides[0]
	d.mu.RUnlock()
	return &sideEnd{d: d, s: s}
}

func (d *PortDemux) dispatch(p []byte) {
	d.mu.RLock()
	cb := d.main
	if port, ok := tcpDestinationPort(p); ok {
		reserved := false
		attached := false
		for _, s := range d.sides {
			if port >= s.lo && port <= s.hi {
				reserved = true
				if s.cb != nil {
					cb = s.cb
					attached = true
					break
				}
			}
		}
		if reserved && !attached {
			cb = nil
		}
	}
	d.mu.RUnlock()
	if cb != nil {
		cb(p)
	}
}

// tcpDestinationPort returns the destination port of an unfragmented IPv4
// TCP packet.
func tcpDestinationPort(p []byte) (uint16, bool) {
	if len(p) < 20 || p[0]>>4 != 4 || p[9] != 6 {
		return 0, false
	}
	if binary.BigEndian.Uint16(p[6:8])&0x1fff != 0 {
		return 0, false
	}
	ihl := int(p[0]&0x0f) * 4
	if ihl < 20 || len(p) < ihl+4 {
		return 0, false
	}
	return binary.BigEndian.Uint16(p[ihl+2 : ihl+4]), true
}

type sideEnd struct {
	d *PortDemux
	s *portSide
}

func (s *sideEnd) Start() error          { return nil }
func (s *sideEnd) Stop() error           { return nil }
func (s *sideEnd) Send(p []byte) error   { return s.d.Transport.Send(p) }
func (s *sideEnd) IsConnected() bool     { return s.d.Transport.IsConnected() }
func (s *sideEnd) Stats() TransportStats { return TransportStats{} }
func (s *sideEnd) Receive(cb func([]byte)) {
	s.d.mu.Lock()
	s.s.cb = cb
	s.d.mu.Unlock()
}
