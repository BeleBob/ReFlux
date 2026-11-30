package transport

import (
	"testing"
	"time"
)

// The reorder buffer must not hold its lock while it waits for the
// deliverer: a deliverer stuck behind a carrier that takes no pieces (a
// stripe's own Send waits for the lane window) would otherwise freeze the
// stats, the acks and every lane's read loop for good. An exit's cups
// stripe stopped reporting on 2026-11-26 and never came back; this is how
// that can happen.
func TestReorderBufferNeverBlocksUnderItsLock(t *testing.T) {
	block := make(chan struct{})
	started := make(chan struct{}, 1)
	r := newReorderBuffer(func([]byte, bool) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-block
	})
	const pieces = 8192 + 64 // more than the out channel holds
	pushed := make(chan struct{})
	go func() {
		defer close(pushed)
		for i := 0; i < pieces; i++ {
			r.push(uint32(i), 0, []byte{byte(i)})
		}
	}()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the deliverer was never called")
	}
	select {
	case <-pushed:
	case <-time.After(5 * time.Second):
		t.Fatal("push blocked: the buffer holds its lock while the deliverer is stuck")
	}
	// Whoever reports the stripe's figures must still get the lock.
	read := make(chan struct{}, 1)
	go func() { r.snapshot(); read <- struct{}{} }()
	select {
	case <-read:
	case <-time.After(2 * time.Second):
		t.Fatal("snapshot blocked: a stuck drain holds the lock")
	}
	close(block)
	deadline := time.Now().Add(5 * time.Second)
	for {
		delivered, _, _, buffered, _ := r.snapshot()
		if delivered == pieces && buffered == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d pieces delivered, %d left buffered", delivered, pieces, buffered)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// With the delivery channel full and pieces still sitting in the ring,
// push must not spin under r.mu when a piece arrives ahead of the window
// or with a low mark ahead of r.next: the deliverer waits behind the
// same lock, so skipToLocked(lowestLocked(...)) cannot move r.next. On
// the old code the pushes below spin holding r.mu forever (2026-11-30:
// an exit burned a core for hours and froze its whole stripe this way).
func TestStripePushDoesNotSpinWhenTheDeliveryChannelIsFull(t *testing.T) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	started := make(chan struct{}, 1)
	r := newReorderBuffer(func([]byte, bool) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-stop
	})

	// Piece 0 wakes the deliverer so it blocks on stop; then fill r.out
	// and the entire ring so r.next stays stuck on the first buffered slot.
	r.push(0, 0, []byte{0})
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("the deliverer was never called")
	}
	fill := cap(r.out) + reorderWindow
	for i := 1; i <= fill; i++ {
		r.push(uint32(i), 0, []byte{byte(i)})
	}

	// Push one piece beyond the window (within [reorderWindow, 2*reorderWindow)
	// of r.next so it does not trigger resyncLocked). On the old code this
	// last push spins holding r.mu forever.
	far := uint32(fill + 2)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.push(far, far-1, []byte{1})
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("push spun holding r.mu with a full delivery channel and ring")
	}

	// A piece whose low mark is ahead of r.next (within reorderWindow) hits
	// the low-mark skip loop; on the old code that also spins holding r.mu.
	low := uint32(cap(r.out) + 6)
	doneLow := make(chan struct{})
	go func() {
		defer close(doneLow)
		r.push(low+2, low, []byte{2})
	}()
	select {
	case <-doneLow:
	case <-time.After(2 * time.Second):
		t.Fatal("push spun in the low-mark loop holding r.mu")
	}

	// Skipping over buffered pieces must keep r.count exact, and run() must
	// not spin when r.next itself is buffered and waiting for r.out.
	_, skipped, _, buffered, _ := r.snapshot()
	if skipped != 5 || buffered != reorderWindow-4 {
		t.Fatalf("skipped=%d buffered=%d, want 5 and %d", skipped, buffered, reorderWindow-4)
	}
	r.mu.Lock()
	r.hole = 10 * time.Millisecond
	r.mu.Unlock()
	runDone := make(chan struct{})
	defer close(runDone)
	go r.run(runDone)
	time.Sleep(30 * time.Millisecond)
	read := make(chan struct{}, 1)
	go func() {
		r.snapshot()
		read <- struct{}{}
	}()
	select {
	case <-read:
	case <-time.After(2 * time.Second):
		t.Fatal("run spun holding r.mu with a full delivery channel")
	}
}
