package vp8channel

// Tests of the ReFlux symmetric single-peer mode (see inbound.go) and of the
// two-endpoint data path in memory, without a network: samples are cut into
// RTP packets by the transport's own payloader and reassembled by another
// transport's track reader, exactly as a peer's video track would deliver
// them.

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"

	"github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/transport"
)

func TestFollowPeerEpochLatchesIgnoringStaleAndRestartsAfterSilence(t *testing.T) {
	tok := bindingToken("https://calls.myteam.mail.ru/join/TestRoomHash0123456789")
	tr := &streamTransport{
		stream:           &fakeVideoStream{canSend: true},
		bindingToken:     tok,
		localEpoch:       0x100,
		peerRestartGrace: 3 * time.Second,
		data:             newKCPPlane(4, nil),
		control:          newKCPPlane(4, nil),
		onData:           func([]byte) {},
	}
	t.Cleanup(func() {
		tr.data.close()
		tr.control.close()
	})

	// The first frame latches the peer epoch and addresses outgoing headers
	// to it.
	if !tr.followPeerEpoch(0xAAA) {
		t.Fatal("first frame was not accepted")
	}
	if !tr.peerConfirmed.Load() || tr.peerEpoch.Load() != 0xAAA {
		t.Fatalf("latch = confirmed %v epoch 0x%x, want 0xAAA", tr.peerConfirmed.Load(), tr.peerEpoch.Load())
	}
	if tr.lastPeerFrameNano.Load() == 0 {
		t.Fatal("latch did not stamp the peer frame time")
	}
	// A frame of the latched epoch (data or control bit) is accepted.
	if !tr.followPeerEpoch(0xAAA | controlEpochFlag) {
		t.Fatal("control frame of the latched epoch was rejected")
	}
	// A frame from another epoch while the peer is talking is ignored: an
	// old frame still in flight or another pair's frame.
	if tr.followPeerEpoch(0xBBB) {
		t.Fatal("frame from another epoch was accepted while the peer is talking")
	}
	if tr.peerEpoch.Load() != 0xAAA {
		t.Fatalf("epoch changed on a stale frame: 0x%x", tr.peerEpoch.Load())
	}
	if le := tr.localEpochValue(); le != 0x100 {
		t.Fatalf("local epoch rotated on a stale frame: 0x%x", le)
	}

	// After the peer's silence the other epoch is its restarted media pipe:
	// our planes restart under a fresh local epoch and follow the new one.
	tr.lastPeerFrameNano.Store(time.Now().Add(-tr.peerRestartGrace - time.Second).UnixNano())
	if !tr.followPeerEpoch(0xBBB) {
		t.Fatal("frame after the peer's silence was rejected")
	}
	if tr.peerEpoch.Load() != 0xBBB || !tr.peerConfirmed.Load() {
		t.Fatalf("after restart: confirmed %v epoch 0x%x, want 0xBBB", tr.peerConfirmed.Load(), tr.peerEpoch.Load())
	}
	if le := tr.localEpochValue(); le == 0x100 {
		t.Fatalf("local epoch did not rotate after the peer restart: 0x%x", le)
	}
	if tr.data.get() == nil || tr.control.get() == nil {
		t.Fatal("planes did not restart")
	}
}

// pairWire connects two streamTransports in memory: whatever one writes to
// its video track is cut into RTP packets and fed to the other's track
// reader, as an SFU forwarding the publisher's track would.
type pairWire struct {
	mu     sync.Mutex
	seq    uint16
	ts     uint32
	payldr vp8Payloader
	reader *trackReader
	target *streamTransport
}

func (w *pairWire) writeSample(sample []byte) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	payloads := w.payldr.Payload(pionVideoMTU, sample)
	if len(payloads) == 0 {
		return false
	}
	w.ts += 3000
	for i, payload := range payloads {
		pkt := &rtp.Packet{
			Header: rtp.Header{
				Version:        2,
				PayloadType:    96,
				SequenceNumber: w.seq,
				Timestamp:      w.ts,
				Marker:         i == len(payloads)-1,
			},
			Payload: payload,
		}
		w.seq++
		w.reader.push(pkt, w.target.handleIncomingFrame)
	}
	return true
}

func newPairSide(t *testing.T, room string, onData func([]byte)) *streamTransport {
	t.Helper()
	tr := newStreamTransport(&fakeVideoStream{canSend: true}, nil, transport.Config{
		RoomURL: room,
		OnData:  onData,
	}, Options{FPS: 120, BatchSize: 64}.withDefaults())
	return tr
}

func TestTwoPeerTransportsExchangeMessagesInMemory(t *testing.T) {
	room := "https://calls.myteam.mail.ru/join/PairRoomHash0123456789"
	main := "https://calls.myteam.mail.ru/join/PairRoomHash0123456789" // same canonical link on both ends

	var mu sync.Mutex
	gotA := make(chan []byte, 16)
	gotB := make(chan []byte, 16)
	a := newPairSide(t, main, func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		select {
		case gotA <- append([]byte(nil), b...):
		default:
		}
	})
	b := newPairSide(t, room, func(b []byte) {
		mu.Lock()
		defer mu.Unlock()
		select {
		case gotB <- append([]byte(nil), b...):
		default:
		}
	})
	// The two sides' binding tokens derive from the canonical room link, so
	// they match (two endpoints of one room).
	if a.bindingToken != b.bindingToken {
		t.Fatalf("binding tokens differ: 0x%x vs 0x%x", a.bindingToken, b.bindingToken)
	}

	wireAtoB := &pairWire{reader: newTrackReader(b.carrier), target: b}
	wireBtoA := &pairWire{reader: newTrackReader(a.carrier), target: a}
	a.sampleWriter = wireAtoB.writeSample
	b.sampleWriter = wireBtoA.writeSample

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := a.Connect(ctx); err != nil {
		t.Fatalf("a connect: %v", err)
	}
	if err := b.Connect(ctx); err != nil {
		t.Fatalf("b connect: %v", err)
	}
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})

	small := []byte("hello from a to b")
	if err := a.Send(small); err != nil {
		t.Fatalf("a send: %v", err)
	}
	select {
	case got := <-gotB:
		if !bytes.Equal(got, small) {
			t.Fatalf("b got %q, want %q", got, small)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("b did not receive the message")
	}

	// The other direction, and a payload that needs several KCP segments and
	// more than one bundled sample.
	big := bytes.Repeat([]byte("vkteams-over-vp8-"), 5000) // 85 KB
	if err := b.Send(big); err != nil {
		t.Fatalf("b send: %v", err)
	}
	select {
	case got := <-gotA:
		if !bytes.Equal(got, big) {
			t.Fatalf("a got %d bytes, want %d matching", len(got), len(big))
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a did not receive the large message")
	}
}
