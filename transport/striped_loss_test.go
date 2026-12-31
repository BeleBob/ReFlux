package transport

import (
	"math"
	"math/rand"
	"testing"
	"time"
)

// A striped carrier is only as bad as its best working lane: a dead or
// very lossy lane must not mark the whole carrier lossy while another lane
// delivers.
func TestStripedDeliveryLossPerLane(t *testing.T) {
	// lane0 loses 88%, lane1 is clean, lane2 is dead: the carrier works
	// over lane1 and must not be reported lossy.
	clean := NewStripedTransport(nil)
	ss := senderStats{pieces: 100, rtx: 88}
	ss.laneSent = [maxStripeLanes]uint64{100, 100, 100}
	ss.laneLost = [maxStripeLanes]uint64{88, 0, 100}
	clean.noteDeliveryLoss(ss)
	loss, ok := clean.DeliveryLoss()
	if !ok || loss > 0.05 {
		t.Fatalf("lane0 88%%, lane1 clean, lane2 dead: loss %.2f (ok=%v), want about 0", loss, ok)
	}

	// Every lane that carries loses badly: the carrier is lossy (the best
	// lane here is 70%).
	bad := NewStripedTransport(nil)
	ss = senderStats{pieces: 100, rtx: 88}
	ss.laneSent = [maxStripeLanes]uint64{100, 100, 100}
	ss.laneLost = [maxStripeLanes]uint64{88, 70, 100}
	bad.noteDeliveryLoss(ss)
	loss, ok = bad.DeliveryLoss()
	if !ok || loss < 0.65 || loss > 0.75 {
		t.Fatalf("all lanes losing badly: loss %.2f (ok=%v), want about 0.70", loss, ok)
	}

	// A lane with almost no sample (two keepalive pieces) cannot hide the
	// loss of the lane that carries the traffic.
	quiet := NewStripedTransport(nil)
	ss = senderStats{pieces: 100, rtx: 88}
	ss.laneSent = [maxStripeLanes]uint64{100, 1}
	ss.laneLost = [maxStripeLanes]uint64{88, 0}
	quiet.noteDeliveryLoss(ss)
	loss, ok = quiet.DeliveryLoss()
	if !ok || loss < 0.8 {
		t.Fatalf("one bad lane and a one-piece lane: loss %.2f (ok=%v), want about 0.88", loss, ok)
	}
}

// Replacing or waking a lane (Telemost's SwapLane) forgets the loss the old
// lane accumulated: the new lane must not wait out a recovery window for
// the old lane's retransmissions.
func TestStripedSwapLaneResetsDeliveryLoss(t *testing.T) {
	a, _ := newDelayPair(time.Millisecond)
	s := NewStripedTransport([]Transport{a})
	s.noteDeliveryLoss(senderStats{
		pieces: 100, rtx: 88,
		laneSent: [maxStripeLanes]uint64{100},
		laneLost: [maxStripeLanes]uint64{88},
	})
	if loss, ok := s.DeliveryLoss(); !ok || loss < 0.5 {
		t.Fatalf("before the swap: loss %.2f (ok=%v), want the lossy lane's figure", loss, ok)
	}
	na, _ := newDelayPair(time.Millisecond)
	if err := na.Start(); err != nil {
		t.Fatal(err)
	}
	s.SwapLane(0, na)
	if _, ok := s.DeliveryLoss(); ok {
		t.Fatal("the old lane's DeliveryLoss survived SwapLane")
	}
	// A fresh clean sample on the new lane stands on its own.
	s.noteDeliveryLoss(senderStats{
		laneSent: [maxStripeLanes]uint64{10},
		laneLost: [maxStripeLanes]uint64{0},
	})
	if loss, ok := s.DeliveryLoss(); !ok || loss > 0.01 {
		t.Fatalf("after the swap and a clean sample: loss %.2f (ok=%v), want 0", loss, ok)
	}
}

