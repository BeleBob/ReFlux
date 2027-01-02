package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/jitsi"
)

// Jitsi rooms (the jitsi carrier). A room is a plain link
// https://<host>/<room>: no account, no API, both ends join the instance as
// guests and the JVB relays the tunnel over the room's data channel. Rooms
// do not expire (the MUC is virtual and a name stays free), so they are not
// rotated; what can go is the instance: a room whose deep probe fails
// jitsiDeadAfter times is replaced with a fresh room on another instance
// from the list.
//
//	reflux/jitsi/state.json       instance probe results and per-client rooms
//	reflux/jitsi/rooms.json       the room pool: rooms made without a client
//	reflux/jitsi/instances.txt    extra instances, tried before the built-in list
//
// The carrier itself lives in transport/jitsi (ported olcRTC jitsi engine,
// NOTICE.md). jitsiCarrierReady is true: `reflux jitsi create`, `renew`,
// `check`, `instances` and `reflux docs <client> add --transport jitsi ...`
// work, the room enters node.conf and the client's link (ConfigOffer), and
// renewJitsi and the cold check run. The room sits in standby (priority 50,
// the same number as provision/transports.go gives it) until the 72 h run,
// the phone measurement and the egress-container check; an app that does not
// know the jitsi type yet rejects the whole link and ConfigOffer, so give a
// room only to a client whose app supports it (update the app first). A room
// made without a client stays in the room pool (jitsi/rooms.json), never
// docs-pool.txt.

const (
	jitsiType = jitsi.Type
	// jitsiPriority is the room's priority in docPriority (and the same
	// number in provision/transports.go): standby (50, the documents'
	// standby) until the 72 h run, the phone measurement and the
	// egress-container check; 75 after them (above the documents' 50, below
	// cups.online's 100).
	jitsiPriority = 50
	// jitsiProbeEvery is how rarely a room or an instance is deep-probed:
	// https://host/config.js, two guest joins and an open JVB bridge.
	jitsiProbeEvery = 6 * time.Hour
	// jitsiRetryAfter is how long a failed probe's retry waits, so a
	// transient network failure does not count towards jitsiDeadAfter
	// within minutes.
	jitsiRetryAfter = time.Hour
	// jitsiSilentAfter is how long an online client's jitsi room may carry
	// no traffic before doctor warns: the app may not know the carrier yet,
	// or the room is dead.
	jitsiSilentAfter = 2 * time.Hour
	// jitsiDeadAfter is how many failed deep probes in a row make a room
	// (or an instance) unusable: one failure can be a network blip, two
	// with an hour between them are the service.
	jitsiDeadAfter = 2
)

// The probe time bounds below are variables so tests can shorten them.
var (
	// jitsiProbeTimeout bounds one deep probe from the CLI.
	jitsiProbeTimeout = jitsi.DefaultProbeTimeout
	// jitsiProbeTotal bounds one probe round that runs under the store
	// lock: createJitsiRoom tries its candidates within it, renewJitsi and
	// `jitsi instances --check` probe their rooms or hosts concurrently
	// within it, so a round (and the Store.Lock around it) takes seconds,
	// never minutes.
	jitsiProbeTotal = 35 * time.Second
	// jitsiCreateProbeTimeout bounds one candidate instance in
	// createJitsiRoom: a healthy host answers a deep probe in 5-8 s and a
	// broken bridge in ~12 s, so 15 s leaves the rest of the round's budget
	// to the next candidate.
	jitsiCreateProbeTimeout = 15 * time.Second
)

// jitsiDefaultInstances are the public Jitsi Meet instances from olcRTC's
// list that answered from the RU datacenter and the home provider, ordered by
// the deep probe on 2026-01-02: expressmoney, riddlerx and handyweb passed
// the full probe (two guest joins and an open JVB bridge; handyweb serves
// the object-style config.js) and are first. catonmoon answered config.js
// but not the XMPP dial, mirox joined the MUC and never got a
// session-initiate (the upstream olcRTC binary failed there too, after it
// had worked an hour earlier) and egovm answers config.js with HTTP 403 to a
// browser UA, so they stay last as fallbacks. The other 10 hosts of olcRTC's
// list fail from the datacenter and the egress too. A host is a hint, not a
// guarantee: `reflux jitsi instances --check` deep-probes them and
// ~/reflux/jitsi/instances.txt adds or reorders hosts (its entries are tried
// before the built-in list).
var jitsiDefaultInstances = []string{
	"conf.expressmoney.com",
	"meet.riddlerx.org",
	"meet.handyweb.org",
	"m.catonmoon.com",
	"meet.mirox.chat",
	"meet.egovm.ru",
}

// The two seams below are variables so tests replace them (like
// vkteamsCreateRoom): the deep probe and the random room-name bytes.
var (
	jitsiProbe = func(ctx context.Context, roomURL string) error { return jitsi.Probe(ctx, roomURL, "") }
	jitsiRand  = func(n int) []byte {
		b := make([]byte, n)
		if _, err := rand.Read(b); err != nil {
			return []byte("fallback")
		}
		return b
	}
)

