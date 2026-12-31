package transport

import (
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// Defaults for the coalescing layer. Tunable at runtime via env vars so the
// batch size can be matched to the channel's per-message limits without a
// rebuild (OPENFLUX_BATCH_BYTES / OPENFLUX_BATCH_COUNT / OPENFLUX_BATCH_LINGER_MS).
const (
	defaultMaxBatchBytes = 8192
	defaultMaxBatchCount = 64
	defaultLingerMs      = 5
	batchQueueDepth      = 256 // At most 16 MiB of queued packet data.
	ctrlQueueDepth       = 64  // control frames waiting for the carrier, see TrySend
	defaultStuckMs       = 3000
)

// ErrCarrierStuck is what Send returns for a packet when the queue is full
// and the carrier has taken nothing for stuckAfter: the packet is dropped
// (the flows above retransmit) instead of holding its sender while the
// carrier stays down.
var ErrCarrierStuck = errors.New("batched transport: the carrier takes nothing")

// ErrQueueFull is what TrySend returns when the control queue has no room;
// it wraps ErrCarrierStuck so a caller can treat either as "the carrier is
// not taking frames".
var ErrQueueFull = fmt.Errorf("%w: control queue full", ErrCarrierStuck)

// BatchedTransport replaces the old per-packet CompressedTransport. It queues
// outgoing tunnel packets, coalesces bursts into a single framed+zstd batch per
// inner transport message, and splits batches back into packets on receive.
//
// This is the symmetric layer: client and exit node must both use it (they do,
// because main.go wraps both the same way).
//
// BatchedTransport speaks wire-format v2 only. Capability negotiation lives
// in NegotiatedTransport (transport/negotiated.go); the retired wire-v3
// prototype is no longer supported and fails startup if forced.
type BatchedTransport struct {
	Transport

	queue         chan []byte
	lingerMs      int
	maxBatchBytes int
	maxBatchCount int
	// ctrl carries control frames (TrySend): they go out ahead of queued
	// data and a full ctrl drops the frame, so nothing that sends one can be
	// held by a carrier that takes nothing.
	ctrl chan []byte
	// failingSince is when the carrier started refusing frames (unix
	// nanoseconds), 0 while it takes them. A Send that would have to wait
	// gives up once this is stuckAfter old.
	failingSince atomic.Int64
	stuckAfter   time.Duration
	// frameLimit caps a batch below the carrier's frame limit (LimitFrame).
	frameLimit atomic.Int64
	// pacing waits for a carrier that limits its rate (Pace).
	pacing pacing

	running    atomic.Bool
	lifecycle  sync.Mutex
	stopOnce   sync.Once
	stopCh     chan struct{}
	sendErrors atomic.Uint64
	queueWaits atomic.Uint64
	dropped    atomic.Uint64

	mu     sync.RWMutex
	userCb func([]byte)
}

func envInt(name string, def int) int {
	if v := os.Getenv(name); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return def
}

// NewBatchedTransport wraps inner with the coalescing layer. An optional
// batchBytesHint (the first variadic value, when > 0) raises the default batch
// size for a carrier whose per-connection limit is on message COUNT, not bytes
// — see BatchSizeHinter. OPENFLUX_BATCH_BYTES still overrides it.
func NewBatchedTransport(inner Transport, batchBytesHint ...int) *BatchedTransport {
	defBatchBytes := defaultMaxBatchBytes
	if len(batchBytesHint) > 0 && batchBytesHint[0] > 0 {
		defBatchBytes = batchBytesHint[0]
	}
	b := &BatchedTransport{
		Transport:     inner,
		queue:         make(chan []byte, batchQueueDepth),
		ctrl:          make(chan []byte, ctrlQueueDepth),
		stuckAfter:    time.Duration(envInt("OPENFLUX_BATCH_STUCK_MS", defaultStuckMs)) * time.Millisecond,
		lingerMs:      envInt("OPENFLUX_BATCH_LINGER_MS", defaultLingerMs),
		maxBatchBytes: min(envInt("OPENFLUX_BATCH_BYTES", defBatchBytes), maxFrameBytes-65537),
		maxBatchCount: min(envInt("OPENFLUX_BATCH_COUNT", defaultMaxBatchCount), maxFrameRecords-1),
		stopCh:        make(chan struct{}),
	}
	utils.Debugf("[BATCH] created: lingerMs=%d maxBatchBytes=%d maxBatchCount=%d queueCap=%d",
		b.lingerMs, b.maxBatchBytes, b.maxBatchCount, batchQueueDepth)
	return b
}

// LimitFrame keeps every batch at most n bytes (0: no limit), for a carrier
// that refuses bigger frames (FrameLimiter).
func (b *BatchedTransport) LimitFrame(n int) { b.frameLimit.Store(int64(n)) }

// Pace makes batches wait for a carrier that limits how often it sends
// (Pacer) and keeps the queue above it short. Call it before Start.
func (b *BatchedTransport) Pace(p Pacer) { b.pacing.pace(p) }

// SetLinger sets how long a partial batch waits for more frames (ms), unless
// OPENFLUX_BATCH_LINGER_MS overrides it; call before Start.
func (b *BatchedTransport) SetLinger(ms int) {
	if os.Getenv("OPENFLUX_BATCH_LINGER_MS") == "" && ms > 0 {
		b.lingerMs = ms
	}
}

func (b *BatchedTransport) Start() error {
	utils.Debugf("[BATCH] Start() called")
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	if os.Getenv("OPENFLUX_EXPERIMENTAL_WIRE_V3") == "1" {
		return fmt.Errorf("unauthenticated wire-v3 negotiation has been retired; unset OPENFLUX_EXPERIMENTAL_WIRE_V3 and use --negotiate with encryption on both peers")
	}
	select {
	case <-b.stopCh:
		return fmt.Errorf("batched transport is stopped")
	default:
	}
	if b.running.Load() {
		utils.Debugf("[BATCH] Start: already running")
		return nil
	}
	utils.Debugf("[BATCH] Start: starting inner transport")
	if err := b.Transport.Start(); err != nil {
		utils.Debugf("[BATCH] Start: inner Start failed: %v", err)
		return err
	}
	b.running.Store(true)
	go b.flushLoop()
	utils.Debugf("[BATCH] Start: OK")
	return nil
}

func (b *BatchedTransport) Stop() error {
	utils.Debugf("[BATCH] Stop() called")
	b.lifecycle.Lock()
	defer b.lifecycle.Unlock()
	select {
	case <-b.stopCh:
		return nil
	default:
	}
	b.running.Store(false)
	b.stopOnce.Do(func() { close(b.stopCh) })
	return b.Transport.Stop()
}

// Send copies the packet (the caller's buffer may be reused) and enqueues it
// for batching. When the paced queue or the finite queue is full, it waits
// for capacity so the caller applies backpressure instead of losing the
// packet.
func (b *BatchedTransport) Send(data []byte) error {
	if !b.running.Load() {
		return b.dropPacket(data, fmt.Errorf("batched transport is not running"))
	}
	if len(data) > 65535 {
		return b.dropPacket(data, fmt.Errorf("packet too large for batch record: %d bytes", len(data)))
	}
	urgent, ok := b.pacing.admitWaitCheck(data, b.stopCh, b.stuck)
	if !ok {
		if b.stuck() {
			b.noteStuck()
			return b.dropPacket(data, ErrCarrierStuck)
		}
		return b.dropPacket(data, fmt.Errorf("batched transport stopped while waiting for paced queue"))
	}
	p := make([]byte, len(data))
	copy(p, data)
	queue := b.pacing.queueFor(p, urgent, b.queue)
	select {
	case queue <- p:
	case <-b.stopCh:
		b.pacing.done(p)
		return b.dropPacket(data, fmt.Errorf("batched transport is stopped"))
	default:
		// Full: wait for room rather than lose the packet (backpressure);
		// a paced carrier's own queue was already bounded by admit.
		b.queueWaits.Add(1)
		if err := b.waitForQueue(p, queue); err != nil {
			b.pacing.done(p)
			return b.dropPacket(data, err)
		}
	}
	if !b.running.Load() {
		return b.dropPacket(data, fmt.Errorf("batched transport is stopped"))
	}
	utils.Verbosef("[BATCH] Send: enqueued %d bytes (queue %d/%d)",
		len(p), len(b.queue), cap(b.queue))
	return nil
}

// TrySend queues a control frame (hello, ping, challenge) ahead of the data
// and never waits: when the carrier takes nothing and the small control
// queue is full the frame is dropped, which the periodic senders of these
// frames make up for. Send would hold its caller until the carrier took the
// backlog, and a carrier that never does would hold the Session's hello loop,
// keepalive loop and receive path.
func (b *BatchedTransport) TrySend(data []byte) error {
	if !b.running.Load() {
		return fmt.Errorf("batched transport is not running")
	}
	if len(data) > 65535 {
		return fmt.Errorf("packet too large for batch record: %d bytes", len(data))
	}
	p := make([]byte, len(data))
	copy(p, data)
	select {
	case b.ctrl <- p:
		return nil
	default:
		return ErrQueueFull
	}
}

// stuckFor is how long the carrier has been refusing frames, 0 while it
// takes them.
func (b *BatchedTransport) stuckFor() time.Duration {
	since := b.failingSince.Load()
	if since == 0 {
		return 0
	}
	return time.Since(time.Unix(0, since))
}

// stuck reports that the carrier has refused frames for stuckAfter: a Send
// that would have to wait gives up.
func (b *BatchedTransport) stuck() bool {
	return b.stuckAfter > 0 && b.stuckFor() >= b.stuckAfter
}

func (b *BatchedTransport) noteStuck() {
	if utils.Throttled(fmt.Sprintf("batch.stuck.%p", b), time.Minute) {
		utils.Infof("[BATCH] the carrier has taken nothing for %v: packets for it are dropped until it does (%d queued)",
			b.stuckFor().Round(time.Second), len(b.queue))
	}
}

// waitForQueue queues p once the queue has room. A flow feels backpressure
// while the carrier is slow or reconnecting, but is not held by one that has
// taken nothing for stuckAfter: then p is dropped, and so is every later
// packet at once until the carrier takes a frame again.
func (b *BatchedTransport) waitForQueue(p []byte, queue chan []byte) error {
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if b.stuck() {
			b.noteStuck()
			return ErrCarrierStuck
		}
		select {
		case <-b.stopCh:
			return fmt.Errorf("batched transport is stopped")
		case queue <- p:
			return nil
		case <-tick.C:
		}
	}
}

