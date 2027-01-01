package transport

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// Classic-mode codec names, as --codec and openflux:// links spell them.
const (
	CodecBatched = "batched"
	CodecLegacy  = "legacy"
)

// Codec fallback timing for the side that speaks first (the client): with
// nothing heard from the peer, the other framing is tried codecFirstFallback
// after the first send, then the two alternate every codecFallbackEvery.
// That is faster than the KDF context rotation (see EncryptedTransport), so
// both framings get tried under every candidate context.
const (
	codecFirstFallback = 2 * time.Second
	codecFallbackEvery = time.Second
)

// CodecTransport is the classic (non-Session) mode's codec. It replaces the
// fixed BatchedTransport / CompressedTransport pair, which had to match on
// both peers: batched against legacy dropped every packet in silence.
//
// The two framings never collide on their first byte:
//
//	batch-v2  0x02         many packets per frame, zstd when it helps
//	legacy    0x00 / 0x1F  one packet per frame, raw / LZ4
//
// so every frame is decoded whichever framing it uses, and the sending
// framing follows the peer:
//
//   - once the peer has sent a batch frame (an empty one is the probe the
//     iOS fork's adaptive codec sends), frames go out batched;
//   - once it has sent only legacy frames, they go out legacy;
//   - before anything is heard, the preferred framing is used; the
//     initiating side (the client) switches to the other one when the peer
//     stays silent, so a peer that decodes only one framing still gets
//     through.
//
// Old batched-only or legacy-only peers therefore keep working, and
// updated peers converge on batching.
type CodecTransport struct {
	Transport

	preferred bool // true: batched
	initiator bool

	batchNow   atomic.Bool // current send framing before the peer is known
	peerBatch  atomic.Bool
	peerLegacy atomic.Bool
	heard      atomic.Bool
	firstSend  atomic.Int64
	lastSwitch atomic.Int64

	queue         chan []byte
	lingerMs      int
	maxBatchBytes int
	maxBatchCount int
	// frameLimit caps a batch below the carrier's frame limit (LimitFrame).
	frameLimit atomic.Int64
	// pacing waits for a carrier that limits its rate (Pace).
	pacing pacing

	running   atomic.Bool
	lifecycle sync.Mutex
	stopOnce  sync.Once
	stopCh    chan struct{}

	mu     sync.RWMutex
	userCb func([]byte)

	sendErrors atomic.Uint64
	dropped    atomic.Uint64
	unknown    atomic.Uint64
}

// NewCodecTransport wraps inner. preferred is CodecBatched (also when
// empty) or CodecLegacy; initiator is true on the side that speaks first.
func NewCodecTransport(inner Transport, preferred string, initiator bool) *CodecTransport {
	c := &CodecTransport{
		Transport:     inner,
		preferred:     preferred != CodecLegacy,
		initiator:     initiator,
		queue:         make(chan []byte, batchQueueDepth),
		lingerMs:      envInt("OPENFLUX_BATCH_LINGER_MS", defaultLingerMs),
		maxBatchBytes: min(envInt("OPENFLUX_BATCH_BYTES", defaultMaxBatchBytes), maxFrameBytes-65537),
		maxBatchCount: min(envInt("OPENFLUX_BATCH_COUNT", defaultMaxBatchCount), maxFrameRecords-1),
		stopCh:        make(chan struct{}),
	}
	c.batchNow.Store(c.preferred)
	// Straight over a carrier that refuses big frames (keyless classic
	// mode); under a Session, newLink sets the limit.
	c.LimitFrame(batchBudget(inner))
	if p := pacerOf(inner); p != nil {
		c.Pace(p)
	}
	utils.Debugf("[CODEC] created: preferred=%s initiator=%v (both framings accepted on receive)",
		codecName(c.preferred), initiator)
	return c
}

func codecName(batch bool) string {
	if batch {
		return CodecBatched
	}
	return CodecLegacy
}

// Current names the framing frames are sent in now.
func (c *CodecTransport) Current() string { return codecName(c.sendBatch()) }

// Wake forwards a wake to the carrier underneath (transport.Waker), for a
// classic profile without a Session around it.
func (c *CodecTransport) Wake() {
	if w, ok := c.Transport.(Waker); ok {
		w.Wake()
	}
}

func (c *CodecTransport) Start() error {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	select {
	case <-c.stopCh:
		return fmt.Errorf("codec transport is stopped")
	default:
	}
	if c.running.Load() {
		return nil
	}
	if err := c.Transport.Start(); err != nil {
		return err
	}
	c.running.Store(true)
	go c.flushLoop()
	return nil
}

