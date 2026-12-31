package transport

import (
	"bytes"
	"sync"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// Pacer is a carrier whose service limits how often a connection may send:
// since 2026-10-14 Mail.ru's document server drops a connection that writes
// more than about five messages a second beyond a burst ("access deny").
// The batching layers above such a carrier close a batch only once the
// carrier can send it at once, so each frame carries everything that queued
// meanwhile, and they keep a short queue: one that takes seconds to drain
// delays every flow by as much and stalls TCP in retransmission backoff.
type Pacer interface {
	// WaitSend blocks until the carrier can write a frame without waiting.
	// It returns false once stop is closed or the carrier stops.
	WaitSend(stop <-chan struct{}) bool
	// QueueBytes is how many bytes of bulk packets may wait above the
	// carrier, a second or two of what it sends; one flow may hold half.
	QueueBytes() int
}

// smallPacket is the size up to which a packet always joins a paced queue:
// TCP handshakes and acknowledgements, DNS and Session control messages
// (with their 78-byte envelope). Dropping them for the bulk ahead of them
// would make new connections wait for retransmissions, seconds each.
const smallPacket = 300

// UrgentSender is a transport that takes a frame ahead of the frames it has
// queued. The batching layer sends a batch of only small packets through it
// while the carrier is busy with a download.
type UrgentSender interface {
	SendUrgent(data []byte) error
}

// readyPacer is a Pacer that can say whether it can take a frame now.
type readyPacer interface {
	Ready() bool
}

// pacing is the queue discipline of a batching layer above a Pacer; the
// zero value (no pacer) admits everything and never waits.
//
// A bulk packet joins the queue only while its flow holds less than its
// share (half of QueueBytes, at least minFlowShare) and the queue less than
// all of it: one download cannot fill the queue, so a page opened meanwhile
// gets its packets in. A packet that does not fit waits for room instead of
// being dropped: TCP sees backpressure, not a silent tail loss.
type pacing struct {
	pacer Pacer
	limit int64
	// urgent is the queue of the packets of flows that had nearly nothing
	// queued (see admit); batches take from it first.
	urgent chan []byte
	// small is the queue of packets up to smallPacket when the carrier takes
	// urgent frames (UrgentSender): a batch of only them leaves at once and
	// ahead of the bulk. nil for a carrier that cannot take urgent frames;
	// small packets then join urgent as before.
	small chan []byte

	mu sync.Mutex
	// queued counts the bytes of packets queued and not yet batched, in
	// all and by flow.
	queued int64
	flows  map[uint64]flowQueued
	// room is closed and replaced whenever done frees queue bytes, waking
	// every Send waiting for room.
	room chan struct{}
}

// minFlowShare is the least of QueueBytes one flow may hold: a TLS flight
// of a few full segments (a few KB with their envelopes) fits in one flow's
// share even on a slow carrier whose whole queue is small.
const minFlowShare = 6 << 10

// flowShare is how much of the queue one flow may hold: half of QueueBytes,
// but at least minFlowShare (and never more than the whole queue).
func (p *pacing) flowShare() int64 {
	share := max(p.limit/2, int64(minFlowShare))
	if share > p.limit {
		return p.limit
	}
	return share
}

// flowQueued is what one flow has queued: bytes in all, and of them in the
// urgent queue.
type flowQueued struct{ bytes, urgent int64 }

// urgentBytes is how much a flow may have in the urgent queue: a keystroke
// over ssh, a chat message, a DNS answer, the first packets of a page. A
// flow that sends more goes behind the bulk; its packets queued urgent leave
// first, so its order holds.
const urgentBytes = 4096

// pace sets the carrier's pacer; call it before the layer starts.
func (p *pacing) pace(pacer Pacer) {
	p.pacer = pacer
	p.limit = int64(pacer.QueueBytes())
	p.flows = make(map[uint64]flowQueued)
	p.room = make(chan struct{})
	p.urgent = make(chan []byte, batchQueueDepth)
	if _, ok := pacer.(UrgentSender); ok {
		p.small = make(chan []byte, batchQueueDepth)
	} else {
		p.small = nil
	}
}

// queueFor returns the queue pkt joins: small packets go to the small queue
// when the carrier takes urgent frames, else to the urgent or ordinary queue.
func (p *pacing) queueFor(pkt []byte, urgent bool, queue chan []byte) chan []byte {
	if p.small != nil && len(pkt) <= smallPacket {
		return p.small
	}
	if urgent {
		return p.urgent
	}
	return queue
}

// admit reports whether pkt may join the queue, and counts it if so; a
// caller that then fails to queue it calls done(pkt). urgent says the packet
// goes into the urgent queue: its flow has no bulk queued and little urgent,
// so it is not the download the bulk queue waits for - an ssh session, a
// chat, a page being opened - and it need not wait behind it.
func (p *pacing) admit(pkt []byte) (ok, urgent bool) {
	if p.pacer == nil {
		return true, false
	}
	urgent, ok, _ = p.tryAdmit(pkt)
	return ok, urgent
}

// tryAdmit checks room under the lock and counts the packet if it fits. A
// packet that does not fit comes back with the room channel to wait on.
func (p *pacing) tryAdmit(pkt []byte) (urgent, ok bool, wait <-chan struct{}) {
	n, flow := int64(len(pkt)), flowOf(pkt)
	p.mu.Lock()
	defer p.mu.Unlock()
	f := p.flows[flow]
	if n > smallPacket {
		// A packet that would make its flow exceed its share, or the queue
		// exceed its limit, waits for room; a packet that is the only one
		// in its flow or in the queue goes even if it is larger than the
		// share itself (waiting would never make it fit).
		if (f.bytes > 0 && f.bytes+n > p.flowShare()) || (p.queued > 0 && p.queued+n > p.limit) {
			return false, false, p.room
		}
	}
	urgent = f.bytes == f.urgent && f.urgent+n <= urgentBytes
	p.queued += n
	f.bytes += n
	if urgent {
		f.urgent += n
	}
	p.flows[flow] = f
	return urgent, true, nil
}

// admitWait is admit for Send: it waits until the paced queue has room
// instead of dropping the packet, and gives up only when stop closes.
func (p *pacing) admitWait(pkt []byte, stop <-chan struct{}) (urgent, ok bool) {
	return p.admitWaitCheck(pkt, stop, nil)
}

// admitWaitCheck is admitWait with an abort condition for a carrier that has
// taken nothing for long enough: a full paced queue on a stuck carrier must
// not hold Send either. abort runs about every 20 ms while waiting.
func (p *pacing) admitWaitCheck(pkt []byte, stop <-chan struct{}, abort func() bool) (urgent, ok bool) {
	if p.pacer == nil {
		return false, true
	}
	var tickC <-chan time.Time
	if abort != nil {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		tickC = tick.C
	}
	for {
		if abort != nil && abort() {
			return false, false
		}
		var wait <-chan struct{}
		urgent, ok, wait = p.tryAdmit(pkt)
		if ok {
			return urgent, true
		}
		select {
		case <-stop:
			return false, false
		case <-wait:
		case <-tickC:
		}
	}
}

// done uncounts packets that left the queue.
func (p *pacing) done(packets ...[]byte) {
	if p.pacer == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, pkt := range packets {
		n, flow := int64(len(pkt)), flowOf(pkt)
		p.queued -= n
		// A flow's urgent packets leave before its bulk ones.
		f := p.flows[flow]
		f.bytes -= n
		f.urgent = max(f.urgent-n, 0)
		if f.bytes <= 0 {
			delete(p.flows, flow)
		} else {
			p.flows[flow] = f
		}
	}
	if p.room != nil {
		close(p.room)
		p.room = make(chan struct{})
	}
}

// queuedBytes is what the queue holds.
func (p *pacing) queuedBytes() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.queued
}

