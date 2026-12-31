package transport

import (
	"encoding/binary"
	"testing"
	"time"
)

// A hole is reported at once, without waiting for the ack tick, and is
// acknowledged again every ack interval while it stays open.
func TestHoleIsAckedAtOnce(t *testing.T) {
	pushHole := func(s *StripedTransport) {
		frame := make([]byte, stripeHeader+2)
		frame[0] = stripeMagic
		binary.BigEndian.PutUint32(frame[1:5], 2) // seq 2 arrives
		binary.BigEndian.PutUint32(frame[5:9], 1) // low is 1: seq 1 is missing
		s.onLane(0, frame)
	}

	t.Run("immediate", func(t *testing.T) {
		lane := &pullLane{}
		s := NewStripedTransport([]Transport{lane})
		s.SetOptions(StripeOptions{AckInterval: time.Second})
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		lane.mu.Lock()
		src := lane.src
		lane.mu.Unlock()
		pushHole(s)

		deadline := time.Now().Add(300 * time.Millisecond)
		for time.Now().Before(deadline) {
			for _, b := range src(1) {
				if IsAckFrame(b) {
					return
				}
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatal("a hole waited for the 1 s ack tick instead of being acked at once")
	})

	t.Run("every interval", func(t *testing.T) {
		lane := &pullLane{}
		s := NewStripedTransport([]Transport{lane})
		s.SetOptions(StripeOptions{AckInterval: 100 * time.Millisecond})
		if err := s.Start(); err != nil {
			t.Fatal(err)
		}
		defer s.Stop()
		lane.mu.Lock()
		src := lane.src
		lane.mu.Unlock()
		pushHole(s)

		acks := 0
		deadline := time.Now().Add(380 * time.Millisecond)
		for time.Now().Before(deadline) {
			for _, b := range src(1) {
				if IsAckFrame(b) {
					acks++
				}
			}
			time.Sleep(2 * time.Millisecond)
		}
		if acks < 3 {
			t.Fatalf("hole was acked %d time(s) in 380 ms at a 100 ms interval, want at least 3", acks)
		}
	})
}
