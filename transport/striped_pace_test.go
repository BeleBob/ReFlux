package transport

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// pullLane is a stripe lane whose send clock the test drives: it never pulls
// on its own, so what the batching layer puts on the stripe waits there
// until the test asks for the next piece.
type pullLane struct {
	mu    sync.Mutex
	src   func(max int) [][]byte
	alive atomic.Bool
}

func (l *pullLane) Start() error {
	l.alive.Store(true)
	return nil
}
func (l *pullLane) Stop() error           { l.alive.Store(false); return nil }
func (l *pullLane) Send([]byte) error     { return nil }
func (l *pullLane) Receive(func([]byte))  {}
func (l *pullLane) IsConnected() bool     { return l.alive.Load() }
func (l *pullLane) Stats() TransportStats { return TransportStats{Connected: l.alive.Load()} }
func (l *pullLane) SetFrameSource(src func(max int) [][]byte) {
	l.mu.Lock()
	l.src = src
	l.mu.Unlock()
}

// A download fills the stripe's queue; a small packet (DNS, SYN, a lone
// ACK) then goes out in its own batch at once - no pacing wait, and ahead of
// the frames the stripe already holds - so a new connection does not wait
// behind the download.
func TestPacedStripeSmallPacketsNotBehindBulk(t *testing.T) {
	lane := &pullLane{}
	s := NewStripedTransport([]Transport{lane})
	s.SetOptions(StripeOptions{
		PieceBytes:  1000,
		PaceBytes:   8 << 10,
		QueueBytes:  8 << 10,
		NoPacing:    true,
		CodelTarget: time.Minute, // this is about the queue order, not CoDel
	})
	if pacerOf(s) == nil {
		t.Fatal("a StripedTransport is not a Pacer: pacerOf returned nil")
	}
	if got := s.QueueBytes(); got != 8<<10 {
		t.Fatalf("QueueBytes = %d, want the configured %d", got, 8<<10)
	}

	b := NewBatchedTransport(s)
	b.Pace(s)
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Stop()

	// Fill the stripe's queue with a download until the paced layer has to
	// wait for the carrier. A bulk Send may wait for room in the paced queue
	// once the stripe queue is full, so drive it from a goroutine.
	bulk := udpFlowPacket(1460, 1000, 0)
	go func() {
		for s.Ready() {
			_ = b.Send(bulk)
		}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for s.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("the stripe queue never filled: Ready stayed true")
		}
		time.Sleep(time.Millisecond)
	}
	if s.Ready() {
		t.Fatal("Ready is true with a full stripe queue")
	}
	// Let the flush loop settle on the busy carrier, so the small packet is
	// not merely the next packet it happens to look at.
	time.Sleep(20 * time.Millisecond)

	small := testIPv4(60, 6)
	if err := b.Send(small); err != nil {
		t.Fatalf("a small packet was refused: %v", err)
	}
	eventually(t, "the small packet's frame queued ahead of the bulk", func() bool {
		s.snd.mu.Lock()
		defer s.snd.mu.Unlock()
		return len(s.snd.urgentQ) > 0
	})

	// The next piece the stripe hands a lane is the small packet's one,
	// although the bulk frames are still waiting in the queue.
	frames := s.pull(0, 1)
	if len(frames) != 1 {
		t.Fatalf("pull returned %d frames, want 1", len(frames))
	}
	if len(frames[0]) <= stripeHeader+1 {
		t.Fatalf("piece frame is too short: %d bytes", len(frames[0]))
	}
	piece := frames[0][stripeHeader:]
	pkts, err := decodeBatch(piece[1:])
	if err != nil {
		t.Fatalf("decode the urgent batch: %v", err)
	}
	if len(pkts) != 1 || !bytes.Equal(pkts[0], small) {
		t.Fatalf("the first piece ahead of the queue carries %d packet(s), not the small packet", len(pkts))
	}
}
