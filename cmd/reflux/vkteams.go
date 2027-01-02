package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/jitsi"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
)

// VK Teams rooms (the vkteams carrier). A room is a guest-created call
// invite (https://calls.myteam.mail.ru/join/<hash>): creating one needs no
// account, cookies or VK login, and both ends join it as guests.
//
//	reflux/vkteams/state.json  per-client room state (probe, cold tracking)
//	reflux/vkteams/rooms.json  the room pool: rooms made without a client
//
// The carrier itself lives in transport/vkteams (VK Calls signalling, WebRTC
// media track, VP8/KCP channel; NOTICE.md). vkteamsCarrierReady is true:
// `reflux vkteams create <client>`, `renew` and `reflux docs <client> add
// vkteams ...` give a room to a client, node.conf and the client's link
// (ConfigOffer) carry it, and renewVKTeams and the cold check run. The room
// sits in standby (priority 50) until the 72 h room-lifetime test and the
// phone measurement pass; an app that does not know the vkteams type yet
// rejects the whole link and ConfigOffer, so give a room only to a client
// whose app supports it. A room made without a client stays in the room
// pool (vkteams/rooms.json), never docs-pool.txt.

const (
	vkteamsType = vkteams.Type
	// vkteamsPriority is the room's priority in docPriority: standby (50,
	// the same as the documents' standby) while the room lifetime and the
	// phone numbers are unproven. It moves above cups.online (100) and the
	// documents (50) only after the 72 h room test and the phone test.
	vkteamsPriority = 50
	// vkteamsRenewHour is the quiet hour (04:00-05:00 local) for the planned
	// rotation of a live room; a dead room is replaced at any hour.
	// renewVKTeamsAt takes the hour as a parameter.
	vkteamsRenewHour = 4
	// vkteamsRotateAfter is the age after which a live room is replaced in
	// the quiet hour. The room's real lifetime is unknown until the 72 h
	// test; until then a day-old room is rotated before it can break.
	vkteamsRotateAfter = 24 * time.Hour
	// vkteamsProbeEvery is how rarely a room link is probed with a guest
	// join: a join is the only call that tells a live room from a gone one.
	vkteamsProbeEvery = 6 * time.Hour
	// vkteamsSilentAfter is how long an online client's vkteams room may
	// carry no traffic before doctor warns: the app may not know the
	// carrier yet, or the room is dead.
	vkteamsSilentAfter = 2 * time.Hour
	// vkteamsCallTimeout bounds one room API call (create, probe).
	vkteamsCallTimeout = 25 * time.Second
	// vkteamsReasonNetwork is the state's reason when a probe failed below
	// the service (a timeout or a dead network), so it is not a refusal.
	vkteamsReasonNetwork = "network"
)

// The two network calls are variables so tests replace them (like
// telemostAPI).
var (
	vkteamsCreateRoom = func(ctx context.Context) (string, error) {
		return vkteams.NewAPI("").CreateRoom(ctx)
	}
	vkteamsProbeRoom = func(ctx context.Context, roomURL string) error {
		_, err := vkteams.NewAPI("").Join(ctx, roomURL, "")
		return err
	}
)

// vkteamsCarrierReady says whether this core build runs the vkteams
// carrier (transport/vkteams.NewTransport, registered in registry.New).
// True since the carrier landed; the gate stays so a build or a test
// without it can turn the vkteams paths off: checkDoc refuses a room for a
// client, render leaves it out of node.conf and the client's link
// (usableDocs), and the cold check stays quiet.
var vkteamsCarrierReady = true

// errVKTeamsNotReady refuses what would put a vkteams room into a client
// while this build cannot run the carrier (vkteamsCarrierReady false).
var errVKTeamsNotReady = errors.New("the vkteams carrier is not available in this build: a room cannot be given to a client; `reflux vkteams create` without a name keeps one in the room pool")

// carrierReady says whether this build runs the transport type: a vkteams
// document is left out of node.conf and the client's link while the carrier
// is not in the build, so a client that has one keeps working over its other
// documents instead of taking its node down.
func carrierReady(transport string) bool {
	return (transport != vkteamsType || vkteamsCarrierReady) && (transport != jitsiType || jitsiCarrierReady)
}

// usableDocs is c's documents this build runs, in order: vkteams rooms are
// left out until the carrier is in the build (carrierReady).
func usableDocs(c Client) []Doc {
	docs := c.Docs()
	out := make([]Doc, 0, len(docs))
	for _, d := range docs {
		if carrierReady(d.Transport) {
			out = append(out, d)
		}
	}
	return out
}

