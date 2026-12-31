package transport

import (
	"bytes"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// gatePacer is a carrier that may send one frame per value on gate (all of
// them once gate is closed).
type gatePacer struct {
	fakeTransport
	gate  chan struct{}
	limit int
	waits atomic.Int32
}

func (g *gatePacer) WaitSend(stop <-chan struct{}) bool {
	g.waits.Add(1)
	select {
	case <-g.gate:
		return true
	case <-stop:
		return false
	}
}

func (g *gatePacer) QueueBytes() int { return g.limit }

// Over a carrier that may send only now and then (Mail.ru allows a
// connection about five messages a second), what queues while it waits
// goes out in one frame. Before, each packet left in a frame of its own as
// it came, and traffic spent the carrier's allowance packet by packet.
func TestPacedLayersCloseABatchOnlyWhenTheCarrierCanSend(t *testing.T) {
	for _, layer := range []string{"batched", "codec"} {
		t.Run(layer, func(t *testing.T) {
			inner := &gatePacer{gate: make(chan struct{}), limit: 1 << 20}
			var l Transport
			if layer == "batched" {
				b := NewBatchedTransport(inner)
				b.Pace(inner)
				l = b
			} else {
				// A codec straight over a pacer (keyless classic mode)
				// paces by itself.
				l = NewCodecTransport(inner, CodecBatched, false)
			}
			if err := l.Start(); err != nil {
				t.Fatal(err)
			}
			defer l.Stop()

			const n = 10
			for i := 0; i < n; i++ {
				if err := l.Send([]byte{byte(i), 0xAA, 0xBB}); err != nil {
					t.Fatal(err)
				}
			}
			eventually(t, "the layer waiting for the carrier", func() bool { return inner.waits.Load() == 1 })
			time.Sleep(20 * time.Millisecond)
			if c := inner.sendCount(); c != 0 {
				t.Fatalf("%d frames went out before the carrier could send", c)
			}
			inner.gate <- struct{}{}
			eventually(t, "one frame", func() bool { return inner.sendCount() == 1 })
			pkts, err := decodeBatch(inner.firstSent())
			if err != nil {
				t.Fatal(err)
			}
			if len(pkts) != n {
				t.Fatalf("the frame carries %d packets, want all %d queued", len(pkts), n)
			}
		})
	}
}

// A paced queue holds a second or so of bulk (QueueBytes). One flow may
// take only its share (half the queue, at least 6 KiB), so a download cannot
// keep a page opened meanwhile out; a packet that does not fit waits for
// room instead of being dropped; and small packets (handshakes,
// acknowledgements, DNS) always get in.
func TestPacedQueueSharesItsRoomBetweenFlows(t *testing.T) {
	const limit = 16 << 10
	inner := &gatePacer{gate: make(chan struct{}), limit: limit}
	b := NewBatchedTransport(inner)
	b.Pace(inner)
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Stop()

	// A 1000-byte UDP packet of the flow from source port port.
	bulk := func(port byte) []byte {
		p := testIPv4(1000, 17)
		p[21] = port
		return p
	}
	// One flow fills its 8 KiB share.
	for i := 0; i < 8; i++ {
		if err := b.Send(bulk(1)); err != nil {
			t.Fatalf("flow up to its share: %v", err)
		}
	}
	// The next packet of that flow waits for room instead of being dropped.
	waiting := make(chan error, 1)
	go func() { waiting <- b.Send(bulk(1)) }()
	select {
	case err := <-waiting:
		t.Fatalf("a flow past its share returned %v instead of waiting", err)
	case <-time.After(50 * time.Millisecond):
	}
	// Another flow gets in beside the waiting one.
	if err := b.Send(bulk(2)); err != nil {
		t.Fatalf("another flow while the queue has room: %v", err)
	}
	if err := b.Send(testIPv4(60, 6)); err != nil {
		t.Fatalf("a small packet was refused: %v", err)
	}

	close(inner.gate)
	select {
	case err := <-waiting:
		if err != nil {
			t.Fatalf("waiting packet failed after room freed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiting packet was not queued after the queue drained")
	}
	eventually(t, "the queue drained", func() bool { return b.pacing.queuedBytes() == 0 })
	if got := b.Stats().Dropped; got != 0 {
		t.Fatalf("dropped %d packets, want 0", got)
	}
}

// A TLS flight of four full segments (about 4.8 KiB with their Session
// envelopes) of one flow fits the per-flow share of a 6 KiB share without
// waiting or dropping, even on a carrier whose whole queue is 8 KiB.
func TestPacedQueueAcceptsTLSFlight(t *testing.T) {
	inner := &gatePacer{gate: make(chan struct{}), limit: 8 << 10}
	b := NewBatchedTransport(inner)
	b.Pace(inner)
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer b.Stop()

	var flight [][]byte
	total := 0
	for i, size := range []int{1172, 1172, 1172, 993} {
		env := &control.Envelope{Kind: control.KindIPv4, Role: control.RoleClient, Data: &control.DataTail{Sequence: uint64(i)}}
		raw, err := env.Encode()
		if err != nil {
			t.Fatal(err)
		}
		pkt := testIPv4(size, 6)
		if len(pkt) >= 24 {
			pkt[20], pkt[21], pkt[22], pkt[23] = 0x9c, 0x40, 0x01, 0xbb // 40000 -> 443
		}
		p := append(raw, pkt...)
		flight = append(flight, p)
		total += len(p)
	}
	sent := make(chan error, 1)
	go func() {
		for _, p := range flight {
			if err := b.Send(p); err != nil {
				sent <- err
				return
			}
		}
		sent <- nil
	}()
	select {
	case err := <-sent:
		if err != nil {
			t.Fatalf("TLS flight was dropped: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("TLS flight waited for pacing room instead of fitting its flow share")
	}
	if got := b.Stats().Dropped; got != 0 {
		t.Fatalf("TLS flight dropped %d packet(s)", got)
	}
	if got := b.Backlog(); got != int64(total) {
		t.Fatalf("backlog = %d, want %d bytes of the flight", got, total)
	}
	close(inner.gate)
}

// If the transport stops while a paced Send waits for room, the Send fails
// and is counted as a dropped packet.
func TestPacedWaitStopsWithTransport(t *testing.T) {
	inner := &gatePacer{gate: make(chan struct{}), limit: 8 << 10}
	b := NewBatchedTransport(inner)
	b.Pace(inner)
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	bulk := func(chunk byte) []byte {
		p := testIPv4(1000, 17)
		p[21] = 1
		p[29] = chunk
		return p
	}
	for i := 0; i < 6; i++ { // 6 KiB fills the flow share
		if err := b.Send(bulk(byte(i))); err != nil {
			t.Fatal(err)
		}
	}
	waiting := make(chan error, 1)
	go func() { waiting <- b.Send(bulk(9)) }()
	select {
	case err := <-waiting:
		t.Fatalf("send returned %v before room", err)
	case <-time.After(50 * time.Millisecond):
	}
	if err := b.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-waiting:
		if err == nil {
			t.Fatal("send succeeded after stop")
		}
	case <-time.After(time.Second):
		t.Fatal("stop did not unblock the paced send")
	}
	if got := b.Stats().Dropped; got != 1 {
		t.Fatalf("dropped = %d, want 1", got)
	}
}

// pacedWire is a limitedWire that sends at most one frame per every.
type pacedWire struct {
	limitedWire
	every  time.Duration
	lastMu sync.Mutex
	last   time.Time
	frames atomic.Int32
}

func (w *pacedWire) WaitSend(stop <-chan struct{}) bool {
	w.lastMu.Lock()
	next := w.last.Add(w.every)
	w.lastMu.Unlock()
	select {
	case <-time.After(time.Until(next)):
		return true
	case <-stop:
		return false
	}
}

func (w *pacedWire) QueueBytes() int { return 1 << 20 }

func (w *pacedWire) Send(p []byte) error {
	w.lastMu.Lock()
	w.last = time.Now()
	w.lastMu.Unlock()
	w.frames.Add(1)
	return w.limitedWire.Send(p)
}

// A Session over a pacer sends fewer, fuller frames: packets that come
// every 10 ms over a carrier that sends every 50 ms share frames, in order.
func TestSessionWaitsForAPacedCarrier(t *testing.T) {
	a := &pacedWire{limitedWire: limitedWire{limit: 3060}, every: 50 * time.Millisecond}
	b := &pacedWire{limitedWire: limitedWire{limit: 3060}, every: 50 * time.Millisecond}
	a.peer, b.peer = &b.negotiationWire, &a.negotiationWire

	params := PeerParameters{Capabilities: CapabilityIPv4 | CapabilityTCP | CapabilityUDP, MaxPacketSize: 1500}
	client, err := NewSession(params, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.AddTransport("primary", a, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	exit, err := NewSession(params, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := exit.AddTransport("primary", b, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Stop(); _ = exit.Stop() })

	var mu sync.Mutex
	var got [][]byte
	exit.Receive(func(p []byte) {
		mu.Lock()
		got = append(got, append([]byte(nil), p...))
		mu.Unlock()
	})
	errs := make(chan error, 2)
	go func() { errs <- client.Start() }()
	go func() { errs <- exit.Start() }()
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("handshake timeout")
		}
	}

	before := a.frames.Load()
	var sent [][]byte
	for i := 0; i < 40; i++ {
		p := testIPv4(100, 17)
		p[30] = byte(i)
		sent = append(sent, p)
		if err := client.Send(p); err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	eventually(t, "every packet delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(got) == len(sent)
	})
	mu.Lock()
	for i := range sent {
		if !bytes.Equal(got[i], sent[i]) {
			t.Fatalf("packet %d changed or out of order", i)
		}
	}
	mu.Unlock()
	// 40 packets over about 400 ms: about 8 frames, a few more for pings.
	if n := a.frames.Load() - before; n > 15 {
		t.Fatalf("%d frames for 40 packets over a carrier that sends every 50 ms", n)
	}
}
