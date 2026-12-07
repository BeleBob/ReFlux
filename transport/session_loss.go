package transport

import (
	"time"

	"github.com/p1neappleXpress/OpenFlux/utils"
)

// A carrier that carries little of what is sent on it. Some carriers stay
// reachable and answer keepalives while the far side takes only part of the
// data: on 2026-12-07 the Yandex Telemost lanes of a phone lost 40-85% of
// the pieces on every lane, while its cups.online rooms and both mail.ru
// documents were connected and carried nothing. The one-way rules in
// session_answer.go do not cover that: the carrier answers, just badly.
//
// This rule leaves such a carrier out of what data is sent on while another
// one is live, and takes it back by itself once the loss drops. What a
// carrier loses comes from it (DeliveryReporter): the stripe counts the
// pieces that had to be sent again. The loss has to stay above lossyAbove
// for lossyFor first, so a burst on a mobile uplink does not move the whole
// tunnel for one round trip.

const (
	lossyAbove = 0.30             // share of the sends that had to be repeated
	lossyFor   = 20 * time.Second // ... kept up this long before the carrier is left
)

// DeliveryReporter is implemented by a carrier that knows how much of what
// is put on it has to be sent again (0..1; 0.5 is two sends per piece). ok
// is false before the carrier has carried anything.
type DeliveryReporter interface {
	DeliveryLoss() (loss float64, ok bool)
}

// lossyLocked: the carrier carries too little of what is sent on it, and has
// for long enough to act on. Caller holds s.mu.
func (s *Session) lossyLocked(l *transportLink, now time.Time) bool {
	if s.lossyAbove <= 0 {
		return false
	}
	r, ok := l.raw.(DeliveryReporter)
	if !ok {
		return false
	}
	loss, ok := r.DeliveryLoss()
	if !ok || loss < s.lossyAbove {
		l.lossySince = time.Time{}
		return false
	}
	if l.lossySince.IsZero() {
		l.lossySince = now
	}
	return now.Sub(l.lossySince) >= s.lossyFor
}

// dropLossyLocked takes the lossy carriers out of the ones data is sent on:
// a tunnel on a carrier that loses most of the pieces is worse than a slower
// one that loses none, and a carrier that carries nothing at all is already
// out through the one-way rules.
//
// heard is every carrier the peer was heard on, out the ones the other rules
// left. When nothing that carried data is worth answering into, the exit
// answers on the carriers it hears the peer on that are not lossy: the
// client sends where it hears the exit, so answering on one of those moves
// the pair out of a direction that carries nothing. This is how the exit got
// stuck on 07.12: the client's data came in on Telemost, the exit answered
// only there, and Telemost's other direction carried neither data nor
// answers - the client re-handshook every 30 s and the tunnel never worked.
// Caller holds s.mu.
func (s *Session) dropLossyLocked(heard, out []*transportLink, now time.Time) []*transportLink {
	clean := func(links []*transportLink) []*transportLink {
		return keepLinks(links, func(l *transportLink) bool { return !s.lossyLocked(l, now) })
	}
	switch kept := clean(out); {
	case len(kept) == len(out):
		return out // nothing lost most of what was sent on it
	case len(kept) > 0:
		s.logLossy(out, kept)
		return kept
	}
	if alt := clean(heard); len(alt) > 0 {
		s.logLossy(heard, alt)
		return alt
	}
	return heard
}

// logLossy says once a minute which carriers were left and why.
func (s *Session) logLossy(all, kept []*transportLink) {
	// Per session: an app with several exits running has one Session each.
	if utils.Throttled("session.lossy."+shortID(s.local), time.Minute) {
		utils.Infof("[SESSION] %v lose most of what is sent on them: sending on %v",
			linkNames(leftOut(all, kept)), linkNames(kept))
	}
}