// errNoUsableDocs says a client's documents are all vkteams rooms while this
// build has no carrier for them: nothing can be rendered for its node.
func errNoUsableDocs(c Client) error {
	return fmt.Errorf("%s has only vkteams room(s), and this build has no vkteams carrier: give it another document first (reflux docs %s add <url>)", c.Name, c.Name)
}

func isVKTeams(d Doc) bool { return d.Transport == vkteamsType }

// normalizeDoc puts a vkteams room link into its canonical join form and a
// jitsi room link into its canonical form; other documents pass through
// unchanged.
func normalizeDoc(d Doc) (Doc, error) {
	switch d.Transport {
	case vkteamsType:
		u, err := vkteams.NormalizeRoom(d.URL)
		if err != nil {
			return d, err
		}
		d.URL = u
	case jitsiType:
		u, err := jitsi.NormalizeRoom(d.URL)
		if err != nil {
			return d, err
		}
		d.URL = u
	}
	return d, nil
}

// vkteamsDocIndex is the index of the client's first vkteams room, -1 when
// it has none.
func vkteamsDocIndex(c Client) int {
	for i, d := range c.Docs() {
		if isVKTeams(d) {
			return i
		}
	}
	return -1
}

// replaceVKTeamsDoc puts a new room at the place of the i-th document. When
// that document was the channel's encryption context (the main one the KDF
// derived from), the old link stays as Client.Context: the peers keep
// deriving the same keys.
func (c *Client) replaceVKTeamsDoc(i int, url string) {
	old := c.Docs()[i]
	if c.Context == "" && c.context() == old.URL {
		c.Context = old.URL
	}
	c.setDoc(i, Doc{Transport: vkteamsType, URL: url})
}