// jitsiCarrierReady says whether this core build runs the jitsi carrier
// (transport/jitsi.NewTransport, registered in registry.New). True since the
// carrier landed; the gate stays so a build or a test without it can turn
// the jitsi paths off: checkDoc refuses a room for a client, render leaves it
// out of node.conf and the client's link (usableDocs), and the cold check
// stays quiet.
var jitsiCarrierReady = true

// errJitsiNotReady refuses what would put a jitsi room into a client while
// this build cannot run the carrier (jitsiCarrierReady false).
var errJitsiNotReady = errors.New("the jitsi carrier is not available in this build: a room cannot be given to a client; `reflux jitsi create` without a name keeps one in the room pool")

func isJitsi(d Doc) bool { return d.Transport == jitsiType }

// jitsiDocIndex is the index of the client's first jitsi room, -1 when it
// has none.
func jitsiDocIndex(c Client) int {
	for i, d := range c.Docs() {
		if isJitsi(d) {
			return i
		}
	}
	return -1
}

// replaceJitsiDoc puts a new room at the place of the i-th document. When
// that document was the channel's encryption context (the main one the KDF
// derived from), the old link stays as Client.Context: the peers keep
// deriving the same keys.
func (c *Client) replaceJitsiDoc(i int, url string) {
	old := c.Docs()[i]
	if c.Context == "" && c.context() == old.URL {
		c.Context = old.URL
	}
	c.setDoc(i, Doc{Transport: jitsiType, URL: url})
}

// jitsiKnownHost reports whether a link's host is one of the built-in
// Jitsi instances (used to guess a pasted document's type).
func jitsiKnownHost(raw string) bool {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return false
	}
	return containsStr(jitsiDefaultInstances, strings.ToLower(u.Hostname()))
}

// jitsiHostOf returns the host of a canonical room link, "" when the link
// does not parse.
func jitsiHostOf(url string) string {
	h, _, _, err := jitsi.ParseRoom(url)
	if err != nil {
		return ""
	}
	return h
}

// randomJitsiRoom is a fresh room name: 128 random bits, so a room URL is
// not guessable; the prefix keeps it readable in client.json.
func randomJitsiRoom() string { return "room-" + hex.EncodeToString(jitsiRand(16)) }

// jitsiInstanceState is what reflux remembers about an instance: the last
// deep probe, its retry time and the answer.
type jitsiInstanceState struct {
	Host    string    `json:"host,omitempty"`
	Checked time.Time `json:"checked,omitzero"`
	RetryAt time.Time `json:"retry_at,omitzero"`
	Alive   bool      `json:"alive,omitempty"`
	Reason  string    `json:"reason,omitempty"`
}

