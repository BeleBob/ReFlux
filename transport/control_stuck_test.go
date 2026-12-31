package transport

import (
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// A carrier that takes nothing must not hold whoever sends control frames:
// TrySend drops the frame once the small control queue is full.
func TestBatchedTrySendNeverWaitsOnAStuckCarrier(t *testing.T) {
	inner := &transientInnerTransport{failures: -1}
	bt := NewBatchedTransport(inner)
	bt.lingerMs = 0
	bt.maxBatchCount = 1
	if err := bt.Start(); err != nil {
		t.Fatal(err)
	}
	defer bt.Stop()

	var accepted, refused int
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 10*ctrlQueueDepth; i++ {
			switch err := bt.TrySend([]byte("ping")); {
			case err == nil:
				accepted++
			case errors.Is(err, ErrQueueFull) && errors.Is(err, ErrCarrierStuck):
				refused++
			default:
				t.Errorf("TrySend: %v", err)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("TrySend blocked on a carrier that takes nothing")
	}
	if accepted == 0 || refused == 0 {
		t.Fatalf("accepted %d, refused %d: the control queue should take some and then refuse", accepted, refused)
	}
}

// Control frames (hello, ping) go ahead of the data already queued.
func TestBatchedControlFramesGoAheadOfQueuedData(t *testing.T) {
	inner := &blockedInnerTransport{entered: make(chan struct{}), release: make(chan struct{})}
	bt := NewBatchedTransport(inner)
	bt.maxBatchCount = 8
	bt.lingerMs = 0
	if err := bt.Start(); err != nil {
		t.Fatal(err)
	}
	defer bt.Stop()

	if err := bt.Send([]byte("first")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-inner.entered: // the flush loop is busy with the first batch
	case <-time.After(time.Second):
		t.Fatal("inner send did not start")
	}
	for _, p := range []string{"d1", "d2", "d3"} {
		if err := bt.Send([]byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	if err := bt.TrySend([]byte("ctrl")); err != nil {
		t.Fatal(err)
	}
	inner.releaseOnce.Do(func() { close(inner.release) })

	eventually(t, "the control frame and the queued data to leave", func() bool {
		return inner.sendCount() >= 3
	})
	inner.mu.Lock()
	sent := append([][]byte(nil), inner.sent...)
	inner.mu.Unlock()
	var got []string
	for _, frame := range sent {
		pkts, err := decodeBatch(frame)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pkts {
			got = append(got, string(p))
		}
	}
	want := []string{"first", "ctrl", "d1", "d2", "d3"}
	if len(got) != len(want) {
		t.Fatalf("frames = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("frames = %q, want %q", got, want)
		}
	}
}

// A flow waits while the carrier is merely slow, but a carrier that has
// refused every frame for stuckAfter no longer holds its senders: the packet
// is dropped, later ones at once, until the carrier takes a frame.
func TestBatchedSendGivesUpOnAStuckCarrierAndRecovers(t *testing.T) {
	inner := &transientInnerTransport{failures: -1, attempts: make(chan struct{}, 64)}
	bt := NewBatchedTransport(inner)
	bt.queue = make(chan []byte, 1)
	bt.maxBatchCount = 1
	bt.lingerMs = 0
	bt.stuckAfter = 100 * time.Millisecond
	if err := bt.Start(); err != nil {
		t.Fatal(err)
	}
	defer bt.Stop()

	if err := bt.Send([]byte("a")); err != nil { // the flush loop takes it and keeps offering it
		t.Fatal(err)
	}
	select {
	case <-inner.attempts:
	case <-time.After(time.Second):
		t.Fatal("the carrier was never offered the batch")
	}
	if err := bt.Send([]byte("b")); err != nil { // fills the queue
		t.Fatal(err)
	}

	start := time.Now()
	if err := bt.Send([]byte("c")); !errors.Is(err, ErrCarrierStuck) {
		t.Fatalf("send to a stuck carrier = %v, want ErrCarrierStuck", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("send waited %v for a stuck carrier", d)
	}
	start = time.Now()
	if err := bt.Send([]byte("d")); !errors.Is(err, ErrCarrierStuck) {
		t.Fatalf("second send = %v, want ErrCarrierStuck", err)
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("send waited %v although the carrier is known to be stuck", d)
	}

	inner.muFailures.Lock()
	inner.failures = 0 // the carrier takes frames again
	inner.muFailures.Unlock()
	deadline := time.Now().Add(3 * time.Second)
	for {
		if err := bt.Send([]byte("e")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("sends still fail after the carrier recovered")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestRetryWaitBacksOffForACarrierThatStaysDown(t *testing.T) {
	for _, tc := range []struct {
		failing time.Duration
		want    time.Duration
	}{
		{0, 10 * time.Millisecond},
		{900 * time.Millisecond, 10 * time.Millisecond},
		{2 * time.Second, 100 * time.Millisecond},
		{time.Minute, 500 * time.Millisecond},
	} {
		if got := retryWait(tc.failing); got != tc.want {
			t.Fatalf("retryWait(%v) = %v, want %v", tc.failing, got, tc.want)
		}
	}
}

// stuckWire is a carrier that takes nothing, like a Direct listener whose
// queue is full because no client ever connected to it.
type stuckWire struct{ negotiationWire }

func (w *stuckWire) Send([]byte) error { return errors.New("direct: queue full") }

// An exit that also listens on a carrier nobody uses must keep serving the
// one its client does use. The unused carrier's queue fills with the exit's
// hellos and pings; the exit's receive path used to block on it for good
// (offering a challenge to a new client sends to every link), after which no
// client could shake hands.
func TestSessionServesNewClientsWhileALinkIsStuck(t *testing.T) {
	client, exit, cw, _ := linkedSessions(t, "script")
	if err := exit.AddTransport("direct", &stuckWire{}, testSessionSecret, testSessionCtx, 110); err != nil {
		t.Fatal(err)
	}
	var got atomic.Int32
	exit.Receive(func([]byte) { got.Add(1) })
	startPair(t, client, exit)

	// Fill the stuck link the way hours of idle keepalives do.
	filled := make(chan struct{})
	go func() {
		defer close(filled)
		for i := 0; i < 3*batchQueueDepth; i++ {
			_ = exit.helloVia("direct")
		}
	}()
	select {
	case <-filled:
	case <-time.After(2 * time.Second):
		t.Error("a hello for the stuck link blocked its sender")
	}

	// The client restarts: the exit offers the new one a challenge on every link.
	_ = client.Stop()
	restarted := restartOn(t, false, cw["script"])
	started := make(chan error, 1)
	go func() { started <- restarted.Start() }()
	select {
	case err := <-started:
		if err != nil {
			t.Fatalf("the exit did not accept the restarted client: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the exit's receive path is blocked on the stuck link")
	}
	eventually(t, "data from the restarted client", func() bool {
		_ = restarted.Send(testIPv4(40, 6))
		return got.Load() > 0
	})
}