// vkteamsRoomState is what reflux remembers about a room: when it was made,
// the last probe, the retry time after a network failure, and for a client's
// room the last view of the client and since when an online client's room
// carries nothing. It holds the room link (like docs-state.json holds
// document links). A room of the room pool (rooms.json) uses the same
// fields without the client ones.
type vkteamsRoomState struct {
	URL       string    `json:"url,omitempty"`
	Created   time.Time `json:"created,omitzero"`
	Checked   time.Time `json:"checked,omitzero"`
	RetryAt   time.Time `json:"retry_at,omitzero"`
	Alive     bool      `json:"alive,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Online    bool      `json:"online,omitempty"`
	Live      bool      `json:"live,omitempty"`
	ColdSince time.Time `json:"cold_since,omitzero"`
	RenewErr  string    `json:"renew_error,omitempty"`
}

// probeDue says whether a room is due for a guest-join probe: never probed,
// vkteamsProbeEvery after the last probe, or the RetryAt of a network
// failure. RetryAt is kept apart from Checked so the probe time shown by
// `reflux vkteams status` stays the time of the last probe.
func (rs vkteamsRoomState) probeDue(now time.Time) bool {
	if rs.Checked.IsZero() {
		return true
	}
	if !rs.RetryAt.IsZero() {
		return !now.Before(rs.RetryAt)
	}
	return now.Sub(rs.Checked) >= vkteamsProbeEvery
}

// probeVKTeams runs one guest join for url at now and records the answer in
// rs: the probe time, alive/reason, a retry time an hour ahead after a
// network failure (not a service refusal).
func probeVKTeams(rs *vkteamsRoomState, url string, now time.Time) error {
	pctx, cancel := context.WithTimeout(context.Background(), vkteamsCallTimeout)
	defer cancel()
	perr := vkteamsProbeRoom(pctx, url)
	rs.Checked = now
	rs.RetryAt = time.Time{}
	rs.RenewErr = ""
	if perr == nil {
		rs.Alive, rs.Reason = true, ""
		return nil
	}
	rs.Alive, rs.Reason = false, vkteamsErrReason(perr)
	if rs.Reason == vkteamsReasonNetwork {
		rs.RetryAt = now.Add(time.Hour)
	}
	return perr
}

// vkteamsRoomPool is the room pool (vkteams/rooms.json): rooms made without
// a client. They stay out of docs-pool.txt, whose documents are handed to
// any client: a room is a carrier's own and is given to a client by hand
// (reflux docs <client> add) or by renewVKTeams.
type vkteamsRoomPool struct {
	Rooms []vkteamsRoomState `json:"rooms,omitempty"`
}

type vkteamsState struct {
	Clients map[string]vkteamsRoomState `json:"clients,omitempty"`
}

func (s Store) vkteamsDir() string       { return filepath.Join(s.Root, "vkteams") }
func (s Store) vkteamsStatePath() string { return filepath.Join(s.vkteamsDir(), "state.json") }

func (s Store) loadVKTeamsState() (vkteamsState, error) {
	st := vkteamsState{Clients: map[string]vkteamsRoomState{}}
	b, err := os.ReadFile(s.vkteamsStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, err
	}
	if st.Clients == nil {
		st.Clients = map[string]vkteamsRoomState{}
	}
	return st, nil
}

func (s Store) saveVKTeamsState(st vkteamsState) error {
	if err := os.MkdirAll(s.vkteamsDir(), 0o700); err != nil {
		return err
	}
	return writeJSON(s.vkteamsStatePath(), st)
}

// recordVKTeamsRoom remembers a room just created by hand (created at now,
// not probed yet).
func (s Store) recordVKTeamsRoom(name, url string, now time.Time) error {
	st, err := s.loadVKTeamsState()
	if err != nil {
		return err
	}
	st.Clients[name] = vkteamsRoomState{URL: url, Created: now}
	return s.saveVKTeamsState(st)
}

func (s Store) vkteamsRoomsPath() string { return filepath.Join(s.vkteamsDir(), "rooms.json") }

func (s Store) loadVKTeamsRooms() (vkteamsRoomPool, error) {
	var pool vkteamsRoomPool
	b, err := os.ReadFile(s.vkteamsRoomsPath())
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

func (s Store) saveVKTeamsRooms(pool vkteamsRoomPool) error {
	if err := os.MkdirAll(s.vkteamsDir(), 0o700); err != nil {
		return err
	}
	return writeJSON(s.vkteamsRoomsPath(), pool)
}

// addVKTeamsRoom appends a freshly made room to the room pool.
func (s Store) addVKTeamsRoom(url string, now time.Time) error {
	pool, err := s.loadVKTeamsRooms()
	if err != nil {
		return err
	}
	pool.Rooms = append(pool.Rooms, vkteamsRoomState{URL: url, Created: now})
	return s.saveVKTeamsRooms(pool)
}

// vkteamsErrReason turns a probe/create error into the bounded state reason:
// link_unknown, guests_refused, vk_error or network.
func vkteamsErrReason(err error) string {
	if r := vkteams.Reason(err); r != "" {
		return r
	}
	switch {
	case errors.Is(err, vkteams.ErrLinkUnknown):
		return vkteams.ReasonLinkUnknown
	case errors.Is(err, vkteams.ErrGuestsRefused):
		return vkteams.ReasonGuestsRefused
	case errors.Is(err, vkteams.ErrAPIRejected), errors.Is(err, vkteams.ErrNameRequired), errors.Is(err, vkteams.ErrLinkForbidden):
		return vkteams.ReasonVKError
	}
	return vkteamsReasonNetwork
}

// vkteamsOnline asks the client's node whether the client is online right
// now and whether data goes over the vkteams document. known is false when
// the node does not answer (not running, or no IPC).
func (s Store) vkteamsOnline(c Client, docIdx int, now time.Time) (online, live, known bool) {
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

// renewVKTeams replaces the rooms due for a new link in one round: a room
// whose link is gone (link_unknown) at any hour, and a live room older than
// vkteamsRotateAfter during the quiet hour. Every due client is handled in
// the same round (one create call each, bounded by vkteamsCallTimeout; the
// round runs every docCheckEvery and the node restarts are one apply at the
// end), so more than a handful of clients do not have to wait days for the
// quiet hour. A client with a single document is not moved: the app would
// lose the only link and never hear of the new one, so doctor warns instead.
// Every round it also notes whether an online client is heard over the room
// (doctor warns when that lasts vkteamsSilentAfter, once the carrier is in
// the build), telling a client whose session never came up apart from one
// that is online but not using the room.
func (s Store) renewVKTeams(now time.Time) ([]docChange, error) {
	return s.renewVKTeamsAt(now, vkteamsRenewHour)
}

func (s Store) renewVKTeamsAt(now time.Time, hour int) ([]docChange, error) {
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	active := 0
	for _, c := range clients {
		if c.Active(now) && vkteamsDocIndex(c) >= 0 {
			active++
		}
	}
	if active == 0 {
		return nil, nil
	}
	st, err := s.loadVKTeamsState()
	if err != nil {
		return nil, err
	}
	changed := false
	var out []docChange
	for _, c := range clients {
		if !c.Active(now) {
			continue
		}
		di := vkteamsDocIndex(c)
		if di < 0 {
			continue
		}
		doc := c.Docs()[di]
		rs := st.Clients[c.Name]
		if rs.URL != doc.URL {
			rs = vkteamsRoomState{URL: doc.URL, Created: now}
			changed = true
		}
		if rs.Created.IsZero() {
			rs.Created = now
			changed = true
		}

		// Probe at most every vkteamsProbeEvery: one guest join tells a
		// live room from a gone link. A network failure sets a retry time
		// an hour ahead (RetryAt), not a backdated probe time.
		if rs.probeDue(now) {
			_ = probeVKTeams(&rs, doc.URL, now)
			changed = true
		}

		// Online-but-unused: an online client whose room carries no traffic
		// is either an app that does not know the carrier or a dead room. A
		// client that is away (no session) is not counted.
		online, live, known := s.vkteamsOnline(c, di, now)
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

		dead := !rs.Alive && rs.Reason == vkteams.ReasonLinkUnknown
		rotate := rs.Alive && now.Hour() == hour && !rs.Created.IsZero() && now.Sub(rs.Created) >= vkteamsRotateAfter
		if !dead && !rotate {
			st.Clients[c.Name] = rs
			continue
		}
		if len(c.Docs()) < 2 {
			rs.RenewErr = "single document: add another first"
			st.Clients[c.Name] = rs
			changed = true
			continue
		}
		cctx, cancel := context.WithTimeout(context.Background(), vkteamsCallTimeout)
		url, cerr := vkteamsCreateRoom(cctx)
		cancel()
		if cerr != nil {
			rs.RenewErr = "create: " + vkteamsErrReason(cerr)
			st.Clients[c.Name] = rs
			changed = true
			continue
		}
		if _, _, err := vkteams.ParseRoom(url); err != nil {
			rs.RenewErr = "create: bad room link"
			st.Clients[c.Name] = rs
			changed = true
			continue
		}
		old := doc
		c.replaceVKTeamsDoc(di, url)
		if err := s.Save(c); err != nil {
			return out, err
		}
		st.Clients[c.Name] = vkteamsRoomState{URL: url, Created: now, Checked: now, Alive: true, Online: rs.Online, Live: rs.Live}
		changed = true
		nd := Doc{Transport: vkteamsType, URL: url}
		out = append(out, docChange{VKTeams: true, Doc: old, Client: c.Name, New: &nd})
	}
	if changed {
		if err := s.saveVKTeamsState(st); err != nil {
			return out, err
		}
	}
	return out, nil
}

// vkteamsChangeMessage tells the owner that a room was replaced.
func vkteamsChangeMessage(ch docChange) (string, []any) {
	e := html.EscapeString
	if ch.Err != nil {
		return "docs.vkteams.failed", []any{e(ch.Client), e(ch.Err.Error())}
	}
	return "docs.vkteams.renewed", []any{e(ch.Client)}
}

// cmdVKTeams is `reflux vkteams [status [--probe] | create [--no-apply]
// [<client>] | renew [--no-apply] <client> [<n>]]`.
func cmdVKTeams(s Store, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return cmdVKTeamsStatus(s, nil, stdout)
	}
	switch args[0] {
	case "status":
		return cmdVKTeamsStatus(s, args[1:], stdout)
	case "create":
		return cmdVKTeamsCreate(s, args[1:], stdout)
	case "renew":
		return cmdVKTeamsRenew(s, args[1:], stdout)
	}
	return errors.New("usage: reflux vkteams [status [--probe] [<client>] | create [--no-apply] [<client>] | renew [--no-apply] <client> [<n>]]")
}

// vkteamsAge is a room's age for status, "age unknown" without a creation
// time.
func vkteamsAge(rs vkteamsRoomState, now time.Time) string {
	if rs.Created.IsZero() {
		return "age unknown"
	}
	return "age " + durationIn(langEN, now.Sub(rs.Created))
}

// vkteamsLastProbe is the status phrase for the last probe. A network
// failure's retry time (RetryAt) is shown apart, so the probe time stays
// the time of the last probe.
func vkteamsLastProbe(rs vkteamsRoomState) string {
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

// cmdVKTeamsStatus lists the rooms: clients with a VK Teams room (a document
// left in client.json by hand), then the room pool, each with its age and
// last probe; --probe joins each room with a guest now and records the
// answer.
func cmdVKTeamsStatus(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("vkteams status")
	probe := fs.Bool("probe", false, "probe the room links now (a guest join)")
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
		return errors.New("usage: reflux vkteams status [--probe] [<client>]")
	}
	clients, err := s.List()
	if err != nil {
		return err
	}
	st, err := s.loadVKTeamsState()
	if err != nil {
		return err
	}
	pool, err := s.loadVKTeamsRooms()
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
			if !isVKTeams(d) {
				continue
			}
			any = true
			rs := st.Clients[c.Name]
			if rs.URL != d.URL {
				rs = vkteamsRoomState{}
			}
			fmt.Fprintf(stdout, "%s  document %d  %s  %s  last probe: %s\n", c.Name, i+1, d.URL, vkteamsAge(rs, now), vkteamsLastProbe(rs))
			if !*probe {
				continue
			}
			if rs.URL != d.URL {
				rs = vkteamsRoomState{URL: d.URL, Created: now}
			}
			if perr := probeVKTeams(&rs, d.URL, now); perr == nil {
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
			fmt.Fprintf(stdout, "room pool  %s  %s  last probe: %s\n", r.URL, vkteamsAge(*r, now), vkteamsLastProbe(*r))
			if !*probe {
				continue
			}
			if perr := probeVKTeams(r, r.URL, now); perr == nil {
				fmt.Fprintln(stdout, "  probe: alive")
			} else {
				fmt.Fprintf(stdout, "  probe: not usable (%s)\n", r.Reason)
			}
		}
	}
	if !any {
		fmt.Fprintln(stdout, "No vkteams rooms: no client has one and the room pool is empty.")
		return nil
	}
	if *probe {
		if err := s.saveVKTeamsState(st); err != nil {
			return err
		}
		if err := s.saveVKTeamsRooms(pool); err != nil {
			return err
		}
	}
	return nil
}

