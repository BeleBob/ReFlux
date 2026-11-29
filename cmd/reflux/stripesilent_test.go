package main

import (
	"errors"
	"fmt"
	"io"
	"testing"
	"time"
)

// fakeDockerLogs feeds a fixed log to every docker call: doctor reads a
// node's log to see whether its stripe still reports.
func fakeDockerLogs(t *testing.T, body string) {
	t.Helper()
	old := runDocker
	runDocker = func(stdout io.Writer, args ...string) error {
		io.WriteString(stdout, body)
		return nil
	}
	t.Cleanup(func() { runDocker = old })
}

func dockerTime(at time.Time) string { return at.Format(time.RFC3339Nano) }

// A stripe that stopped printing its figures is a dead carrier: both of its
// ends stay "connected" and the client keeps sending into it.
func TestDoctorFlagsAStripeThatStopped(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c := Client{Name: "phone", Transport: "mailru", URL: testURL, Debug: 1,
		Backups: []Doc{{Transport: cupsType, URL: "rooms"}}}
	old := time.Now().Add(-72 * time.Hour)
	fakeDockerLogs(t, fmt.Sprintf("%s 2026/11/26 [STRIPE] per-lane 0: s1/r0 DEAD\n%s 2026/11/26 [STRIPE] farWatches=0\n",
		dockerTime(old), dockerTime(old.Add(5*time.Second))))
	d := &doctor{}
	d.cupsStripe(s, c, 3*24*time.Hour)
	if len(d.findings) != 1 || d.findings[0].Key != "stripe:phone" || d.findings[0].Level != levelFail {
		t.Fatalf("findings %+v, want one FAIL stripe:phone", d.findings)
	}
}

// Figures that keep coming are the healthy case, and a node that logs only
// its status lines (debug 0) is not judged by figures it never prints.
func TestDoctorAcceptsAStripeThatReports(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c := Client{Name: "phone", Transport: "mailru", URL: testURL, Debug: 1,
		Backups: []Doc{{Transport: cupsType, URL: "rooms"}}}
	fakeDockerLogs(t, fmt.Sprintf("%s 2026/11/29 [STRIPE] farWatches=0 lanes up=4/4\n", dockerTime(time.Now().Add(-3*time.Second))))
	d := &doctor{}
	d.cupsStripe(s, c, time.Hour)
	if len(d.findings) != 0 {
		t.Fatalf("findings %+v, want none", d.findings)
	}

	quiet := c
	quiet.Debug = 0
	fakeDockerLogs(t, "[TUNNEL] nothing about stripes\n")
	d = &doctor{}
	d.cupsStripe(s, quiet, time.Hour)
	if len(d.findings) != 0 {
		t.Fatalf("findings %+v, a node without debug figures has none to miss", d.findings)
	}
}

// A node that has just started is not called dead before its first figures.
func TestDoctorWaitsForAFreshNode(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c := Client{Name: "phone", Transport: "mailru", URL: testURL, Debug: 1,
		Backups: []Doc{{Transport: cupsType, URL: "rooms"}}}
	fakeDockerLogs(t, "[TUNNEL] starting\n")
	d := &doctor{}
	d.cupsStripe(s, c, 10*time.Second)
	if len(d.findings) != 0 {
		t.Fatalf("findings %+v, want none for a node 10 s old", d.findings)
	}
}

// The newest figure wins, whatever order the lines come in; a client
// without rooms is not checked at all.
func TestStripeReportedAt(t *testing.T) {
	s := Store{Root: t.TempDir()}
	newest := time.Now().Add(-5 * time.Second).Truncate(time.Millisecond)
	body := fmt.Sprintf("%s 2026/11/29 [STRIPE] per-lane 0: s1/r1\n%s 2026/11/29 [STRIPE] farWatches=1\n%s 2026/11/29 [TUNNEL] packet\n",
		dockerTime(newest.Add(-time.Minute)), dockerTime(newest), dockerTime(newest))
	fakeDockerLogs(t, body)
	at, ok, err := stripeReportedAt(s, "phone", 3*time.Minute)
	if err != nil || !ok || !at.Equal(newest) {
		t.Fatalf("newest %v (%v), want %v", at, ok, newest)
	}
	c := Client{Name: "phone", Transport: "mailru", URL: testURL, Debug: 1}
	d := &doctor{}
	d.cupsStripe(s, c, time.Hour)
	if len(d.findings) != 0 {
		t.Fatalf("findings %+v, a client without rooms has no stripe", d.findings)
	}
}

// A log that cannot be read (docker hiccup, no container) must not turn
// into "the stripe is dead": the finding says to restart the node.
func TestDoctorIgnoresAnUnreadableLog(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c := Client{Name: "phone", Transport: "mailru", URL: testURL, Debug: 1,
		Backups: []Doc{{Transport: cupsType, URL: "rooms"}}}
	old := runDocker
	runDocker = func(io.Writer, ...string) error { return errDockerGone }
	t.Cleanup(func() { runDocker = old })
	d := &doctor{}
	d.cupsStripe(s, c, time.Hour)
	if len(d.findings) != 0 {
		t.Fatalf("findings %+v, want none when the log cannot be read", d.findings)
	}
}

var errDockerGone = errors.New("no such container")