// dropPacket counts a packet lost on Send and logs it at Info, so a drop in
// the tunnel (which only logs Send errors at Debug) still leaves a trace.
func (b *BatchedTransport) dropPacket(data []byte, err error) error {
	n := b.dropped.Add(1)
	utils.Infof("[BATCH] Send dropped %d bytes: %v (dropped=%d)", len(data), err, n)
	return err
}

func (b *BatchedTransport) Stats() TransportStats {
	stats := b.Transport.Stats()
	stats.QueueWaits += b.queueWaits.Load()
	stats.SendRetries += b.sendErrors.Load()
	stats.Dropped += b.dropped.Load()
	return stats
}

func (b *BatchedTransport) Receive(callback func([]byte)) {
	utils.Debugf("[BATCH] Receive: callback installed")
	b.mu.Lock()
	b.userCb = callback
	b.mu.Unlock()

	// Frames here are plaintext and can carry control messages with cookie
	// jars, so their hexdumps need --sensitive as well as -ddd.
	b.Transport.Receive(func(data []byte) {
		utils.Verbosef("[BATCH] Recv: %d wire bytes", len(data))
		if utils.IsVerbose() && utils.Sensitive() {
			utils.Debugf("[BATCH] Recv wire hexdump:\n%s", hex.Dump(data))
		}
		pkts, err := decodeBatch(data)
		if err != nil {
			utils.Debugf("[BATCH] decode error (%d bytes): %v", len(data), err)
			hintCodecMismatch(data, false)
			if utils.IsVerbose() && utils.Sensitive() {
				utils.Debugf("[BATCH] bad frame hexdump:\n%s", hex.Dump(data))
			}
			return
		}
		utils.Verbosef("[BATCH] Recv: decoded %d packets", len(pkts))
		b.mu.RLock()
		cb := b.userCb
		b.mu.RUnlock()
		if cb == nil {
			utils.Debugf("[BATCH] Recv: no callback, dropping %d packets", len(pkts))
			return
		}
		for i, p := range pkts {
			utils.Verbosef("[BATCH] Recv: delivering packet %d/%d size=%d", i+1, len(pkts), len(p))
			if utils.IsVerbose() && utils.Sensitive() {
				utils.Debugf("[BATCH] packet %d hexdump:\n%s", i+1, hex.Dump(p))
			}
			cb(p)
		}
	})
}

