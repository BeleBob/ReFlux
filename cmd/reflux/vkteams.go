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

	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
)

// VK Teams rooms (the vkteams carrier's API stage). A room is a guest-created
// call invite (https://calls.myteam.mail.ru/join/<hash>): creating one needs
// no account, cookies or VK login, and both ends join it as guests.
//
//	reflux/vkteams/state.json  per-client room state (probe, cold tracking)
//
// The carrier itself is not enabled in this core build yet, so the room sits
// in standby (priority 50) until the 72 h room-lifetime test and the phone
// measurement pass.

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

func isVKTeams(d Doc) bool { return d.Transport == vkteamsType }

// normalizeDoc puts a vkteams room link into its canonical join form; other
// documents pass through unchanged.
func normalizeDoc(d Doc) (Doc, error) {
	if d.Transport != vkteamsType {
		return d, nil
	}
	u, err := vkteams.NormalizeRoom(d.URL)
	if err != nil {
		return d, err
	}
	d.URL = u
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

// vkteamsRoomState is what the check remembers about a client's room: when
// it was made, the last probe, the last view of the client and since when an
// online client's room carries nothing. It holds the room link (like
// docs-state.json holds document links).
type vkteamsRoomState struct {
	URL       string    `json:"url,omitempty"`
	Created   time.Time `json:"created,omitzero"`
	Checked   time.Time `json:"checked,omitzero"`
	Alive     bool      `json:"alive,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	Online    bool      `json:"online,omitempty"`
	Live      bool      `json:"live,omitempty"`
	ColdSince time.Time `json:"cold_since,omitzero"`
	RenewErr  string    `json:"renew_error,omitempty"`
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

// renewVKTeams replaces one client's room per round: a link that is gone
// (link_unknown) at any hour, or a live room at the end of its rotation
// period during the quiet hour. A client with a single document is not
// moved: the app would lose the only link and never hear of the new one, so
// doctor warns instead. Every round it also notes whether an online client
// is heard over the room (doctor warns when that lasts vkteamsSilentAfter),
// telling a client whose session never came up apart from one that is
// online but not using the room.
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
		// live room from a gone link. A network failure is retried in an
		// hour rather than in six.
		if rs.Checked.IsZero() || now.Sub(rs.Checked) >= vkteamsProbeEvery {
			pctx, cancel := context.WithTimeout(context.Background(), vkteamsCallTimeout)
			perr := vkteamsProbeRoom(pctx, doc.URL)
			cancel()
			rs.Checked = now
			rs.RenewErr = ""
			if perr == nil {
				rs.Alive, rs.Reason = true, ""
			} else {
				rs.Alive, rs.Reason = false, vkteamsErrReason(perr)
				if rs.Reason == vkteamsReasonNetwork {
					rs.Checked = now.Add(time.Hour - vkteamsProbeEvery)
				}
			}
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
		// One room per round: creating is several HTTP calls and the node
		// restarts when the document changes.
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
		break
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

// cmdVKTeamsStatus lists the clients with a VK Teams room, their age and the
// last probe; --probe joins each room with a guest now and records the answer.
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
			age := "age unknown"
			if !rs.Created.IsZero() {
				age = "age " + durationIn(langEN, time.Since(rs.Created))
			}
			last := "never probed"
			if !rs.Checked.IsZero() {
				state := "alive"
				if !rs.Alive {
					state = "not usable: " + rs.Reason
				}
				last = fmt.Sprintf("%s (%s)", state, rs.Checked.Local().Format("02.01 15:04"))
			}
			fmt.Fprintf(stdout, "%s  document %d  %s  %s  last probe: %s\n", c.Name, i+1, d.URL, age, last)
			if !*probe {
				continue
			}
			pctx, cancel := context.WithTimeout(context.Background(), vkteamsCallTimeout)
			perr := vkteamsProbeRoom(pctx, d.URL)
			cancel()
			now := time.Now()
			if rs.URL != d.URL {
				rs = vkteamsRoomState{URL: d.URL, Created: now}
			}
			rs.Checked = now
			rs.RenewErr = ""
			if perr == nil {
				rs.Alive, rs.Reason = true, ""
				fmt.Fprintln(stdout, "  probe: alive")
			} else {
				rs.Alive, rs.Reason = false, vkteamsErrReason(perr)
				fmt.Fprintf(stdout, "  probe: not usable (%s)\n", rs.Reason)
			}
			st.Clients[c.Name] = rs
		}
	}
	if !any {
		fmt.Fprintln(stdout, "Clients with vkteams: none.")
		return nil
	}
	if *probe {
		if err := s.saveVKTeamsState(st); err != nil {
			return err
		}
	}
	return nil
}

// cmdVKTeamsCreate creates a room (a guest-created call invite) and adds it
// to a client or, without a name, to the documents pool.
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
		if _, err := s.addToPool([]Doc{d}); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Created VK Teams room and added to %s: %s\n", s.poolPath(), uri)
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
	fmt.Fprintln(stdout, "Note: the vkteams carrier is not enabled in this core build yet (rooms and CLI only). An app that does not know the type yet rejects the whole link, and with it ConfigOffer, until it is updated — add the room only to a client whose app supports it.")
	if !*noApply && c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else if err := s.SyncConf(c); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "The app picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// cmdVKTeamsRenew replaces a client's room with a fresh one at the same place
// (order and priority stay, the old link never reaches the pool). A client
// with a single document is refused: the app would lose its only link and
// never hear of the new room.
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
	fmt.Fprintln(stdout, "Note: the vkteams carrier is not enabled in this core build yet (rooms and CLI only); an app without support for the type rejects the whole link and ConfigOffer.")
	if !*noApply && c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else if err := s.SyncConf(c); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "The app picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// vkteams reports the clients with a VK Teams room, a room link whose last
// probe failed, a failed replacement, and a room an online client does not
// use for vkteamsSilentAfter hours (an app newer than the carrier, or a dead
// room). A client whose session never came up is told apart and stays
// silent.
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
		case !rs.ColdSince.IsZero() && now.Sub(rs.ColdSince) >= vkteamsSilentAfter:
			d.warn("vkteams-usage:"+c.Name, "clients.vkteams.cold", c.Name, durationPhrase(now.Sub(rs.ColdSince)), c.Name)
		case !rs.Online:
			d.silent(levelOK, "vkteams-usage:"+c.Name, "clients.vkteams.offline", c.Name)
		}
	}
}