// flowOf keys a queued packet by its IPv4 flow: a Session's data packet
// carries it after the envelope, the classic codec's is the packet itself.
// Control and hello envelopes are flow 0.
func flowOf(pkt []byte) uint64 {
	if len(pkt) >= control.EnvelopeSize && bytes.Equal(pkt[:4], control.Magic[:]) {
		if control.Kind(pkt[4]) != control.KindIPv4 {
			return 0
		}
		pkt = pkt[control.EnvelopeSize:]
	}
	if len(pkt) < 20 || pkt[0]>>4 != 4 {
		return 0
	}
	return flowHashBytes(extractFlowKeyBytes(pkt))
}

// next takes the next packet to batch, a small one first, then an urgent
// one; false means stop.
func (p *pacing) next(queue <-chan []byte, stop <-chan struct{}) ([]byte, bool) {
	pkt, _, ok := p.nextPacket(queue, stop)
	return pkt, ok
}

// nextPacket is next, also saying whether the packet came from the small
// queue: a batch of only such packets does not wait for the carrier.
// A flow's urgent packet and the bulk one queued right after it may
// both be waiting here and come out in either order: rare, and TCP takes a
// packet that overtakes another as no loss.
func (p *pacing) nextPacket(queue <-chan []byte, stop <-chan struct{}) ([]byte, bool, bool) {
	select {
	case pkt := <-p.small:
		return pkt, true, true
	default:
	}
	select {
	case pkt := <-p.urgent:
		return pkt, false, true
	default:
	}
	select {
	case <-stop:
		return nil, false, false
	case pkt := <-p.small:
		return pkt, true, true
	case pkt := <-p.urgent:
		return pkt, false, true
	case pkt := <-queue:
		return pkt, false, true
	}
}

