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