// SendErrors counts Transport.Send failures observed by the batching layer.
func (b *BatchedTransport) SendErrors() uint64 { return b.sendErrors.Load() }

func (b *BatchedTransport) recordSendError(err error) {
	b.sendErrors.Add(1)
	utils.Debugf("[BATCH] send error (total=%d): %v", b.sendErrors.Load(), err)
}

func (b *BatchedTransport) flushLoop() {
	utils.Debugf("[BATCH] flushLoop: started")
	// carry: the packet that would have taken the last batch past the
	// carrier's frame limit; it starts the next one.
	var carry []byte
	for b.running.Load() {
		first := []byte(nil)
		fromSmall, fromCtrl := false, false
		if pkt, ok := b.takeCtrl(); ok {
			first, fromCtrl = pkt, true
		} else if carry != nil {
			first, carry = carry, nil
		} else {
			var ok bool
			if first, fromSmall, fromCtrl, ok = b.nextPacket(); !ok {
				utils.Debugf("[BATCH] flushLoop: stop signal, exiting")
				return
			}
			utils.Verbosef("[BATCH] flushLoop: dequeued first packet size=%d (queue %d/%d)",
				len(first), len(b.queue), cap(b.queue))
		}

		// Control frames go ahead of data and do not wait for a pacer: the
		// sender that owns them never blocks, and they must be tried before
		// queued bulk traffic.
		if fromCtrl {
			b.sendCtrlBatch(first)
			continue
		}

		// A batch of only small packets (DNS, SYN, single ACKs) does not
		// wait for the carrier and goes ahead of its queue (UrgentSender):
		// a new connection does not stand behind a download.
		if fromSmall {
			b.sendSmallBatch(first)
			continue
		}

		// A paced carrier first: what queues while it cannot send joins
		// this batch. A small packet arriving meanwhile preempts the wait.
		small, ok := b.pacing.waitReady(b.stopCh)
		if !ok {
			utils.Debugf("[BATCH] flushLoop: stop while paced, exiting")
			return
		}
		if small != nil {
			carry = first
			b.sendSmallBatch(small)
			continue
		}
		// Everything already queued (burst coalescing), then a brief linger
		// for stragglers: negligible next to the channel RTT, but it fills
		// batches during steady bulk transfer.
		batch, size, next, stopped := fillBatch(b.pacing.urgent, b.queue, b.stopCh, first,
			b.maxBatchBytes, b.maxBatchCount, b.lingerMs, int(b.frameLimit.Load()))
		if stopped {
			utils.Debugf("[BATCH] flushLoop: stop during linger, exiting")
			return
		}
		b.pacing.done(batch...)
		carry = next
		utils.Verbosef("[BATCH] flushLoop: collected %d packets, %d bytes", len(batch), size)

		encoded := encodeBatch(batch)
		utils.Verbosef("[BATCH] flushLoop: sending batch of %d packets (%d raw -> %d wire bytes)",
			len(batch), size, len(encoded))
		if utils.IsVerbose() && utils.Sensitive() {
			utils.Debugf("[BATCH] flushLoop: batch hexdump:\n%s", hex.Dump(encoded))
		}
		if !b.sendEncoded(encoded, false) {
			utils.Debugf("[BATCH] flushLoop: stop while sending, exiting")
			return
		}
	}
	utils.Debugf("[BATCH] flushLoop: exit (running=false)")
}