// takeSmall removes a waiting small packet, if any.
func (p *pacing) takeSmall() ([]byte, bool) {
	if p.small == nil {
		return nil, false
	}
	select {
	case pkt := <-p.small:
		return pkt, true
	default:
		return nil, false
	}
}

// smallBatch starts a batch with first and adds the small packets already
// waiting, without pulling from the bulk queues: every packet is at most
// smallPacket. maxBytes covers the batch header and record lengths.
func (p *pacing) smallBatch(first []byte, maxBytes, maxCount int) [][]byte {
	batch := [][]byte{first}
	size := 2 + len(first)
	for p.small != nil && len(batch) < maxCount && size+2+smallPacket <= maxBytes {
		select {
		case pkt := <-p.small:
			batch = append(batch, pkt)
			size += 2 + len(pkt)
		default:
			return batch
		}
	}
	return batch
}

// waitReady blocks until the carrier can take a frame; ok is false once stop
// closes. A small packet waiting in the small queue is returned instead
// (small != nil): it does not wait for the carrier and goes ahead of the
// bulk. A carrier that reports readiness keeps looking at the small queue
// while it is busy; another is waited on with Pacer.WaitSend.
func (p *pacing) waitReady(stop <-chan struct{}) (small []byte, ok bool) {
	if pkt, got := p.takeSmall(); got {
		return pkt, true
	}
	if p.pacer == nil {
		return nil, true
	}
	if rp, ready := p.pacer.(readyPacer); ready && p.small != nil {
		for {
			if rp.Ready() {
				if pkt, got := p.takeSmall(); got {
					return pkt, true
				}
				return nil, true
			}
			timer := time.NewTimer(10 * time.Millisecond)
			select {
			case <-stop:
				timer.Stop()
				return nil, false
			case <-timer.C:
			}
			if pkt, got := p.takeSmall(); got {
				return pkt, true
			}
		}
	}
	if !p.pacer.WaitSend(stop) {
		return nil, false
	}
	if pkt, got := p.takeSmall(); got {
		return pkt, true
	}
	return nil, true
}

// wait blocks until the carrier can send; false means stop.
func (p *pacing) wait(stop <-chan struct{}) bool {
	return p.pacer == nil || p.pacer.WaitSend(stop)
}

// pacerOf returns raw as a Pacer, or nil when it does not limit its rate.
func pacerOf(raw Transport) Pacer {
	if p, ok := raw.(Pacer); ok {
		return p
	}
	return nil
}
