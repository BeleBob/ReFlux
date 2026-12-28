package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/ipc"
)

// Whether a client really used its cups.online rooms. The node's status
// knows which carrier heard the peer (IPC links, HeardMs on the cupsonline
// carrier); a client connected only through mail.ru or Telemost leaves the
// rooms untouched, and seen.json alone cannot tell the two apart. Last
// heard times are kept in cups-used.json, written at most once a minute by
// a process, so a check after a node or bot restart still knows.

const cupsUsedSaveEvery = time.Minute

var cupsUsedCache = struct {
	sync.Mutex
	m       map[string]time.Time
	savedAt time.Time
}{m: map[string]time.Time{}}

func (s Store) cupsUsedPath() string { return filepath.Join(s.Root, "cups-used.json") }

func (s Store) readCupsUsed() map[string]time.Time {
	m := map[string]time.Time{}
	if b, err := os.ReadFile(s.cupsUsedPath()); err == nil {
		json.Unmarshal(b, &m)
	}
	return m
}

// observeCups notes from a node status that the client was heard in its
// cups.online rooms: the cupsonline carrier's HeardMs is when its peer was
// last heard on it. An older image without per-carrier links only names
// the carriers data goes through.
func (s Store) observeCups(c Client, st ipc.StatusPayload, now time.Time) {
	i := c.cupsIndex()
	if i < 0 {
		return
	}
	name := carrierNames(c.Docs())[i]
	if len(st.Links) > 0 {
		for _, l := range st.Links {
			if l.Name != name {
				continue
			}
			heard := time.Time{}
			switch {
			case l.HeardMs > 0:
				heard = time.UnixMilli(l.HeardMs).UTC()
			case l.Live:
				heard = now.UTC()
			}
			if !heard.IsZero() {
				s.markCupsUsed(c.Name, heard, now)
			}
			return
		}
		return
	}
	if !st.Connected {
		return
	}
	for _, n := range st.ActiveAll {
		if n == name {
			s.markCupsUsed(c.Name, now.UTC(), now)
			return
		}
	}
	if st.Active == name {
		s.markCupsUsed(c.Name, now.UTC(), now)
	}
}

// markCupsUsed remembers when the client was last heard in its rooms, and
// writes the file at most once a minute after merging what other processes
// wrote.
func (s Store) markCupsUsed(name string, heard, now time.Time) {
	if heard.IsZero() {
		return
	}
	c := &cupsUsedCache
	c.Lock()
	defer c.Unlock()
	if !heard.After(c.m[name]) {
		return
	}
	c.m[name] = heard
	if now.Sub(c.savedAt) < cupsUsedSaveEvery {
		return
	}
	m := s.readCupsUsed()
	for n, t := range c.m {
		if t.After(m[n]) {
			m[n] = t
		}
	}
	if err := writeJSON(s.cupsUsedPath(), m); err == nil {
		c.savedAt = now
	}
}

// lastCupsUsed is when each client was last heard in its cups.online rooms,
// as far as this process and the file know.
func (s Store) lastCupsUsed() map[string]time.Time {
	m := s.readCupsUsed()
	c := &cupsUsedCache
	c.Lock()
	defer c.Unlock()
	for n, t := range c.m {
		if t.After(m[n]) {
			m[n] = t
		}
	}
	return m
}

// cupsUsedSince reports whether the client was heard in its cups.online
// rooms at or after t, as cups-used.json (and this process) last recorded it.
func (s Store) cupsUsedSince(name string, t time.Time) bool {
	used := s.lastCupsUsed()[name]
	return !used.IsZero() && !used.Before(t)
}
