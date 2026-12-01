package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/cmd/reflux/internal/telegram"
)

// The bot's side of the document checks (doccheck.go): the automatic check
// in its minute loop, the owner's news about it, the client's new link, and
// the documents screen with the dead list and its "check again" buttons.

// docsTick runs the automatic document check when it is due, and checks
// at once the documents their nodes have lost (docwatch.go). It takes the
// store lock (skipping a busy minute) and b.mu only to tell the news.
func (b *bot) docsTick(now time.Time) {
	st, err := b.s.loadDocsState()
	if err != nil {
		return
	}
	round := now.Sub(st.Checked) >= docCheckEvery
	off := docsOff(now)
	if !round && len(off) == 0 {
		return
	}
	unlock, err := b.s.Lock(0)
	if err != nil {
		return
	}
	var changes []docChange
	var changed bool
	if round {
		// The nodes' mail.ru login first: the doctor tells the owner when
		// mail.ru no longer takes it.
		if _, lerr := b.s.CheckMailruLogin(now); lerr != nil {
			log.Printf("bot: mail.ru login: %v", lerr)
		}
		changes, changed, err = b.s.checkDocs(now) // the lost ones too
	} else {
		changes, changed, err = b.s.checkClientDocs(now, off)
	}
	if changed {
		if err := apply(b.s, io.Discard); err != nil {
			log.Printf("bot: documents: apply: %v", err)
		}
	}
	if err != nil {
		log.Printf("bot: documents: %v", err)
		// Not every minute: the next try waits its turn too.
		if st, e := b.s.loadDocsState(); e == nil && round {
			st.Checked = now
			b.s.saveDocsState(st)
		}
	}
	back, _, rerr := b.s.recheckDue(now)
	if rerr != nil {
		log.Printf("bot: dead documents: %v", rerr)
	}
	unlock()
	type note struct {
		id   string
		args []any
	}
	var notes []note
	for _, ch := range changes {
		id, args := docChangeMessage(ch)
		notes = append(notes, note{id, args})
	}
	if back > 0 {
		notes = append(notes, note{"docs.revived", []any{back, int(docQuarantine.Hours())}})
	}
	if len(notes) == 0 {
		return
	}
	b.mu.Lock()
	var news []string
	var evs []event
	for _, n := range notes {
		evs = append(evs, event{At: now, Level: "warn", RU: tr(langRU, n.id, n.args...), EN: tr(langEN, n.id, n.args...)})
		if !b.mute["nodes"] {
			news = append(news, tr(b.lang, n.id, n.args...))
		}
	}
	if err := b.s.logEvents(evs); err != nil {
		log.Printf("bot: event log: %v", err)
	}
	cb := b.clientBot
	b.mu.Unlock()
	b.deliver(news)
	if cb == nil {
		return
	}
	for _, ch := range changes {
		if ch.New == nil || ch.Err != nil {
			continue
		}
		msg := "cb.doc.replaced"
		switch {
		case ch.Cups && ch.Doc.URL != "":
			// New rooms reach the app over mail.ru (the ConfigOffer), and
			// the old link still works there.
			continue
		case ch.Cups:
			msg = "cb.doc.cups"
		case ch.Backup:
			msg = "cb.doc.backup"
		}
		if c, err := b.s.Get(ch.Client); err == nil {
			cb.docReplaced(c, msg)
		}
	}
}

// docChangeMessage tells the owner what happened to one dead document.
func docChangeMessage(ch docChange) (string, []any) {
	e := html.EscapeString
	if ch.Cups {
		return cupsChangeMessage(ch)
	}
	if ch.Telemost {
		return telemostChangeMessage(ch)
	}
	if ch.Backup {
		if ch.Err != nil {
			return "docs.backup.failed", []any{e(ch.Client), e(ch.Err.Error())}
		}
		return "docs.backup.added", []any{e(ch.Client)}
	}
	reason := e(ch.Reason)
	switch {
	case ch.Client == "":
		return "docs.dead.pool", []any{e(ch.Doc.Transport), reason}
	case ch.Err != nil && ch.New == nil:
		return "docs.dead.nofree", []any{e(ch.Client), reason, e(ch.Err.Error())}
	case ch.Err != nil:
		return "docs.dead.failed", []any{e(ch.Client), reason, e(ch.Err.Error())}
	case ch.New == nil:
		return "docs.dead.dropped", []any{e(ch.Client), reason}
	}
	return "docs.dead.replaced", []any{e(ch.Client), reason}
}

// docKey names a document in a button without its link.
func docKey(url string) string {
	h := sha256.Sum256([]byte(url))
	return hex.EncodeToString(h[:6])
}

