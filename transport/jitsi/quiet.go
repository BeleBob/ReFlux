package jitsi

import (
	"bytes"
	"io"
	"log"
	"strings"
	"sync"
)

// The j library logs its room name with the standard logger when a session
// leaves or rejoins ("j: rejoin joining room <name> ..." and friends). A
// room URL is the channel's encryption context (transport.KDFContexts), so
// those lines must not reach the node's or client's logs. quietJ wraps the
// standard logger's current writer with a filter that drops the library's
// lines and passes every other line through unchanged.
//
// ReFlux's own log routing (utils.SetOutput, the mobile bridges' SetOutput)
// may replace the standard writer at any time, so the carrier and the probe
// call quietJ again before a session starts; it is idempotent and only
// rewraps a writer that is not the filter yet.

var quietMu sync.Mutex

type jFilter struct{ next io.Writer }

func (f *jFilter) Write(p []byte) (int, error) {
	lines := bytes.SplitAfter(p, []byte("\n"))
	for _, line := range lines {
		if len(line) == 0 || isJLogLine(string(line)) {
			continue
		}
		if _, err := f.next.Write(line); err != nil {
			return len(p), nil
		}
	}
	return len(p), nil
}

// isJLogLine matches the five messages internal of the j library writes
// through the standard logger, with or without the logger's timestamp and
// file prefix.
func isJLogLine(line string) bool {
	return strings.Contains(line, "j: rejoin ") || strings.Contains(line, "j: leave-muc ")
}

// quietJ installs the filter on the standard logger's current writer.
func quietJ() {
	quietMu.Lock()
	defer quietMu.Unlock()
	w := log.Writer()
	if _, ok := w.(*jFilter); ok {
		return
	}
	if w == nil {
		w = io.Discard
	}
	log.SetOutput(&jFilter{next: w})
}
