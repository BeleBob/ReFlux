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
// pieces that had to be sent again. Two clocks decide when it is left: the
// slow one (lossyAbove kept up for lossyFor, so a burst on a mobile uplink
// does not move the whole tunnel for one round trip) and the fast one for a
// carrier that is practically dead (lossyFastAbove or the Telemost SFU's own
// uplink report, kept up for lossyFastFor; on 2026-12-31 a phone lost
// 78-100% on Telemost from the fifth second but the tunnel kept sending
// there for 20-26 s). A carrier taken out stays out for lossyCooldown and
// comes back only after lossyRecoverBelow has held for lossyRecoverFor, so a
// carrier hovering between the two thresholds does not flap.

const (
	lossyAbove        = 0.30             // share of the sends that had to be repeated
	lossyFor          = 20 * time.Second // ... kept up this long before the carrier is left
	lossyFastAbove    = 0.60             // share of sends lost: a dead carrier, not a bad round trip
	lossyUplinkAbove  = 0.50             // uplink loss the SFU reports for a dead carrier
	lossyFastFor      = 4 * time.Second  // ... kept up this long before it is left
	lossyRecoverBelow = 0.10             // hysteresis: come back only near clean
	lossyRecoverFor   = 5 * time.Second  // ... for this long after the cooldown
	lossyCooldown     = 25 * time.Second
)

// DeliveryReporter is implemented by a carrier that knows how much of what
// is put on it has to be sent again (0..1; 0.5 is two sends per piece). ok
// is false before the carrier has carried anything.
type DeliveryReporter interface {
	DeliveryLoss() (loss float64, ok bool)
}

// UplinkLossReporter is implemented by a striped carrier whose lanes know
// what the far end reports lost of the packets published on them (0..1; the
// Telemost SFU's Receiver Reports). ok is false while no lane reports.
type UplinkLossReporter interface {
	UplinkLoss() (loss float64, ok bool)
}

// lossState is what the loss rule remembers about one carrier
// (session_loss.go).
type lossState struct {
	slowSince  time.Time // loss has stayed at or above lossyAbove since
	fastSince  time.Time // ... or at lossyFastAbove / lossyUplinkAbove since
	excluded   bool      // taken out of what data is sent on
	excludedAt time.Time // when it was taken out; see lossyCooldown
	cleanSince time.Time // while excluded: loss has stayed near clean since
	sampledAt  time.Time // last time the reporters were read at this instant
}

// sampleLossLocked feeds the loss clocks of every started carrier, whether
// or not the carrier is currently heard: the fast clock has to start on the
// first severe sample. A carrier that went quiet or lost its lane is not in
// heardLocked and would otherwise begin its lossyFastFor only when it is
// heard again, seconds after the loss began.
//
// Caller holds s.mu.
func (s *Session) sampleLossLocked(now time.Time) {
	for _, name := range s.order {
		if l := s.links[name]; l != nil && l.started && !l.dead {
			s.lossyLocked(l, now)
		}
	}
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
	st := &l.lossy
	if st.sampledAt.Equal(now) {
		return st.excluded // already judged at this instant
	}
	st.sampledAt = now
	loss, lossOK := r.DeliveryLoss()
	uplink, uplinkOK := 0.0, false
	if ur, ok := l.raw.(UplinkLossReporter); ok {
		uplink, uplinkOK = ur.UplinkLoss()
	}
	if st.excluded {
		// Hold the carrier out for the cooldown, then take it back only
		// after the loss has stayed near zero long enough: a clean sample
		// between bursts must not bring it back into a tunnel that would
		// sink into it again.
		if now.Sub(st.excludedAt) < s.lossyCooldown {
			st.cleanSince = time.Time{}
			return true
		}
		if !lossOK || loss > lossyRecoverBelow {
			st.cleanSince = time.Time{}
			return true
		}
		if st.cleanSince.IsZero() {
			st.cleanSince = now
		}
		if now.Sub(st.cleanSince) < s.lossyRecoverFor {
			return true
		}
		st.excluded = false
		st.cleanSince = time.Time{}
		st.slowSince = time.Time{}
		st.fastSince = time.Time{}
		return false
	}
	high := lossOK && loss >= s.lossyAbove
	if high {
		if st.slowSince.IsZero() {
			st.slowSince = now
		}
	} else {
		st.slowSince = time.Time{}
	}
	severe := lossOK && loss >= lossyFastAbove || uplinkOK && uplink >= lossyUplinkAbove
	if severe {
		if st.fastSince.IsZero() {
			st.fastSince = now
		}
	} else {
		st.fastSince = time.Time{}
	}
	slow := high && now.Sub(st.slowSince) >= s.lossyFor
	fast := severe && now.Sub(st.fastSince) >= s.lossyFastFor
	if !slow && !fast {
		return false
	}
	st.excluded = true
	st.excludedAt = now
	st.cleanSince = time.Time{}
	st.slowSince = time.Time{}
	st.fastSince = time.Time{}
	return true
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