// jitsiRoomState is what reflux remembers about a client's room (or a pool
// room): the deep-probe answer, how many probes failed in a row, and for a
// client's room the last view of the client and since when an online client
// is not heard over it.
type jitsiRoomState struct {
	URL       string    `json:"url,omitempty"`
	Created   time.Time `json:"created,omitzero"`
	Checked   time.Time `json:"checked,omitzero"`
	RetryAt   time.Time `json:"retry_at,omitzero"`
	Alive     bool      `json:"alive,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Failures  int       `json:"failures,omitempty"`
	Online    bool      `json:"online,omitempty"`
	Live      bool      `json:"live,omitempty"`
	ColdSince time.Time `json:"cold_since,omitzero"`
	RenewErr  string    `json:"renew_error,omitempty"`
}

// probeDue says whether a room is due for a deep probe: never probed,
// jitsiProbeEvery after the last probe, or the RetryAt of a failed one.
// RetryAt is kept apart from Checked so the probe time shown by
// `reflux jitsi status` stays the time of the last probe.
func (rs jitsiRoomState) probeDue(now time.Time) bool {
	if rs.Checked.IsZero() {
		return true
	}
	if !rs.RetryAt.IsZero() {
		return !now.Before(rs.RetryAt)
	}
	return now.Sub(rs.Checked) >= jitsiProbeEvery
}

type jitsiState struct {
	Instances map[string]jitsiInstanceState `json:"instances,omitempty"`
	Clients   map[string]jitsiRoomState     `json:"clients,omitempty"`
}

// jitsiRoomPool is the room pool (jitsi/rooms.json): rooms made without a
// client. They stay out of docs-pool.txt, whose documents are handed to any
// client: a room is a carrier's own and is given to a client by hand
// (reflux docs <client> add) or by renewJitsi.
type jitsiRoomPool struct {
	Rooms []jitsiRoomState `json:"rooms,omitempty"`
}

func (s Store) jitsiDir() string           { return filepath.Join(s.Root, "jitsi") }
func (s Store) jitsiStatePath() string     { return filepath.Join(s.jitsiDir(), "state.json") }
func (s Store) jitsiRoomsPath() string     { return filepath.Join(s.jitsiDir(), "rooms.json") }
func (s Store) jitsiInstancesPath() string { return filepath.Join(s.jitsiDir(), "instances.txt") }

func (s Store) loadJitsiState() (jitsiState, error) {
	st := jitsiState{Instances: map[string]jitsiInstanceState{}, Clients: map[string]jitsiRoomState{}}
	b, err := os.ReadFile(s.jitsiStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, err
	}
	if st.Instances == nil {
		st.Instances = map[string]jitsiInstanceState{}
	}
	if st.Clients == nil {
		st.Clients = map[string]jitsiRoomState{}
	}
	return st, nil
}

func (s Store) saveJitsiState(st jitsiState) error {
	if err := os.MkdirAll(s.jitsiDir(), 0o700); err != nil {
		return err
	}
	return writeJSON(s.jitsiStatePath(), st)
}

func (s Store) loadJitsiRooms() (jitsiRoomPool, error) {
	var pool jitsiRoomPool
	b, err := os.ReadFile(s.jitsiRoomsPath())
	if errors.Is(err, os.ErrNotExist) {
		return pool, nil
	}
	if err != nil {
		return pool, err
	}
	if err := json.Unmarshal(b, &pool); err != nil {
		return pool, err
	}
	return pool, nil
}

func (s Store) saveJitsiRooms(pool jitsiRoomPool) error {
	if err := os.MkdirAll(s.jitsiDir(), 0o700); err != nil {
		return err
	}
	return writeJSON(s.jitsiRoomsPath(), pool)
}

func (s Store) addJitsiRoom(rs jitsiRoomState) error {
	pool, err := s.loadJitsiRooms()
	if err != nil {
		return err
	}
	pool.Rooms = append(pool.Rooms, rs)
	return s.saveJitsiRooms(pool)
}

// jitsiInstanceList is the built-in instance list with the hosts of
// ~/reflux/jitsi/instances.txt before it (one host per line, # comments).
// Each host is checked with the same rule as a room link.
func (s Store) jitsiInstanceList() ([]string, error) {
	hosts := append([]string(nil), jitsiDefaultInstances...)
	b, err := os.ReadFile(s.jitsiInstancesPath())
	if errors.Is(err, os.ErrNotExist) {
		return hosts, nil
	}
	if err != nil {
		return nil, err
	}
	var extra []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		host := strings.ToLower(line)
		if _, _, _, err := jitsi.ParseRoom("https://" + host + "/room-abcdef"); err != nil {
			return nil, fmt.Errorf("jitsi instances: %q is not a host name", line)
		}
		if !containsStr(hosts, host) && !containsStr(extra, host) {
			extra = append(extra, host)
		}
	}
	return append(extra, hosts...), nil
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// jitsiProbeReason turns a probe error into the bounded state reason: the
// Probe* constant, "link" for a bad room link, "error" otherwise.
func jitsiProbeReason(err error) string {
	var pe *jitsi.ProbeError
	if errors.As(err, &pe) {
		return pe.Reason
	}
	if errors.Is(err, jitsi.ErrRoomLink) || errors.Is(err, jitsi.ErrRoomURLRequired) {
		return "link"
	}
	if err != nil {
		return "error"
	}
	return ""
}

// jitsiProbeResult is one deep probe's outcome. host and url name what was
// probed; err carries the probe error (a *jitsi.ProbeError when the probe said
// why), nil when alive.
type jitsiProbeResult struct {
	url    string
	host   string
	alive  bool
	reason string
	err    error
}

// jitsiProbeOneCtx deep-probes url under parent (bounded by jitsiProbeTimeout
// too) without touching any state. A probe cut short because parent ended
// reads as unreachable: the retry logic treats it as a network failure, not
// a refusal of the instance.
func jitsiProbeOneCtx(parent context.Context, url string) jitsiProbeResult {
	host := jitsiHostOf(url)
	pctx, cancel := context.WithTimeout(parent, jitsiProbeTimeout)
	perr := jitsiProbe(pctx, url)
	cancel()
	r := jitsiProbeResult{url: url, host: host}
	switch {
	case perr == nil:
		r.alive = true
	case parent.Err() != nil:
		r.reason = jitsi.ProbeUnreachable
		r.err = &jitsi.ProbeError{Reason: jitsi.ProbeUnreachable, Err: parent.Err()}
	default:
		r.reason = jitsiProbeReason(perr)
		r.err = perr
	}
	return r
}

// jitsiProbeOne deep-probes url within timeout.
func jitsiProbeOne(url string, timeout time.Duration) jitsiProbeResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return jitsiProbeOneCtx(ctx, url)
}

// probeJitsiAll deep-probes urls concurrently within total (every probe is
// also bounded by jitsiProbeTimeout and the time left in the round) and
// returns the results aligned with urls.
func probeJitsiAll(urls []string, total time.Duration) []jitsiProbeResult {
	res := make([]jitsiProbeResult, len(urls))
	if len(urls) == 0 {
		return res
	}
	ctx, cancel := context.WithTimeout(context.Background(), total)
	defer cancel()
	var wg sync.WaitGroup
	for i, u := range urls {
		wg.Add(1)
		go func(i int, u string) {
			defer wg.Done()
			res[i] = jitsiProbeOneCtx(ctx, u)
		}(i, u)
	}
	wg.Wait()
	return res
}

// applyInstanceProbe records one deep-probe result for its instance.
func (st *jitsiState) applyInstanceProbe(r jitsiProbeResult, now time.Time) {
	inst := st.Instances[r.host]
	inst.Host = r.host
	inst.Checked = now
	inst.RetryAt = time.Time{}
	if r.alive {
		inst.Alive, inst.Reason = true, ""
	} else {
		inst.Alive, inst.Reason = false, r.reason
		inst.RetryAt = now.Add(jitsiRetryAfter)
	}
	st.Instances[r.host] = inst
}

// applyRoomProbe records one deep-probe result in a room's state.
func applyRoomProbe(rs *jitsiRoomState, r jitsiProbeResult, now time.Time) {
	rs.Checked = now
	rs.RetryAt = time.Time{}
	rs.RenewErr = ""
	if r.alive {
		rs.Alive, rs.Reason, rs.Failures = true, "", 0
		return
	}
	rs.Alive = false
	rs.Reason = r.reason
	rs.Failures++
	rs.RetryAt = now.Add(jitsiRetryAfter)
}

// probeJitsiURL deep-probes url and records the answer for its instance.
// A failed probe sets RetryAt an hour ahead in the instance state.
func (s Store) probeJitsiURL(url string, now time.Time, st *jitsiState) error {
	r := jitsiProbeOne(url, jitsiProbeTimeout)
	st.applyInstanceProbe(r, now)
	return r.err
}

// probeJitsiRoom deep-probes a client's room and records the answer in rs.
func (s Store) probeJitsiRoom(rs *jitsiRoomState, url string, now time.Time, st *jitsiState) error {
	r := jitsiProbeOne(url, jitsiProbeTimeout)
	st.applyInstanceProbe(r, now)
	applyRoomProbe(rs, r, now)
	return r.err
}

// createJitsiRoom makes a room on the first instance that answers the deep
// probe (config.js, two guest joins and an open JVB bridge on this very room
// URL). Instances whose last failure waits for its retry (RetryAt) are tried
// last; avoidHost is the instance the room is leaving, skipped while another
// host is known.
//
// The whole attempt stays within jitsiProbeTotal and every candidate within
// jitsiCreateProbeTimeout: the caller holds the store lock, and a round of
// candidates must not take minutes. An instance already probed in this round
// (Checked equal to now) is not probed again: an alive one is used at once
// (a renew round replacing several rooms shares one probe round), a dead one
// counts with its reason.
func (s Store) createJitsiRoom(now time.Time, st *jitsiState, avoidHost string) (string, error) {
	hosts, err := s.jitsiInstanceList()
	if err != nil {
		return "", err
	}
	var first, rest []string
	for _, h := range hosts {
		if h == avoidHost && len(hosts) > 1 {
			continue
		}
		inst := st.Instances[h]
		if inst.RetryAt.IsZero() || !now.Before(inst.RetryAt) {
			first = append(first, h)
		} else {
			rest = append(rest, h)
		}
	}
	order := append(first, rest...)
	if len(order) == 0 {
		return "", errors.New("no Jitsi instance to try (the only instance is the one being left)")
	}
	budget := time.Now().Add(jitsiProbeTotal)
	var reasons []string
	for _, host := range order {
		inst := st.Instances[host]
		if inst.Checked.Equal(now) {
			if inst.Alive {
				return "https://" + host + "/" + randomJitsiRoom(), nil
			}
			reason := inst.Reason
			if reason == "" {
				reason = "not usable"
			}
			reasons = append(reasons, host+": "+reason)
			continue
		}
		left := time.Until(budget)
		if left <= 0 {
			reasons = append(reasons, "probe budget of "+jitsiProbeTotal.String()+" is spent")
			break
		}
		url := "https://" + host + "/" + randomJitsiRoom()
		r := jitsiProbeOne(url, min(jitsiCreateProbeTimeout, left))
		st.applyInstanceProbe(r, now)
		if r.alive {
			return url, nil
		}
		reasons = append(reasons, host+": "+r.reason)
	}
	return "", fmt.Errorf("no Jitsi instance answered the deep probe (%s)", strings.Join(reasons, "; "))
}

// jitsiOnline asks the client's node whether the client is online right now
// and whether data goes over the jitsi document. known is false when the
// node does not answer (not running, or no IPC).
func (s Store) jitsiOnline(c Client, docIdx int, now time.Time) (online, live, known bool) {
	st, err := readNodeStatus(s.ipcPath(c.Name), 3*time.Second)
	if err != nil {
		return false, false, false
	}
	st.Connected = clientThere(st, now)
	if !st.Connected {
		return false, false, true
	}
	statuses := docStatuses(c, st)
	return true, docIdx >= 0 && docIdx < len(statuses) && statuses[docIdx].live, true
}

// renewJitsi replaces rooms that stopped working. In the full check round:
//
//   - a client online and heard over the room proves the room and its
//     instance without a probe (a probe would add two guests to a working
//     room);
//   - otherwise the room is deep-probed when due (jitsiProbeEvery, or an
//     hour after a failure); jitsiDeadAfter failed probes in a row make it
//     dead;
//   - a dead room is replaced with a fresh room on another instance that
//     answers the deep probe. A client with a single document is not moved
//     (the app would lose the only link): doctor warns instead;
//   - every round it notes whether an online client is heard over the room,
//     so doctor can warn when that lasts jitsiSilentAfter (an app that does
//     not know the carrier, or a dead room).
//
// Rooms never expire, so there is no age rotation: a room stays until its
// instance refuses or breaks.
func (s Store) renewJitsi(now time.Time) ([]docChange, error) {
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	active := 0
	for _, c := range clients {
		if c.Active(now) && jitsiDocIndex(c) >= 0 {
			active++
		}
	}
	if active == 0 {
		return nil, nil
	}
	st, err := s.loadJitsiState()
	if err != nil {
		return nil, err
	}
	changed := false
	var out []docChange
	type roomWork struct {
		c     Client
		di    int
		doc   Doc
		rs    jitsiRoomState
		probe bool
	}
	var work []roomWork
	for _, c := range clients {
		if !c.Active(now) {
			continue
		}
		di := jitsiDocIndex(c)
		if di < 0 {
			continue
		}
		doc := c.Docs()[di]
		rs := st.Clients[c.Name]
		if rs.URL != doc.URL {
			rs = jitsiRoomState{URL: doc.URL, Created: now}
			changed = true
		}
		if rs.Created.IsZero() {
			rs.Created = now
			changed = true
		}
		online, live, known := s.jitsiOnline(c, di, now)
		if known {
			if rs.Online != online || rs.Live != live {
				rs.Online, rs.Live = online, live
				changed = true
			}
			switch {
			case !online || live:
				if !rs.ColdSince.IsZero() {
					rs.ColdSince = time.Time{}
					changed = true
				}
			case rs.ColdSince.IsZero():
				rs.ColdSince = now
				changed = true
			}
		}
		// Traffic over the room proves both the room and its instance.
		if online && live {
			if !rs.Alive || rs.Checked.IsZero() || now.Sub(rs.Checked) >= jitsiProbeEvery {
				rs.Alive, rs.Reason, rs.Failures, rs.RetryAt, rs.Checked = true, "", 0, time.Time{}, now
				changed = true
				if host := jitsiHostOf(doc.URL); host != "" {
					inst := st.Instances[host]
					inst.Host, inst.Alive, inst.Reason, inst.RetryAt, inst.Checked = host, true, "", time.Time{}, now
					st.Instances[host] = inst
				}
			}
		} else if rs.probeDue(now) {
			// Due rooms are deep-probed after this pass, all at once and
			// within jitsiProbeTotal: the caller holds the store lock, so a
			// round of rooms must not take N times a probe timeout.
			work = append(work, roomWork{c: c, di: di, doc: doc, rs: rs, probe: true})
			continue
		}
		work = append(work, roomWork{c: c, di: di, doc: doc, rs: rs})
	}
	var dueURLs []string
	var dueIdx []int
	for i := range work {
		if work[i].probe {
			dueURLs = append(dueURLs, work[i].doc.URL)
			dueIdx = append(dueIdx, i)
		}
	}
	if len(dueURLs) > 0 {
		changed = true
		for k, r := range probeJitsiAll(dueURLs, jitsiProbeTotal) {
			w := &work[dueIdx[k]]
			st.applyInstanceProbe(r, now)
			applyRoomProbe(&w.rs, r, now)
			w.probe = false
		}
	}
	for i := range work {
		w := &work[i]
		c, di, doc, rs := w.c, w.di, w.doc, w.rs
		dead := !rs.Alive && rs.Failures >= jitsiDeadAfter
		if dead && !rs.Checked.IsZero() && (rs.RenewErr == "" || rs.probeDue(now)) {
			if len(c.Docs()) < 2 {
				const msg = "single document: add another first"
				if rs.RenewErr != msg {
					rs.RenewErr = msg
					changed = true
				}
				st.Clients[c.Name] = rs
				continue
			}
			url, cerr := s.createJitsiRoom(now, &st, jitsiHostOf(doc.URL))
			if cerr != nil {
				msg := "create: " + cerr.Error()
				if rs.RenewErr != msg {
					rs.RenewErr = msg
					changed = true
				}
				st.Clients[c.Name] = rs
				continue
			}
			old := doc
			c.replaceJitsiDoc(di, url)
			if err := s.Save(c); err != nil {
				return out, err
			}
			st.Clients[c.Name] = jitsiRoomState{URL: url, Created: now, Checked: now, Alive: true, Online: rs.Online, Live: rs.Live}
			changed = true
			nd := Doc{Transport: jitsiType, URL: url}
			out = append(out, docChange{Jitsi: true, Doc: old, Client: c.Name, New: &nd})
			continue
		}
		st.Clients[c.Name] = rs
	}
	if changed {
		if err := s.saveJitsiState(st); err != nil {
			return out, err
		}
	}
	return out, nil
}

// jitsiChangeMessage tells the owner that a room was replaced.
func jitsiChangeMessage(ch docChange) (string, []any) {
	e := html.EscapeString
	if ch.Err != nil {
		return "docs.jitsi.failed", []any{e(ch.Client), e(ch.Err.Error())}
	}
	return "docs.jitsi.renewed", []any{e(ch.Client)}
}

// cmdJitsi is `reflux jitsi [status [--probe] [<client>] | instances [--check] |
// check <url> | create [--no-apply] [<client>] | renew [--no-apply] <client> [<n>]]`.
func cmdJitsi(s Store, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return cmdJitsiStatus(s, nil, stdout)
	}
	switch args[0] {
	case "status":
		return cmdJitsiStatus(s, args[1:], stdout)
	case "instances":
		return cmdJitsiInstances(s, args[1:], stdout)
	case "check":
		return cmdJitsiCheck(s, args[1:], stdout)
	case "create":
		return cmdJitsiCreate(s, args[1:], stdout)
	case "renew":
		return cmdJitsiRenew(s, args[1:], stdout)
	}
	return errors.New("usage: reflux jitsi [status [--probe] [<client>] | instances [--check] | check <url> | create [--no-apply] [<client>] | renew [--no-apply] <client> [<n>]]")
}

// jitsiAge is a room's age for status, "age unknown" without a creation
// time.
func jitsiAge(rs jitsiRoomState, now time.Time) string {
	if rs.Created.IsZero() {
		return "age unknown"
	}
	return "age " + durationIn(langEN, now.Sub(rs.Created))
}

// jitsiLastProbe is the status phrase for the last probe.
func jitsiLastProbe(rs jitsiRoomState) string {
	if rs.Checked.IsZero() {
		return "never probed"
	}
	state := "alive"
	if !rs.Alive {
		state = "not usable: " + rs.Reason
	}
	last := fmt.Sprintf("%s (%s)", state, rs.Checked.Local().Format("02.01 15:04"))
	if !rs.RetryAt.IsZero() {
		last += ", retry at " + rs.RetryAt.Local().Format("15:04")
	}
	return last
}

// cmdJitsiStatus lists the rooms: clients with a Jitsi room, then the room
// pool, each with its age and last probe; --probe deep-probes each room now
// and records the answer.
func cmdJitsiStatus(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("jitsi status")
	probe := fs.Bool("probe", false, "deep-probe the room links now (config.js, guest join, bridge)")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(pos) > 1 {
		return errors.New("usage: reflux jitsi status [--probe] [<client>]")
	}
	clients, err := s.List()
	if err != nil {
		return err
	}
	st, err := s.loadJitsiState()
	if err != nil {
		return err
	}
	pool, err := s.loadJitsiRooms()
	if err != nil {
		return err
	}
	now := time.Now()
	any := false
	for _, c := range clients {
		if len(pos) == 1 && c.Name != pos[0] {
			continue
		}
		for i, d := range c.Docs() {
			if !isJitsi(d) {
				continue
			}
			any = true
			rs := st.Clients[c.Name]
			if rs.URL != d.URL {
				rs = jitsiRoomState{}
			}
			fmt.Fprintf(stdout, "%s  document %d  %s  %s  last probe: %s\n", c.Name, i+1, d.URL, jitsiAge(rs, now), jitsiLastProbe(rs))
			if !*probe {
				continue
			}
			if rs.URL != d.URL {
				rs = jitsiRoomState{URL: d.URL, Created: now}
			}
			if perr := s.probeJitsiRoom(&rs, d.URL, now, &st); perr == nil {
				fmt.Fprintln(stdout, "  probe: alive")
			} else {
				fmt.Fprintf(stdout, "  probe: not usable (%s)\n", rs.Reason)
			}
			st.Clients[c.Name] = rs
		}
	}
	if len(pos) == 0 {
		for i := range pool.Rooms {
			r := &pool.Rooms[i]
			any = true
			fmt.Fprintf(stdout, "room pool  %s  %s  last probe: %s\n", r.URL, jitsiAge(*r, now), jitsiLastProbe(*r))
			if !*probe {
				continue
			}
			if perr := s.probeJitsiRoom(r, r.URL, now, &st); perr == nil {
				fmt.Fprintln(stdout, "  probe: alive")
			} else {
				fmt.Fprintf(stdout, "  probe: not usable (%s)\n", r.Reason)
			}
		}
	}
	if !any {
		fmt.Fprintln(stdout, "No jitsi rooms: no client has one and the room pool is empty.")
		return nil
	}
	if *probe {
		if err := s.saveJitsiState(st); err != nil {
			return err
		}
		if err := s.saveJitsiRooms(pool); err != nil {
			return err
		}
	}
	return nil
}

// cmdJitsiInstances lists the instance list (the built-in one and
// ~/reflux/jitsi/instances.txt) with the last deep-probe answer; --check
// deep-probes every instance now on a throwaway room.
func cmdJitsiInstances(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("jitsi instances")
	check := fs.Bool("check", false, "deep-probe every instance now")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("usage: reflux jitsi instances [--check]")
	}
	hosts, err := s.jitsiInstanceList()
	if err != nil {
		return err
	}
	st, err := s.loadJitsiState()
	if err != nil {
		return err
	}
	now := time.Now()
	if *check {
		// All hosts are deep-probed concurrently, within jitsiProbeTotal:
		// the command holds the store lock, and a list of slow hosts must
		// not take minutes.
		urls := make([]string, len(hosts))
		for i, h := range hosts {
			urls[i] = "https://" + h + "/" + randomJitsiRoom()
		}
		for i, r := range probeJitsiAll(urls, jitsiProbeTotal) {
			st.applyInstanceProbe(r, now)
			if r.alive {
				fmt.Fprintf(stdout, "%-28s alive\n", hosts[i])
			} else {
				fmt.Fprintf(stdout, "%-28s not usable: %s\n", hosts[i], r.reason)
			}
		}
		return s.saveJitsiState(st)
	}
	for _, h := range hosts {
		inst := st.Instances[h]
		switch {
		case inst.Checked.IsZero():
			fmt.Fprintf(stdout, "%-28s never checked (reflux jitsi instances --check)\n", h)
		case inst.Alive:
			fmt.Fprintf(stdout, "%-28s alive (checked %s)\n", h, inst.Checked.Local().Format("02.01 15:04"))
		default:
			fmt.Fprintf(stdout, "%-28s not usable: %s (checked %s)\n", h, inst.Reason, inst.Checked.Local().Format("02.01 15:04"))
		}
	}
	return nil
}