// DeliveryLoss is what the Session reads to leave a carrier that is
// reachable but carries little (session_loss.go): the share of the sends
// that had to be repeated.
func TestStripedDeliveryLoss(t *testing.T) {
	s := NewStripedTransport(nil)
	if _, ok := s.DeliveryLoss(); ok {
		t.Fatal("a carrier that carried nothing reports a loss")
	}
	s.noteDeliveryLoss(senderStats{pieces: 100, rtx: 25})
	loss, ok := s.DeliveryLoss()
	if !ok || math.Abs(loss-0.2) > 0.01 {
		t.Fatalf("100 pieces, 25 resends: %v %v, want 0.2", loss, ok)
	}
	s.noteDeliveryLoss(senderStats{pieces: 200, rtx: 25})
	if loss, _ := s.DeliveryLoss(); math.Abs(loss-0.1) > 0.01 {
		t.Fatalf("a clean window at once: %v, want 0.1 (the average moves, not jumps)", loss)
	}
	// A window with one piece is not a judgement: the figure is let go
	// slowly, so a carrier left for its loss is tried again now and then.
	s.noteDeliveryLoss(senderStats{pieces: 201, rtx: 26})
	aged := 0.1 * lossForget
	if loss, _ := s.DeliveryLoss(); math.Abs(loss-aged) > 0.001 {
		t.Fatalf("a keepalive-sized window: %v, want %v", loss, aged)
	}
	// A stopped stripe (the counters went back) is not a delivery of
	// everything: the last figure stands.
	s.noteDeliveryLoss(senderStats{pieces: 1, rtx: 1})
	if loss, _ := s.DeliveryLoss(); math.Abs(loss-aged) > 0.001 {
		t.Fatalf("a counter reset moved the loss: %v, want %v", loss, aged)
	}
}

// The measurement against real traffic: a carrier that drops half of what
// it is given resends the pieces, a clean one does not.
func TestStripedDeliveryLossSeesALossyCarrier(t *testing.T) {
	pair := func(loss float64) (*StripedTransport, *StripedTransport) {
		var aLanes, bLanes []Transport
		for i := 0; i < 2; i++ {
			a := &lossyLane{loss: loss, delay: 20 * time.Millisecond, rnd: rand.New(rand.NewSource(int64(i + 1)))}
			b := &lossyLane{loss: loss, delay: 20 * time.Millisecond, rnd: rand.New(rand.NewSource(int64(i + 100)))}
			a.peer, b.peer = b, a
			aLanes, bLanes = append(aLanes, a), append(bLanes, b)
		}
		A, B := NewStripedTransport(aLanes), NewStripedTransport(bLanes)
		// The measurement, not the lane pacing: send every piece at once so
		// the loss shows up in the counters within the short drive below.
		A.SetOptions(StripeOptions{NoPacing: true})
		B.SetOptions(StripeOptions{NoPacing: true})
		B.Receive(func([]byte) {})
		if err := A.Start(); err != nil {
			t.Fatal(err)
		}
		if err := B.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = A.Stop(); _ = B.Stop() })
		return A, B
	}
	drive := func(A *StripedTransport) {
		for i := 0; i < 200; i++ {
			if err := A.Send(make([]byte, 200)); err != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
		time.Sleep(1500 * time.Millisecond) // the resends land, nothing is given up yet
		A.noteDeliveryLoss(A.snd.snapshot())
	}
	lossy, _ := pair(0.5)
	drive(lossy)
	loss, ok := lossy.DeliveryLoss()
	t.Logf("half of the pieces dropped: %.2f", loss)
	if !ok || loss < 0.3 {
		t.Errorf("half of the pieces dropped: %v (%v), want a lossy carrier", loss, ok)
	}
	clean, _ := pair(0)
	drive(clean)
	loss, ok = clean.DeliveryLoss()
	t.Logf("nothing dropped: %.2f", loss)
	if !ok || loss > 0.05 {
		t.Errorf("nothing dropped: %v (%v), want a clean carrier", loss, ok)
	}
}
