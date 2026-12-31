package cupsonline

import (
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// A striped cups transport runs a transport.StripedTransport over its rooms,
// one lane per room: every room is a WebSocket of its own with its own send
// clock (RPCInterval), so N rooms carry N times what one does. The stripe
// numbers the pieces, restores their order on the far side and resends what
// a dropped socket lost, so the tunnel sees one ordered link instead of
// frames that overtake each other between rooms.

// A piece is what one change_cursors call carries alone, next to the
// stripe's ack: a call's payload is at most stripeMessageBytes (128 cursors
// of two exact bytes a coordinate), and of those the call length takes two,
// the sender tag four, the piece's length two, the stripe header and flag
// ten, the ack's length two and an empty ack ten more:
// 2+4+2+10+piece+2+10 <= 512, and the piece fits with the ack in one call.
const stripePieceBytes = stripeMessageBytes - 2 - senderTagLen - 2 - 10 - 2 - stripeAckBytes

// stripeAckBytes is the size of an ack frame that lists no holes.
const stripeAckBytes = 10

// cupsAckMaxRuns is the most missing runs an ack may list: a frame is ackHeader
// (10) bytes plus six a run, so 10+6*80 = 490 bytes; with the call's length,
// the tag, the ack's length and the stripe header it takes 508 of the 512
// bytes one call carries (127 cursors).
const cupsAckMaxRuns = 80

// stripeOptions: a cups room loses nothing while its socket is up, so no
// spare-room copies; it answers a busy message in up to a second or so, so a
// lane counts as dead only after seconds of silence.
var stripeOptions = transport.StripeOptions{
	PieceBytes: stripePieceBytes,
	// The largest ack stays within one change_cursors call.
	AckMaxRuns: cupsAckMaxRuns,
	DeadAfter:  3 * time.Second,
	NoDups:     true,
	InitRTO:    2 * time.Second,
	MinRTO:     1500 * time.Millisecond,
	MaxRTO:     8 * time.Second,
	NoPacing:   true,
	// The paced queue above the stripe is kept short (cupsQueueBytes), so
	// CoDel can shed what stands past half a second: pieces the relay is
	// still delivering wait less than that; a bulk frame that stands
	// longer is the backlog the pacing should signal to TCP.
	CodelTarget:   500 * time.Millisecond,
	CodelInterval: 2 * time.Second,
	// The paced layer waits for the stripe's queue to drain below this and
	// keeps only cupsQueueBytes above it: about three seconds of cup's ~5 KB/s.
	PaceBytes:    cupsPaceBytes,
	QueueBytes:   cupsQueueBytes,
	HoleDeadline: 10 * time.Second,
	LaneWindow:   true,
}

// startStripe makes every room a lane and starts the stripe. The rooms' own
// goroutines are started by Start right after, already pulling.
func (t *CupsonlineTransport) startStripe() error {
	lanes := make([]transport.Transport, len(t.wss))
	for i, ws := range t.wss {
		l := &cupsLane{ws: ws}
		ws.onData = l.deliver
		lanes[i] = l
	}
	st := transport.NewStripedTransport(lanes)
	opts := stripeOptions
	opts.AckInterval = ackInterval
	if t.config.AckInterval > 0 {
		opts.AckInterval = t.config.AckInterval
	}
	st.SetOptions(opts)
	st.Receive(t.CallReceive)
	if err := st.Start(); err != nil {
		return err
	}
	t.stripe.Store(st)
	return nil
}

// cupsLane is one room as a stripe lane. The room's connection is run by the
// transport; the lane only hands the stripe its traffic and its clock.
type cupsLane struct {
	ws *cupsWS
	cb func([]byte) // set by the stripe before the room starts
}

func (l *cupsLane) Start() error { return nil }
func (l *cupsLane) Stop() error  { return nil }

// Send carries the stripe's out-of-band frames; its data comes by pull.
func (l *cupsLane) Send(b []byte) error { return l.ws.Send(b) }

func (l *cupsLane) Receive(cb func([]byte)) { l.cb = cb }

// deliver hands the stripe a copy: the room reuses its receive buffer as soon
// as onData returns, and the stripe keeps pieces until their turn comes.
func (l *cupsLane) deliver(b []byte) {
	if l.cb != nil {
		l.cb(append([]byte(nil), b...))
	}
}

func (l *cupsLane) IsConnected() bool { return l.ws.connected.Load() }

func (l *cupsLane) Stats() transport.TransportStats {
	st := l.ws.stats
	return transport.TransportStats{
		BytesSent:     st.bytesSent.Load(),
		BytesReceived: st.bytesRecv.Load(),
		PacketsSent:   st.packetsSent.Load(),
		PacketsRecv:   st.packetsRecv.Load(),
		Reconnects:    st.reconnects.Load(),
		Connected:     l.ws.connected.Load(),
	}
}

// SetFrameSource implements transport.FramePuller.
func (l *cupsLane) SetFrameSource(src func(max int) [][]byte) { l.ws.pull.Store(&src) }

// ReviveLane implements transport.LaneReviver. A room's subscription can go
// one-way - the socket is up and takes what we publish, and nothing the peer
// publishes there arrives any more - and only this side can tell, by what the
// other rooms bring. Hanging up makes run() reconnect and subscribe again;
// the hard way enters the room first, for fresh tokens.
func (l *cupsLane) ReviveLane(hard bool) {
	if hard {
		l.ws.needRejoin.Store(true)
	}
	if c := l.ws.currentConn(); c != nil {
		_ = c.Close()
	}
}

// Wake implements transport.LaneWaker.
func (l *cupsLane) Wake() {
	select {
	case l.ws.wake <- struct{}{}:
	default:
	}
}
