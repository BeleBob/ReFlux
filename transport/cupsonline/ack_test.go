package cupsonline

import (
	"encoding/binary"
	"sync"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// TestAckRidesDataMessage checks that an ack is packed into the same
// change_cursors call as a data piece when both directions carry traffic.
func TestAckRidesDataMessage(t *testing.T) {
	f := newFakeCups(t)
	t.Setenv("CUPS_STRIPE", "")
	cfg := fastConfig()
	cfg.AckInterval = ackInterval
	exit, client := startStripedPair(t, cfg)
	tagLen := len(exit.wss[0].tag)

	var mu sync.Mutex
	var mixed, ackOnly, dataOnly int
	f.setOnCall(func(payload []byte) {
		frames := callFrames(payload, tagLen)
		hasAck, hasData := false, false
		for _, b := range frames {
			if transport.IsAckFrame(b) {
				hasAck = true
			} else {
				hasData = true
			}
		}
		mu.Lock()
		switch {
		case hasAck && hasData:
			mixed++
		case hasAck:
			ackOnly++
		case hasData:
			dataOnly++
		}
		mu.Unlock()
	})

	// Enough traffic both ways to keep outgoing pieces queued when an ack
	// is ready, so the ack has a data call to ride in.
	payload := make([]byte, 1000)
	payload[0] = 0x02
	stop := time.Now().Add(400 * time.Millisecond)
	for i := 0; time.Now().Before(stop); i++ {
		payload[1], payload[2] = byte(i), byte(i>>8)
		_ = client.Send(append([]byte(nil), payload...))
		_ = exit.Send(append([]byte(nil), payload...))
		time.Sleep(3 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if mixed == 0 {
		t.Fatalf("no call carried an ack together with a data piece (ack-only %d, data-only %d)", ackOnly, dataOnly)
	}
}

// TestCupsAckInterval keeps the cups ack interval in its intended range.
func TestCupsAckInterval(t *testing.T) {
	if ackInterval < 100*time.Millisecond || ackInterval > 120*time.Millisecond {
		t.Fatalf("cups ackInterval is %v, want 100-120 ms", ackInterval)
	}
	if got := DefaultCupsonlineConfig().AckInterval; got != ackInterval {
		t.Fatalf("default AckInterval is %v, want %v", got, ackInterval)
	}
}

// TestStripedMessagesStayInBudget checks that the total message rate across
// data and pure acks never exceeds the shared per-address budget.
func TestStripedMessagesStayInBudget(t *testing.T) {
	f := newFakeCups(t)
	resetBudget(t)
	t.Setenv("CUPS_STRIPE", "")
	cfg := fastConfig()
	cfg.MsgRate, cfg.MsgBurst = 10, 1
	cfg.AckInterval = ackInterval
	exit, client := startStripedPair(t, cfg)
	_ = client

	before := f.messages()
	start := time.Now()
	payload := []byte{0x02, 0x01, 0, 0}
	for i := 0; time.Since(start) < 2*time.Second; i++ {
		payload[2], payload[3] = byte(i), byte(i>>8)
		_ = exit.Send(append([]byte(nil), payload...))
		time.Sleep(5 * time.Millisecond)
	}
	elapsed := time.Since(start)
	msgs := f.messages() - before
	if msgs == 0 {
		t.Fatal("no messages were sent")
	}
	limit := int(cfg.MsgRate*elapsed.Seconds()) + cfg.MsgBurst + 3
	if msgs > limit {
		t.Fatalf("%d messages in %v, over the %.0f msg/s budget (limit %d)", msgs, elapsed, cfg.MsgRate, limit)
	}
}

// callFrames splits one change_cursors call's payload into its stripe frames.
func callFrames(payload []byte, tagLen int) [][]byte {
	if len(payload) < 2+tagLen {
		return nil
	}
	total := int(binary.BigEndian.Uint16(payload[:2]))
	if total < tagLen || 2+total > len(payload) {
		return nil
	}
	chunk := payload[2+tagLen : 2+total]
	var frames [][]byte
	for len(chunk) >= 2 {
		n := int(binary.BigEndian.Uint16(chunk[:2]))
		if n <= 0 || 2+n > len(chunk) {
			break
		}
		frames = append(frames, chunk[2:2+n])
		chunk = chunk[2+n:]
	}
	return frames
}
