package transport

import "time"

// A carrier over a stripe may pace the batching layer above it (Pacer): the
// stripe's own send queue is a FIFO of frames that already mix every flow, so
// a download that fills it makes every other flow wait as long - seconds on
// cups.online, whose rooms carry ~70 KB/s. Paced, the batching layer closes a
// batch only once the stripe's queue is nearly empty, and the backlog waits
// above, where it is kept short and ordered by flow (pacing).

// stripePaceBytes is how much the stripe's send queue may hold before the
// layer above waits: a few messages' worth, so the lanes always have data
// for their next message. A slow carrier lowers it with
// StripeOptions.PaceBytes.
const stripePaceBytes = 24 << 10

// stripeQueueBytes is how much bulk may wait above a stripe by default
// (Pacer.QueueBytes): enough for a fast stripe, while a slow carrier sets
// StripeOptions.QueueBytes to a second or two of what it sends.
const stripeQueueBytes = 128 << 10

// paceLimit is how much the stripe's send queue may hold before the layer
// above waits.
func (s *StripedTransport) paceLimit() int {
	if s.paceBytes > 0 {
		return s.paceBytes
	}
	return stripePaceBytes
}

// WaitSend blocks until the stripe is connected and its send queue holds
// less than its pace limit; false once stop is closed or the stripe stops.
func (s *StripedTransport) WaitSend(stop <-chan struct{}) bool {
	for {
		if s.Ready() {
			return true
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-stop:
			timer.Stop()
			return false
		case <-s.done:
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
}

// Ready reports whether the stripe can take a frame now (Pacer). A paced
// layer polls it to let small packets through while a bulk batch waits.
func (s *StripedTransport) Ready() bool {
	return s.IsConnected() && s.snd.queued() < s.paceLimit()
}

// QueueBytes is transport.Pacer: how much bulk may wait above the stripe.
func (s *StripedTransport) QueueBytes() int {
	if s.queueBytes > 0 {
		return s.queueBytes
	}
	return stripeQueueBytes
}

// queued is how many bytes wait in the send queue.
func (q *sender) queued() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.queueBytes
}