func (c *CodecTransport) Stop() error {
	c.lifecycle.Lock()
	defer c.lifecycle.Unlock()
	select {
	case <-c.stopCh:
		return nil
	default:
	}
	c.running.Store(false)
	c.stopOnce.Do(func() { close(c.stopCh) })
	return c.Transport.Stop()
}

// Send copies the packet and queues it, waiting for room when the queue is
// full instead of dropping it (TCP retransmits what is lost).
func (c *CodecTransport) Send(data []byte) error {
	if !c.running.Load() {
		return c.dropPacket(data, fmt.Errorf("codec transport is not running"))
	}
	if len(data) > 65535 {
		return c.dropPacket(data, fmt.Errorf("packet too large for a frame: %d bytes", len(data)))
	}
	urgent, ok := c.pacing.admitWait(data, c.stopCh)
	if !ok {
		return c.dropPacket(data, fmt.Errorf("codec transport stopped while waiting for paced queue"))
	}
	p := append([]byte(nil), data...)
	queue := c.pacing.queueFor(p, urgent, c.queue)
	select {
	case queue <- p:
		return nil
	case <-c.stopCh:
		c.pacing.done(p)
		return c.dropPacket(data, fmt.Errorf("codec transport is stopped"))
	}
}

func (c *CodecTransport) dropPacket(data []byte, err error) error {
	n := c.dropped.Add(1)
	utils.Infof("[CODEC] Send dropped %d bytes: %v (dropped=%d)", len(data), err, n)
	return err
}

func (c *CodecTransport) Receive(callback func([]byte)) {
	c.mu.Lock()
	c.userCb = callback
	c.mu.Unlock()
	c.Transport.Receive(c.receive)
}

func (c *CodecTransport) receive(data []byte) {
	if len(data) == 0 {
		return
	}
	var pkts [][]byte
	switch data[0] {
	case batchFormatVersion:
		p, err := decodeBatch(data)
		if err != nil {
			utils.Debugf("[CODEC] batch frame (%d bytes) undecodable: %v", len(data), err)
			return
		}
		pkts = p
		if !c.peerBatch.Swap(true) {
			utils.Debugf("[CODEC] peer sends batch-v2 frames: sending batched from now on")
		}
	case 0x00, CompressionMarker:
		if len(data) == 1 {
			// A lone 0x00 is a carrier keepalive (Volga sends one through
			// its relay), not a frame of the peer's codec.
			return
		}
		p, err := decompress(data)
		if err != nil {
			utils.Debugf("[CODEC] legacy frame (%d bytes) undecodable: %v", len(data), err)
			return
		}
		pkts = [][]byte{p}
		if !c.peerLegacy.Swap(true) && !c.peerBatch.Load() {
			utils.Debugf("[CODEC] peer sends legacy frames: sending legacy until it sends a batch frame")
		}
	default:
		n := c.unknown.Add(1)
		if utils.Throttled("codec.unknown", 30*time.Second) {
			utils.Infof("[CODEC] %d frame(s) from the peer in no classic framing (first bytes % x)%s",
				n, data[:min(len(data), 4)], layeringHint(data))
		}
		return
	}
	if !c.heard.Swap(true) {
		mode := c.Current()
		if c.initiator && mode != codecName(c.preferred) {
			utils.Infof("[CODEC] peer answered in %s framing (preferred was %s): staying on it", mode, codecName(c.preferred))
		} else {
			utils.Debugf("[CODEC] peer heard; sending %s", mode)
		}
	}
	c.mu.RLock()
	cb := c.userCb
	c.mu.RUnlock()
	if cb == nil {
		return
	}
	for _, p := range pkts {
		if len(p) > 0 {
			cb(p)
		}
	}
}

// layeringHint explains a frame that is neither framing.
func layeringHint(p []byte) string {
	if len(p) >= 3 && p[0] == encryptedMagic[0] && p[1] == encryptedMagic[1] && p[2] == encryptedMagic[2] {
		return ": an encrypted record outside any codec, i.e. the peer runs a Session (--negotiate / --transports / .conf / a Session profile)"
	}
	if p[0]>>4 == 4 {
		return ": a bare IPv4 packet (a peer without any codec)"
	}
	return ""
}