// cmdVKTeamsCreate creates a room (a guest-created call invite). Without a
// client name the room goes to the room pool (vkteams/rooms.json), never to
// docs-pool.txt: that pool hands documents to any client, and a room is a
// carrier's own. With a name it would be added to a client, which is
// refused until the carrier is in the build (vkteamsCarrierReady).
func cmdVKTeamsCreate(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("vkteams create")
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
		return errors.New("usage: reflux vkteams create [--no-apply] [<client>]")
	}
	var name string
	if len(pos) == 1 {
		name = pos[0]
		c, err := s.Get(name)
		if err != nil {
			return err
		}
		if !vkteamsCarrierReady {
			return errVKTeamsNotReady
		}
		if len(c.Docs()) >= maxDocs {
			return fmt.Errorf("%s has %d documents already, the most a client gets", name, maxDocs)
		}
	}
	cctx, cancel := context.WithTimeout(context.Background(), vkteamsCallTimeout)
	raw, err := vkteamsCreateRoom(cctx)
	cancel()
	if err != nil {
		return fmt.Errorf("create vkteams room: %w", err)
	}
	uri, err := vkteams.NormalizeRoom(raw)
	if err != nil {
		return fmt.Errorf("create vkteams room: %w", err)
	}
	d := Doc{Transport: vkteamsType, URL: uri}
	if name == "" {
		if err := s.Init(); err != nil {
			return err
		}
		if err := s.addVKTeamsRoom(uri, time.Now()); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Created VK Teams room and saved to the room pool (%s): %s\n", s.vkteamsRoomsPath(), uri)
		fmt.Fprintf(stdout, "To give it to a client: reflux docs <client> add %s (or `reflux vkteams create <client>` for a fresh room).\n", uri)
		return nil
	}
	c, err := s.AddDoc(name, d)
	if err != nil {
		return err
	}
	if err := s.recordVKTeamsRoom(name, uri, time.Now()); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: vkteams room added as document %d (priority %d, standby): %s\n", c.Name, len(c.Docs()), docPriority(c.Docs(), len(c.Docs())-1), uri)
	if !*noApply && c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else if err := s.SyncConf(c); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Note: an app that does not know the vkteams type yet rejects the whole link and ConfigOffer — give a room only to a client whose app supports it (update the app first).")
	fmt.Fprintf(stdout, "An app that supports the type picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// cmdVKTeamsRenew replaces a client's room with a fresh one at the same place
// (order and priority stay, the old link never reaches the pool). It is
// refused until the carrier is in the build (vkteamsCarrierReady), like the
// named create. A client with a single document is refused: the app would
// lose its only link and never hear of the new room.
func cmdVKTeamsRenew(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("vkteams renew")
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
		return errors.New("usage: reflux vkteams renew [--no-apply] <client> [<n>]")
	}
	if !vkteamsCarrierReady {
		return errVKTeamsNotReady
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
			return fmt.Errorf("vkteams renew: %q is not a document number", pos[1])
		}
		idx = n - 1
		if idx < 0 || idx >= len(c.Docs()) || !isVKTeams(c.Docs()[idx]) {
			return fmt.Errorf("%s: document %s is not a vkteams room", name, pos[1])
		}
	} else {
		idx = vkteamsDocIndex(c)
		if idx < 0 {
			return fmt.Errorf("%s has no vkteams room: reflux vkteams create %s", name, name)
		}
	}
	if len(c.Docs()) == 1 {
		return fmt.Errorf("%s has only this document: give it another first, or revoke the client", name)
	}
	cctx, cancel := context.WithTimeout(context.Background(), vkteamsCallTimeout)
	raw, err := vkteamsCreateRoom(cctx)
	cancel()
	if err != nil {
		return fmt.Errorf("create vkteams room: %w", err)
	}
	uri, err := vkteams.NormalizeRoom(raw)
	if err != nil {
		return fmt.Errorf("create vkteams room: %w", err)
	}
	c.replaceVKTeamsDoc(idx, uri)
	if err := s.Save(c); err != nil {
		return err
	}
	if err := s.recordVKTeamsRoom(name, uri, time.Now()); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: new vkteams room as document %d (priority %d): %s\n", c.Name, idx+1, docPriority(c.Docs(), idx), uri)
	if !*noApply && c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else if err := s.SyncConf(c); err != nil {
		return err
	}
	fmt.Fprintln(stdout, "Note: an app that does not know the vkteams type yet rejects the whole link and ConfigOffer — give a room only to a client whose app supports it (update the app first).")
	fmt.Fprintf(stdout, "An app that supports the type picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// vkteams reports the clients with a VK Teams room, a room link whose last
// probe failed, a failed replacement, and a room an online client does not
// use for vkteamsSilentAfter hours (an app that does not know the carrier,
// or a dead room). The last check is gated by vkteamsCarrierReady: without
// the carrier in this build there is never traffic over a room, so it would
// fire for every online client with one. A client whose session never came
// up is told apart and stays silent.
func (d *doctor) vkteams(s Store) {
	clients, err := s.List()
	if err != nil {
		return
	}
	var with []Client
	for _, c := range clients {
		if vkteamsDocIndex(c) >= 0 {
			with = append(with, c)
		}
	}
	if len(with) == 0 {
		d.ok("vkteams", "clients.vkteams.none")
		return
	}
	d.ok("vkteams", "clients.vkteams", len(with))
	st, err := s.loadVKTeamsState()
	if err != nil {
		return
	}
	now := time.Now()
	for _, c := range with {
		rs := st.Clients[c.Name]
		if rs.URL == "" || rs.URL != c.Docs()[vkteamsDocIndex(c)].URL {
			continue
		}
		switch {
		case rs.RenewErr != "":
			d.warn("vkteams:"+c.Name, "clients.vkteams.renewfailed", c.Name, rs.RenewErr)
		case !rs.Checked.IsZero() && !rs.Alive && rs.Reason == vkteams.ReasonLinkUnknown:
			d.warn("vkteams:"+c.Name, "clients.vkteams.dead", c.Name, c.Name)
		case !rs.Checked.IsZero() && !rs.Alive && rs.Reason != "" && rs.Reason != vkteamsReasonNetwork:
			d.warn("vkteams:"+c.Name, "clients.vkteams.refused", c.Name, rs.Reason)
		case vkteamsCarrierReady && !rs.ColdSince.IsZero() && now.Sub(rs.ColdSince) >= vkteamsSilentAfter:
			d.warn("vkteams-usage:"+c.Name, "clients.vkteams.cold", c.Name, durationPhrase(now.Sub(rs.ColdSince)), c.Name)
		case !rs.Online:
			d.silent(levelOK, "vkteams-usage:"+c.Name, "clients.vkteams.offline", c.Name)
		}
	}
}
