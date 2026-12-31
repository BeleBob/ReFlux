package cupsonline

// The batching layer above a striped cups transport waits for the stripe
// (transport.Pacer), so a download no longer queues seconds of frames in it
// ahead of every other flow; see transport/striped_pace.go.

// cupsQueueBytes is how much bulk may wait above the stripe: 16 KiB is about
// three seconds of what the rooms carry under cups.online's call limits
// (~5 KB/s per address), and one flow's half (8 KiB) takes a TLS flight of a
// few full segments without waiting or dropping a packet.
const cupsQueueBytes = 16 << 10

// cupsPaceBytes is how much the stripe's own send queue may hold before the
// layer above waits: a few pieces per room, so the lanes always have their
// next call to make and a bulk frame does not stand there for seconds.
const cupsPaceBytes = 8 << 10

// WaitSend is transport.Pacer: on the striped wire it waits for the
// stripe's send queue to run nearly empty; the old wire does not wait.
func (t *CupsonlineTransport) WaitSend(stop <-chan struct{}) bool {
	if st := t.stripe.Load(); st != nil {
		return st.WaitSend(stop)
	}
	return true
}

// Ready reports whether the stripe can take a frame now (Pacer).
func (t *CupsonlineTransport) Ready() bool {
	if st := t.stripe.Load(); st != nil {
		return st.Ready()
	}
	return true
}

// QueueBytes is transport.Pacer.
func (t *CupsonlineTransport) QueueBytes() int { return cupsQueueBytes }

// SendUrgent is transport.UrgentSender: on the striped wire the small
// packet's frame goes ahead of the stripe's queue; the old wire sends it
// as usual.
func (t *CupsonlineTransport) SendUrgent(data []byte) error {
	if st := t.stripe.Load(); st != nil && len(data) <= t.config.MaxPayloadBytes {
		return st.SendUrgent(data)
	}
	return t.Send(data)
}