// sendBatch picks the framing for the next frame.
func (c *CodecTransport) sendBatch() bool {
	if c.peerBatch.Load() {
		return true
	}
	if c.peerLegacy.Load() {
		return false
	}
	if !c.initiator || c.heard.Load() {
		return c.batchNow.Load()
	}
	now := time.Now().UnixNano()
	first := c.firstSend.Load()
	if first == 0 {
		c.firstSend.CompareAndSwap(0, now)
		c.lastSwitch.Store(now)
		return c.batchNow.Load()
	}
	last := c.lastSwitch.Load()
	wait := codecFallbackEvery
	if last == first {
		wait = codecFirstFallback
	}
	if time.Duration(now-last) >= wait && c.lastSwitch.CompareAndSwap(last, now) {
		was := c.batchNow.Load()
		c.batchNow.Store(!was)
		if utils.Throttled("codec.fallback", 10*time.Second) {
			utils.Infof("[CODEC] no answer from the peer in %s framing; trying %s", codecName(was), codecName(!was))
		}
	}
	return c.batchNow.Load()
}

func (c *CodecTransport) flushLoop() {
	// carry: the packet that would have taken the last batch past the
	// carrier's frame limit; it starts the next one.
	var carry []byte
	for c.running.Load() {
		first := carry
		carry = nil
		fromSmall := false
		if first == nil {
			if pkt, ok := c.pacing.takeSmall(); ok {
				first, fromSmall = pkt, true
			} else {
				var ok bool
				if first, fromSmall, ok = c.pacing.nextPacket(c.queue, c.stopCh); !ok {
					return
				}
			}
		}
		// A batch of only small packets goes out at once, ahead of the
		// carrier's queue (UrgentSender), without waiting for the pacer.
		if fromSmall {
			c.sendSmallBatch(first)
			continue
		}
		small, ok := c.pacing.waitReady(c.stopCh)
		if !ok {
			return
		}
		if small != nil {
			carry = first
			c.sendSmallBatch(small)
			continue
		}
		if !c.sendBatch() {
			c.pacing.done(first)
			c.write(compress(first))
			continue
		}
		batch, _, next, stopped := fillBatch(c.pacing.urgent, c.queue, c.stopCh, first,
			c.maxBatchBytes, c.maxBatchCount, c.lingerMs, int(c.frameLimit.Load()))
		if stopped {
			return
		}
		c.pacing.done(batch...)
		carry = next
		c.write(encodeBatch(batch))
	}
}

// sendSmallBatch sends a batch of only small packets at once, ahead of the
// frames the carrier has queued when it takes urgent ones (UrgentSender).
func (c *CodecTransport) sendSmallBatch(first []byte) {
	if !c.sendBatch() {
		c.pacing.done(first)
		c.write(compress(first))
		return
	}
	maxBytes := c.maxBatchBytes
	if limit := int(c.frameLimit.Load()); limit > 0 && limit < maxBytes {
		maxBytes = limit
	}
	batch := c.pacing.smallBatch(first, maxBytes, c.maxBatchCount)
	c.pacing.done(batch...)
	c.writeUrgent(encodeBatch(batch))
}

// writeUrgent writes a small packet's frame ahead of the carrier's queue
// when it takes urgent frames (UrgentSender).
func (c *CodecTransport) writeUrgent(frame []byte) {
	var err error
	if u, ok := c.Transport.(UrgentSender); ok {
		err = u.SendUrgent(frame)
	} else {
		err = c.Transport.Send(frame)
	}
	if err != nil {
		n := c.sendErrors.Add(1)
		utils.Debugf("[CODEC] send error (total=%d): %v", n, err)
	}
}

// LimitFrame keeps every batch at most n bytes (0: no limit), for a carrier
// that refuses bigger frames (FrameLimiter).
func (c *CodecTransport) LimitFrame(n int) { c.frameLimit.Store(int64(n)) }

// Pace makes frames wait for a carrier that limits how often it sends
// (Pacer) and keeps the queue above it short. Call it before Start.
func (c *CodecTransport) Pace(p Pacer) { c.pacing.pace(p) }

func (c *CodecTransport) write(frame []byte) {
	if err := c.Transport.Send(frame); err != nil {
		n := c.sendErrors.Add(1)
		utils.Debugf("[CODEC] send error (total=%d): %v", n, err)
	}
}

// SendErrors counts Transport.Send failures seen by the codec.
func (c *CodecTransport) SendErrors() uint64 { return c.sendErrors.Load() }

func (c *CodecTransport) Stats() TransportStats {
	stats := c.Transport.Stats()
	stats.Dropped += c.dropped.Load()
	return stats
}
