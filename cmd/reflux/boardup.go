package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html"
	"log"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
)

// The up board is the app's way to the server when the tunnel will not come
// up: `mobile.SendBoardReport` leaves one encrypted record of kind
// KindClientReport there (the app's "send logs" while disconnected), and
// `reflux board report` reads it back (board.go). The bot reads it too, so the
// owner learns that a device is in trouble without asking for a log over a
// Session that is not coming up.

const (
	// boardReportEvery is how often a channel's up board is looked at. The app
	// writes only when a person asks it to, so this is only about how soon the
	// owner hears of it.
	boardReportEvery = 5 * time.Minute
	// boardReportShown bounds the text put into one Telegram message: 4096
	// characters after escaping, and escaping can double what it holds.
	boardReportShown = 3000
)

// boardReport is one report the owner has not seen yet.
type boardReport struct {
	Name string
	At   time.Time
	Text string
}

// newestBoardReport is the newest record a device left on the channel's up
// board, or nil when it left none.
func newestBoardReport(s Store, c Client, now time.Time) (*bulletin.Record, error) {
	if c.BoardUp == "" {
		return nil, nil
	}
	secret, err := s.Key(c.Name)
	if err != nil {
		return nil, err
	}
	var id [16]byte
	rawID, err := hex.DecodeString(c.ChannelID)
	if err != nil || len(rawID) != 16 {
		return nil, fmt.Errorf("%s: no channel id", c.Name)
	}
	copy(id[:], rawID)
	objects, err := bulletin.Whiteboard{Hash: c.BoardUp, Timeout: 30 * time.Second}.ReadObjects()
	if err != nil {
		return nil, err
	}
	var newest *bulletin.Record
	for _, object := range objects {
		rec, err := bulletin.Open(object, bulletin.Keys{ChannelID: id, Secrets: []string{secret}}, 0, 0, now)
		if err != nil || rec.Kind != bulletin.KindClientReport {
			continue
		}
		if newest == nil || rec.IssuedAt > newest.IssuedAt ||
			(rec.IssuedAt == newest.IssuedAt && rec.Seq > newest.Seq) {
			r := rec
			newest = &r
		}
	}
	return newest, nil
}

// reportHash identifies a report's content, so the same one is not told twice
// even when the device's clock is off.
func reportHash(rec *bulletin.Record) string {
	sum := sha256.Sum256(append([]byte{byte(rec.Kind)}, rec.Payload...))
	return hex.EncodeToString(sum[:])
}

// collectBoardReports reads the up boards that are due and returns the
// reports the owner has not seen, marking them seen in the store. read is the
// network, and replaceable in tests.
func collectBoardReports(s Store, now time.Time, read func(c Client) (*bulletin.Record, error)) ([]boardReport, error) {
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	var out []boardReport
	var firstErr error
	for _, c := range clients {
		if c.BoardUp == "" || c.ChannelID == "" {
			continue
		}
		if now.Sub(c.ReportChecked) < boardReportEvery {
			continue
		}
		rec, err := read(c)
		c.ReportChecked = now
		if serr := s.Save(c); serr != nil {
			log.Printf("reports: %s: %v", c.Name, serr)
		}
		if err != nil {
			log.Printf("reports: %s: %v", c.Name, err)
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", c.Name, err)
			}
			continue
		}
		if rec == nil {
			continue
		}
		hash := reportHash(rec)
		// A report the owner has read is marked by what it says, so a device
		// whose clock runs behind still does not ask twice.
		if hash == c.ReportHash {
			continue
		}
		c.ReportHash, c.ReportAt = hash, time.Unix(rec.IssuedAt, 0)
		if err := s.Save(c); err != nil {
			log.Printf("reports: %s: %v", c.Name, err)
			continue
		}
		out = append(out, boardReport{Name: c.Name, At: c.ReportAt, Text: string(rec.Payload)})
	}
	return out, firstErr
}

// reportsTick is the bot's side of the up boards: it takes the store lock
// (skipping a busy minute) and tells the owner about new reports.
func (b *bot) reportsTick(now time.Time) {
	unlock, err := b.s.Lock(0)
	if err != nil {
		return
	}
	reports, err := collectBoardReports(b.s, now, func(c Client) (*bulletin.Record, error) {
		return newestBoardReport(b.s, c, now)
	})
	unlock()
	if err != nil && len(reports) == 0 {
		log.Printf("bot: reports: %v", err)
	}
	if len(reports) == 0 {
		return
	}
	var news []string
	for _, r := range reports {
		log.Printf("bot: reports: %s left a report", r.Name)
		news = append(news, b.tr("ui.report.board", html.EscapeString(r.Name),
			r.At.Local().Format("02.01 15:04"), reportText(b.lang, r)))
	}
	b.deliver(news)
}

// reportText is the report as it goes into a message: escaped, cut to what one
// Telegram message holds, with a pointer to the whole one.
func reportText(l lang, r boardReport) string {
	text := r.Text
	cut := false
	if len(text) > boardReportShown {
		text, cut = text[:boardReportShown], true
	}
	out := "<pre>" + html.EscapeString(text) + "</pre>"
	if cut {
		out += "\n<i>" + tr(l, "ui.report.board.more", html.EscapeString(r.Name)) + "</i>"
	}
	return out
}