// takeCtrl removes a waiting control frame, if any.
func (b *BatchedTransport) takeCtrl() ([]byte, bool) {
	select {
	case pkt := <-b.ctrl:
		return pkt, true
	default:
		return nil, false
	}
}

// nextPacket waits for a control, small, urgent or queued packet; false once
// stop closes. Control frames wake the loop here, so TrySend can enqueue one
// on an idle batcher.
func (b *BatchedTransport) nextPacket() (pkt []byte, fromSmall, fromCtrl, ok bool) {
	if pkt, ok = b.takeCtrl(); ok {
		return pkt, false, true, true
	}
	if pkt, ok = b.pacing.takeSmall(); ok {
		return pkt, true, false, true
	}
	select {
	case pkt = <-b.pacing.urgent:
		return pkt, false, false, true
	default:
	}
	select {
	case <-b.stopCh:
		return nil, false, false, false
	case pkt = <-b.ctrl:
		return pkt, false, true, true
	case pkt = <-b.pacing.small:
		return pkt, true, false, true
	case pkt = <-b.pacing.urgent:
		return pkt, false, false, true
	case pkt = <-b.queue:
		return pkt, false, false, true
	}
}

// sendCtrlBatch sends one control frame ahead of queued data and without
// waiting for a pacer. Frames arrive here rarely (hello while a handshake is
// pending, keepalive pings, peer offers), so one frame per batch is enough.
func (b *BatchedTransport) sendCtrlBatch(first []byte) {
	encoded := encodeBatch([][]byte{first})
	utils.Verbosef("[BATCH] flushLoop: sending control frame (%d wire bytes)", len(encoded))
	if utils.IsVerbose() && utils.Sensitive() {
		utils.Debugf("[BATCH] flushLoop: control frame hexdump:\n%s", hex.Dump(encoded))
	}
	b.sendEncoded(encoded, true)
}

