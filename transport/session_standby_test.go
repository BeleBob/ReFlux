package transport

import (
	"testing"
	"time"
)

// A carrier the peer never answers on must not take the session's data
// when the carriers it does answer on fall silent, whatever its priority:
// on 2026-11-27 a phone kept filling the priority-100 cups.online rooms for
// hours while the exit's stripe there had stopped reporting and both
// mail.ru carriers were down or silent. IsConnected stayed true all along,
// because a locally attached carrier is enough for it.
func TestSessionStandbySkipsCarrierThePeerNeverHeard(t *testing.T) {
	client, exit, cw, ew := linkedSessionsWith(t, func(i int) int {
		if i == 0 {
			return 100 // cups: attached here, answered on by nobody
		}
		return 50 // mailru: the carrier that works
	}, "cups", "mailru")
	fastKeepalive(client, exit)
	blackhole(cw["cups"], ew["cups"])
	startPair(t, client, exit)
	eventually(t, "mailru heard", func() bool {
		client.mu.Lock()
		defer client.mu.Unlock()
		l := client.links["mailru"]
		return l != nil && l.started && !l.lastHeard.IsZero()
	})
	// Every carrier goes silent: mailru is still attached on this side,
	// the peer is just not heard on it any more.
	blackhole(cw["mailru"], ew["mailru"])
	time.Sleep(600 * time.Millisecond) // well past linkTimeout of fastKeepalive

	client.mu.Lock()
	links := client.liveLinksLocked()
	top := topLinks(links)
	client.mu.Unlock()
	if len(links) == 0 || links[0].name != "mailru" {
		t.Fatalf("stand-ins %q, want mailru (the carrier the peer answered on) first", linkNameList(links))
	}
	for _, l := range top {
		if l.name == "cups" {
			t.Fatalf("stand-ins %q: the never-heard cups takes the data", linkNameList(links))
		}
	}
}

// Until the peer has been heard on any carrier at all, every connected one
// stands in, still by priority: that is the first packets of a session, and
// refusing to send would only cost a handshake.
func TestSessionStandbyBeforeThePeerIsEverHeard(t *testing.T) {
	client, _, _, _ := linkedSessionsWith(t, func(i int) int {
		if i == 0 {
			return 100
		}
		return 50
	}, "cups", "mailru")
	client.mu.Lock()
	for _, l := range client.links {
		l.started = true
		l.lastHeard = time.Time{}
	}
	links := client.liveLinksLocked()
	client.mu.Unlock()
	if len(links) != 2 || links[0].name != "cups" {
		t.Fatalf("stand-ins %q, want both connected carriers in priority order", linkNameList(links))
	}
}

func linkNameList(links []*transportLink) []string {
	out := make([]string, len(links))
	for i, l := range links {
		out[i] = l.name
	}
	return out
}