// cmdJitsiCheck deep-probes one room link now and prints the answer.
func cmdJitsiCheck(s Store, args []string, stdout io.Writer) error {
	if len(args) != 1 {
		return errors.New("usage: reflux jitsi check <room-url>")
	}
	canon, err := jitsi.NormalizeRoom(args[0])
	if err != nil {
		return err
	}
	st, err := s.loadJitsiState()
	if err != nil {
		return err
	}
	now := time.Now()
	if perr := s.probeJitsiURL(canon, now, &st); perr != nil {
		reason := jitsiProbeReason(perr)
		fmt.Fprintf(stdout, "%s: not usable (%s)\n", canon, reason)
		_ = s.saveJitsiState(st)
		return fmt.Errorf("jitsi probe failed: %s", reason)
	}
	fmt.Fprintf(stdout, "%s: alive\n", canon)
	return s.saveJitsiState(st)
}

// cmdJitsiCreate makes a room on an instance that answers the deep probe.
// Without a client name the room goes to the room pool (jitsi/rooms.json),
// never to docs-pool.txt; with a name it is added to the client as a
// document, which is refused until the carrier is in the build
// (jitsiCarrierReady).
func cmdJitsiCreate(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("jitsi create")
	noApply := fs.Bool("no-apply", false, "do not restart the node")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(pos) > 1 {
		return errors.New("usage: reflux jitsi create [--no-apply] [<client>]")
	}
	var name string
	if len(pos) == 1 {
		name = pos[0]
		c, err := s.Get(name)
		if err != nil {
			return err
		}
		if !jitsiCarrierReady {
			return errJitsiNotReady
		}
		if len(c.Docs()) >= maxDocs {
			return fmt.Errorf("%s has %d documents already, the most a client gets", name, maxDocs)
		}
	}
	st, err := s.loadJitsiState()
	if err != nil {
		return err
	}
	now := time.Now()
	uri, err := s.createJitsiRoom(now, &st, "")
	if err != nil {
		_ = s.saveJitsiState(st)
		return fmt.Errorf("create jitsi room: %w", err)
	}
	d := Doc{Transport: jitsiType, URL: uri}
	if name == "" {
		if err := s.Init(); err != nil {
			return err
		}
		if err := s.saveJitsiState(st); err != nil {
			return err
		}
		if err := s.addJitsiRoom(jitsiRoomState{URL: uri, Created: now, Checked: now, Alive: true}); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Created Jitsi room and saved to the room pool (%s): %s\n", s.jitsiRoomsPath(), uri)
		fmt.Fprintf(stdout, "To give it to a client: reflux docs <client> add --transport jitsi %s (or `reflux jitsi create <client>` for a fresh room).\n", uri)
		return nil
	}
	c, err := s.AddDoc(name, d)
	if err != nil {
		_ = s.saveJitsiState(st)
		return err
	}
	st.Clients[name] = jitsiRoomState{URL: uri, Created: now, Checked: now, Alive: true}
	if err := s.saveJitsiState(st); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: jitsi room added as document %d (priority %d, standby): %s\n", c.Name, len(c.Docs()), docPriority(c.Docs(), len(c.Docs())-1), uri)
	if !*noApply && c.Active(now) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else if err := s.SyncConf(c); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Note: an app that does not know the jitsi type yet rejects the whole link and ConfigOffer — give a room only to a client whose app supports it (update the app first).")
	fmt.Fprintf(stdout, "An app that supports the type picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// cmdJitsiRenew replaces a client's room with a fresh one on an instance
// that answers the deep probe, at the same place (order and priority stay,
// the old link never reaches the pool). A client with a single document is
// refused: the app would lose its only link and never hear of the new room.
func cmdJitsiRenew(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("jitsi renew")
	noApply := fs.Bool("no-apply", false, "do not restart the node")
	var pos []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			break
		}
		pos = append(pos, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if len(pos) < 1 || len(pos) > 2 {
		return errors.New("usage: reflux jitsi renew [--no-apply] <client> [<n>]")
	}
	if !jitsiCarrierReady {
		return errJitsiNotReady
	}
	name := pos[0]
	c, err := s.Get(name)
	if err != nil {
		return err
	}
	idx := -1
	if len(pos) == 2 {
		n, err := strconv.Atoi(pos[1])
		if err != nil {
			return fmt.Errorf("jitsi renew: %q is not a document number", pos[1])
		}
		idx = n - 1
		if idx < 0 || idx >= len(c.Docs()) || !isJitsi(c.Docs()[idx]) {
			return fmt.Errorf("%s: document %s is not a jitsi room", name, pos[1])
		}
	} else {
		idx = jitsiDocIndex(c)
		if idx < 0 {
			return fmt.Errorf("%s has no jitsi room: reflux jitsi create %s", name, name)
		}
	}
	if len(c.Docs()) == 1 {
		return fmt.Errorf("%s has only this document: give it another first, or revoke the client", name)
	}
	st, err := s.loadJitsiState()
	if err != nil {
		return err
	}
	now := time.Now()
	oldHost := jitsiHostOf(c.Docs()[idx].URL)
	uri, err := s.createJitsiRoom(now, &st, oldHost)
	if err != nil {
		_ = s.saveJitsiState(st)
		return fmt.Errorf("create jitsi room: %w", err)
	}
	c.replaceJitsiDoc(idx, uri)
	if err := s.Save(c); err != nil {
		return err
	}
	st.Clients[name] = jitsiRoomState{URL: uri, Created: now, Checked: now, Alive: true}
	if err := s.saveJitsiState(st); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: new jitsi room as document %d (priority %d): %s\n", c.Name, idx+1, docPriority(c.Docs(), idx), uri)
	if !*noApply && c.Active(now) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else if err := s.SyncConf(c); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Note: an app that does not know the jitsi type yet rejects the whole link and ConfigOffer — give a room only to a client whose app supports it (update the app first).")
	fmt.Fprintf(stdout, "An app that supports the type picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// jitsi reports the clients with a Jitsi room, a room whose probe failed, a
// failed replacement, a room an online client does not use for
// jitsiSilentAfter hours, and the state where no instance is known to answer
// the deep probe. The usage check is gated by jitsiCarrierReady: without the
// carrier in this build there is never traffic over a room.
func (d *doctor) jitsi(s Store) {
	clients, err := s.List()
	if err != nil {
		return
	}
	var with []Client
	for _, c := range clients {
		if jitsiDocIndex(c) >= 0 {
			with = append(with, c)
		}
	}
	if len(with) == 0 {
		d.ok("jitsi", "clients.jitsi.none")
		return
	}
	d.ok("jitsi", "clients.jitsi", len(with))
	st, err := s.loadJitsiState()
	if err != nil {
		return
	}
	now := time.Now()
	checked, alive := 0, 0
	for _, inst := range st.Instances {
		if !inst.Checked.IsZero() {
			checked++
		}
		if inst.Alive {
			alive++
		}
	}
	if checked > 0 && alive == 0 {
		d.warn("jitsi-instances", "jitsi.instances.none")
	}
	for _, c := range with {
		rs := st.Clients[c.Name]
		if rs.URL == "" || rs.URL != c.Docs()[jitsiDocIndex(c)].URL {
			continue
		}
		switch {
		case rs.RenewErr != "":
			d.warn("jitsi:"+c.Name, "clients.jitsi.renewfailed", c.Name, rs.RenewErr)
		case !rs.Checked.IsZero() && !rs.Alive:
			d.warn("jitsi:"+c.Name, "clients.jitsi.dead", c.Name, rs.Reason, c.Name)
		case jitsiCarrierReady && !rs.ColdSince.IsZero() && now.Sub(rs.ColdSince) >= jitsiSilentAfter:
			d.warn("jitsi-usage:"+c.Name, "clients.jitsi.cold", c.Name, durationPhrase(now.Sub(rs.ColdSince)), c.Name)
		case !rs.Online:
			d.silent(levelOK, "jitsi-usage:"+c.Name, "clients.jitsi.offline", c.Name)
		}
	}
}
