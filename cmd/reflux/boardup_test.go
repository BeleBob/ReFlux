package main

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
)

const (
	testChannelID = "0365a330c8bc13a18947c07a59b05682"
	testUpBoard   = "b394daa2f1d45b1a26800651fc3c9453"
)

// reportClient is a channel with an up board and a channel id, as a client
// that took a board invite has.
func reportClient(t *testing.T) (Store, Client) {
	t.Helper()
	s, c := testChannel(t)
	c.ChannelID, c.BoardUp = testChannelID, testUpBoard
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	c, err := s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	return s, c
}

// sealedReport is what the app leaves on the up board.
func sealedReport(t *testing.T, s Store, c Client, text string, at time.Time) *bulletin.Record {
	t.Helper()
	secret, err := s.Key(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	rawID, err := hex.DecodeString(c.ChannelID)
	if err != nil || len(rawID) != 16 {
		t.Fatalf("channel id %q", c.ChannelID)
	}
	var id [16]byte
	copy(id[:], rawID)
	raw, err := bulletin.Seal(bulletin.Header{
		Kind:     bulletin.KindClientReport,
		Epoch:    c.ConfigEpoch,
		Seq:      1,
		IssuedAt: at.Unix(),
		TTL:      7 * 24 * time.Hour,
	}, []byte(text), bulletin.SealKeys{ChannelID: id, Secret: secret})
	if err != nil {
		t.Fatalf("seal the report: %v", err)
	}
	rec, err := bulletin.Open(raw, bulletin.Keys{ChannelID: id, Secrets: []string{secret}}, 0, 0, at)
	if err != nil {
		t.Fatalf("open the report: %v", err)
	}
	return &rec
}

// A report reaches the owner once, and a newer one reaches him again.
func TestBoardReportsReachTheOwnerOnce(t *testing.T) {
	s, c := reportClient(t)
	now := time.Now()
	rec := sealedReport(t, s, c, "help: no room answered", now)
	read := func(Client) (*bulletin.Record, error) { return rec, nil }

	got, err := collectBoardReports(s, now, read)
	if err != nil || len(got) != 1 || got[0].Name != c.Name || got[0].Text != "help: no room answered" {
		t.Fatalf("first read: %+v, %v", got, err)
	}
	if c, err = s.Get(c.Name); err != nil || c.ReportHash == "" || c.ReportAt.IsZero() {
		t.Fatalf("the report was not marked as read: %+v, %v", c.ReportHash, err)
	}
	if !c.ReportAt.Equal(time.Unix(rec.IssuedAt, 0)) {
		t.Fatalf("stored at %v, the record says %v", c.ReportAt, time.Unix(rec.IssuedAt, 0))
	}

	got, err = collectBoardReports(s, now.Add(boardReportEvery), read)
	if err != nil || len(got) != 0 {
		t.Fatalf("the same report came back: %+v, %v", got, err)
	}

	// The device's clock running behind is no reason to tell the owner twice:
	// what identifies a report is its text, not the time it claims.
	rec = sealedReport(t, s, c, "help: no room answered", now.Add(-time.Hour))
	if got, _ = collectBoardReports(s, now.Add(2*boardReportEvery), read); len(got) != 0 {
		t.Fatalf("a report with an older clock came back: %+v", got)
	}

	rec = sealedReport(t, s, c, "help: the exit never answered", now.Add(3*boardReportEvery))
	got, err = collectBoardReports(s, now.Add(3*boardReportEvery), read)
	if err != nil || len(got) != 1 || got[0].Text != "help: the exit never answered" {
		t.Fatalf("the next report: %+v, %v", got, err)
	}
}

// Boards are read when their turn comes, not every minute, and a channel with
// no up board is never read at all.
func TestBoardReportWaitsItsTurn(t *testing.T) {
	s, c := reportClient(t)
	now := time.Now()
	reads := 0
	read := func(Client) (*bulletin.Record, error) { reads++; return nil, nil }

	if _, err := collectBoardReports(s, now, read); err != nil || reads != 1 {
		t.Fatalf("%d read(s), %v", reads, err)
	}
	if _, err := collectBoardReports(s, now.Add(time.Minute), read); err != nil || reads != 1 {
		t.Fatalf("a second read inside the window: %d read(s), %v", reads, err)
	}
	if _, err := collectBoardReports(s, now.Add(boardReportEvery+time.Minute), read); err != nil || reads != 2 {
		t.Fatalf("no read when its turn came: %d read(s), %v", reads, err)
	}

	c, err := s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	c.BoardUp = ""
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	if _, err := collectBoardReports(s, now.Add(3*boardReportEvery), read); err != nil || reads != 2 {
		t.Fatalf("a channel with no up board was read: %d read(s), %v", reads, err)
	}
}