// poolScreen is the documents screen: the pool's counts, the last check
// and the dead documents with their buttons.
func (b *bot) poolScreen() screen {
	pool, err := b.s.poolStatus()
	if err != nil {
		return b.failed(err, b.btn("b.back", "home"))
	}
	st, err := b.s.loadDocsState()
	if err != nil {
		return b.failed(err, b.btn("b.back", "home"))
	}
	free, used, quarantined := 0, 0, 0
	for _, p := range pool {
		switch {
		case p.free():
			free++
		case p.State != nil && p.State.State == stateQuarantine:
			quarantined++
		case p.User != "":
			used++
		}
	}
	dead := st.deadDocs()
	var t strings.Builder
	t.WriteString(b.tr("ui.pool.title") + "\n")
	t.WriteString(b.tr("ui.pool.counts", free, used, quarantined, len(dead)) + "\n")
	if st.Checked.IsZero() {
		t.WriteString(b.tr("ui.pool.never", int(docCheckEvery.Minutes())) + "\n")
	} else {
		t.WriteString(b.tr("ui.pool.checked", st.Checked.Local().Format("02.01 15:04"), int(docCheckEvery.Minutes())) + "\n")
	}
	var kb keyboard
	if len(dead) > 0 {
		t.WriteString("\n" + b.tr("ui.pool.dead") + "\n")
		var row []telegram.Button
		for i, d := range dead {
			whose := b.tr("ui.pool.frompool")
			if d.Client != "" {
				whose = b.tr("ui.pool.from", html.EscapeString(d.Client))
			}
			fmt.Fprintf(&t, "%d. %s · %s · %s\n<code>%s</code>\n", i+1, html.EscapeString(d.Transport), whose,
				d.Since.Local().Format("02.01 15:04"), html.EscapeString(d.URL))
			if d.Reason != "" {
				t.WriteString("   " + html.EscapeString(d.Reason) + "\n")
			}
			if len(row) == 5 {
				kb = append(kb, row)
				row = nil
			}
			row = append(row, b.btn("b.pool.recheck", "pk:"+docKey(d.URL), i+1))
		}
		kb = append(kb, row)
		if len(dead) > 1 {
			kb = append(kb, []telegram.Button{b.btn("b.pool.recheckall", "pk:*")})
		}
	} else {
		t.WriteString("\n" + b.tr("ui.pool.nodead") + "\n")
	}
	kb = append(kb, []telegram.Button{b.btn("b.pool.checknow", "pchk")}, []telegram.Button{b.btn("b.refresh", "pl"), b.btn("b.back", "home")})
	return screen{t.String(), kb}
}

// poolPress runs the documents screen's checks, which take a few seconds:
// the caller answers the press first and holds neither b.mu nor the store
// lock.
func (b *bot) poolPress(action, arg string) screen {
	now := time.Now()
	unlock, err := b.s.Lock(lockWait)
	if err != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.failed(err, b.btn("b.back", "pl"))
	}
	var note string
	switch action {
	case "pk":
		var urls []string
		if arg != "*" {
			st, _ := b.s.loadDocsState()
			for _, d := range st.deadDocs() {
				if docKey(d.URL) == arg {
					urls = append(urls, d.URL)
				}
			}
			if len(urls) == 0 {
				unlock()
				b.mu.Lock()
				defer b.mu.Unlock()
				sc := b.poolScreen()
				sc.text = b.tr("ui.expired.button") + "\n\n" + sc.text
				return sc
			}
		}
		back, still, err := b.s.recheckDead(urls, now)
		if err != nil {
			note = b.tr("ui.pool.checkfail", html.EscapeString(err.Error()))
		} else {
			note = b.tr("ui.pool.rechecked", back, int(docQuarantine.Hours()), still)
		}
	case "pchk":
		changes, changed, err := b.s.checkDocs(now)
		if changed {
			if err := apply(b.s, io.Discard); err != nil {
				log.Printf("bot: documents: apply: %v", err)
			}
		}
		if err != nil {
			note = b.tr("ui.pool.checkfail", html.EscapeString(err.Error()))
		} else {
			note = b.tr("ui.pool.checkdone", len(changes))
		}
	}
	unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	sc := b.poolScreen()
	sc.text = note + "\n\n" + sc.text
	return sc
}

// docReplaced tells a client its document was replaced and sends the new
// link. Like broadcast, it does not take cb.mu (the owner bot calls it).
func (cb *clientBot) docReplaced(c Client, msg string) {
	if c.Telegram == nil || !c.Active(time.Now()) {
		return
	}
	var st clientBotState
	if b, err := os.ReadFile(cb.s.clientBotStatePath()); err == nil {
		json.Unmarshal(b, &st)
	}
	l := langOf(st.Lang[c.Telegram.ID])
	if _, err := cb.t.Send(c.Telegram.ID, tr(l, msg, html.EscapeString(c.Name))); err != nil {
		log.Printf("client bot: new document for %s: %v", c.Name, err)
		return
	}
	if err := cb.sendAccess(c.Telegram.ID, c, l); err != nil {
		log.Printf("client bot: new link for %s: %v", c.Name, err)
	}
}