// sendSmallBatch sends a batch of only small packets at once, ahead of the
// frames the carrier has queued when it takes urgent ones (UrgentSender).
func (b *BatchedTransport) sendSmallBatch(first []byte) {
	maxBytes := b.maxBatchBytes
	if limit := int(b.frameLimit.Load()); limit > 0 && limit < maxBytes {
		maxBytes = limit
	}
	batch := b.pacing.smallBatch(first, maxBytes, b.maxBatchCount)
	b.pacing.done(batch...)
	encoded := encodeBatch(batch)
	utils.Verbosef("[BATCH] flushLoop: sending small batch of %d packets (%d wire bytes)",
		len(batch), len(encoded))
	if utils.IsVerbose() && utils.Sensitive() {
		utils.Debugf("[BATCH] flushLoop: batch hexdump:\n%s", hex.Dump(encoded))
	}
	b.sendEncoded(encoded, true)
}

// sendEncoded hands a frame to the carrier and keeps it ahead of later ones
// while the carrier is full or reconnecting. A finite wait avoids spinning
// on a nonblocking Send; urgent sends the frame ahead of the carrier's own
// queue when it takes urgent frames. False once the batcher stopped.
func (b *BatchedTransport) sendEncoded(encoded []byte, urgent bool) bool {
	for b.running.Load() {
		var err error
		if urgent {
			if u, ok := b.Transport.(UrgentSender); ok {
				err = u.SendUrgent(encoded)
			} else {
				err = b.Transport.Send(encoded)
			}
		} else {
			err = b.Transport.Send(encoded)
		}
		if err == nil {
			b.failingSince.Store(0)
			utils.Verbosef("[BATCH] flushLoop: batch sent OK")
			return true
		}
		b.recordSendError(err)
		b.failingSince.CompareAndSwap(0, time.Now().UnixNano())
		// Keep this batch ahead of later ones while the carrier is full or
		// reconnecting. A finite wait avoids spinning on a nonblocking Send;
		// a carrier that stays down is asked less and less often.
		timer := time.NewTimer(retryWait(b.stuckFor()))
		select {
		case <-b.stopCh:
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
}

// retryWait is the pause before the pending batch is offered to the carrier
// again, given how long the carrier has been refusing: a hiccup is retried at
// once, a carrier that stays down every half second.
func retryWait(failing time.Duration) time.Duration {
	switch {
	case failing < time.Second:
		return 10 * time.Millisecond
	case failing < 5*time.Second:
		return 100 * time.Millisecond
	default:
		return 500 * time.Millisecond
	}
}
