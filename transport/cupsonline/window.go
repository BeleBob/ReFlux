package cupsonline

import (
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// cupsInflightTime is how long of its own rate a cups node declares as in
// flight for the tunnel's TCP (transport.WindowHinter). The tunnel's round
// trip is far more than the relay's 0.5 s: a send waits for its turn on the
// budget and the ack for its turn on the far end's, 1.4-2.2 s in all.
// Measured on the node in upstream (09.12.2026) at a budget near 7 KB/s
// through an exit for a client on another network: with the usual buffers of
// a fast path the tunnel kept hundreds of KB in flight, seconds of queue in
// front of the rooms, and every frame CoDel cut out of it was a hole in the
// TCP stream.
const cupsInflightTime = 4500 * time.Millisecond

// InflightBytes implements transport.WindowHinter: what the rooms can have in
// flight, the address's message budget a second times the payload one call
// carries, over cupsInflightTime. With the usual buffers of a fast path the
// tunnel's TCP fills the queue in front of the rooms far faster than the
// server's call budget drains it, and what stands too long is dropped: each
// dropped frame is a hole in the TCP stream. With a window of the carrier's
// own rate the queue lasts a round trip or two instead.
func (t *CupsonlineTransport) InflightBytes() int {
	rate := t.config.MsgRate
	if rate <= 0 {
		return 0 // no budget: unrestricted, as in tests
	}
	perCall := t.config.MaxMessageData
	if perCall <= 0 || perCall > stripeChunkBytes {
		perCall = stripeChunkBytes
	}
	return int(rate * float64(perCall) * cupsInflightTime.Seconds())
}

var _ transport.WindowHinter = (*CupsonlineTransport)(nil)
