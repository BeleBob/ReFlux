package transport

import (
	"encoding/binary"
	"testing"
)

type captureTransport struct {
	Transport
	cb func([]byte)
}

func (c *captureTransport) Receive(cb func([]byte)) { c.cb = cb }

func packetTo(proto byte, port uint16) []byte {
	p := make([]byte, 40)
	p[0] = 0x45
	p[9] = proto
	binary.BigEndian.PutUint16(p[22:24], port)
	return p
}

func TestPortDemuxSplitsByTCPDestinationPort(t *testing.T) {
	inner := &captureTransport{}
	d := NewPortDemux(inner, 12000, 12999)
	var main, side int
	d.Receive(func([]byte) { main++ })
	d.Side().Receive(func([]byte) { side++ })

	for _, p := range [][]byte{
		packetTo(6, 12000), packetTo(6, 12999), // side stack's TCP ports
		packetTo(6, 11999), packetTo(6, 13000), packetTo(6, 443), // main path
		packetTo(17, 12500), // UDP is never the side stack's
	} {
		inner.cb(p)
	}
	if side != 2 || main != 4 {
		t.Fatalf("side=%d main=%d, want 2 and 4", side, main)
	}

	frag := packetTo(6, 12000)
	binary.BigEndian.PutUint16(frag[6:8], 5) // non-first fragment: no TCP header
	inner.cb(frag)
	if main != 5 {
		t.Fatal("a non-first fragment was routed by bytes that are not a port")
	}
}

func TestPortDemuxAddSideSplitsSecondRange(t *testing.T) {
	inner := &captureTransport{}
	d := NewPortDemux(inner, 12000, 12999)
	var main, first, second int
	d.Receive(func([]byte) { main++ })
	d.Side().Receive(func([]byte) { first++ })
	d.AddSide(13000, 13999).Receive(func([]byte) { second++ })

	for _, p := range [][]byte{
		packetTo(6, 12000), packetTo(6, 12999),
		packetTo(6, 13000), packetTo(6, 13999),
		packetTo(6, 14000), packetTo(6, 443),
	} {
		inner.cb(p)
	}
	if first != 2 || second != 2 || main != 2 {
		t.Fatalf("first=%d second=%d main=%d, want 2, 2 and 2", first, second, main)
	}

	// A side stack that never attached its Receive takes nothing: its
	// range's packets are dropped rather than handed to the main path.
	inner2 := &captureTransport{}
	d2 := NewPortDemux(inner2, 12000, 12999)
	var main2, late int
	d2.Receive(func([]byte) { main2++ })
	d2.AddSide(13000, 13999)
	inner2.cb(packetTo(6, 13500))
	inner2.cb(packetTo(6, 13501))
	if main2 != 0 {
		t.Fatalf("main got %d packets of an unattached side range", main2)
	}

	// A range reserved again after a failed setup (whose side never
	// attached) reaches the side that does attach.
	d2.AddSide(13000, 13999).Receive(func([]byte) { late++ })
	inner2.cb(packetTo(6, 13502))
	if late != 1 || main2 != 0 {
		t.Fatalf("late side got %d, main got %d; want 1 and 0", late, main2)
	}
}
