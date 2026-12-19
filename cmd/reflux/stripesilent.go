package main

import (
	"strconv"
	"strings"
	"time"
)

// A node's striped carrier (the cups.online rooms) prints its per-lane
// figures at debug level 1 and up: every 5 seconds while they change, and
// the summary alone as a heartbeat once a minute when they do not. That is
// the only sign that the rooms still carry anything: their WebSockets stay
// open when the stripe's own loops stop, IsConnected stays true on both
// ends, and a client keeps sending into it while nothing answers.
//
// On 2026-11-26 an exit's cups stripe printed its last figures and never
// printed another one; the phone spent hours sending into it, the app called
// that connected, and nothing said a word until the owner sent a log two
// days later. The absence of even the heartbeat is the check.

// stripeQuiet is how long a striped carrier may stay out of the log before
// the doctor calls it broken. The heartbeat comes every minute.
const stripeQuiet = 2 * time.Minute

// hasCups reports whether c has cups.online rooms among its documents.
func hasCups(c Client) bool {
	for _, d := range c.Docs() {
		if isCups(d) {
			return true
		}
	}
	return false
}

// stripeReportedAt returns the newest timestamp of a stripe figure in the
// node's log within the window: the docker timestamp of the `docker logs -t`
// line that carries it. An error means the log could not be read at all, and
// then a missing figure says nothing about the stripe.
func stripeReportedAt(s Store, name string, window time.Duration) (time.Time, bool, error) {
	mins := int(window.Round(time.Minute) / time.Minute)
	if mins < 1 {
		mins = 1
	}
	var b strings.Builder
	old := dockerStderr
	dockerStderr = &b // the core and the egress log to stderr
	err := runDocker(&b, "logs", "--since", strconv.Itoa(mins)+"m", "-t", "reflux-node-"+name)
	dockerStderr = old
	if err != nil {
		return time.Time{}, false, err
	}
	var newest time.Time
	for _, line := range strings.Split(b.String(), "\n") {
		if !strings.Contains(line, "[STRIPE] ") {
			continue
		}
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		at, err := time.Parse(time.RFC3339Nano, f[0])
		if err != nil {
			continue
		}
		if at.After(newest) {
			newest = at
		}
	}
	return newest, !newest.IsZero(), nil
}

// cupsStripe checks that a running node whose client has rooms still prints
// the rooms' figures. A node that logs only its status lines (debug 0) says
// nothing about them and is left alone.
func (d *doctor) cupsStripe(s Store, c Client, up time.Duration) {
	if c.Debug < 1 || !hasCups(c) {
		return
	}
	if up < stripeQuiet+time.Minute {
		return // it has just started; its first figures are on the way
	}
	at, ok, err := stripeReportedAt(s, c.Name, stripeQuiet+time.Minute)
	if err != nil {
		return // the log says nothing: not a verdict on the stripe
	}
	if !ok || time.Since(at) > stripeQuiet {
		d.fail("stripe:"+c.Name, "node.stripe.stopped", c.Name, c.Name)
	}
}
