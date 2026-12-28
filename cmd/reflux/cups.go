package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/cmd/reflux/internal/telegram"
	"github.com/p1neappleXpress/OpenFlux/transport/cupsonline"
)

// cups.online rooms. Next to its mail.ru documents a client gets a list of
// cups.online rooms: a Doc of type cupsonline whose URL is the packed list.
// The egress makes the rooms (reflux-egress create-rooms), from the address
// the nodes come from; the node joins them and the link carries the list.
// Rooms carry many times what a mail.ru document does, so they get the
// higher priority (docPriority) and the documents stand by: when the rooms
// fail, the channel goes on over mail.ru, which also brings the app the
// new rooms (the node's ConfigOffer).
//
// The document check (doccheck.go) looks at the rooms too: a list with a
// room gone gets new rooms in its place, never pool documents, and every
// active client without rooms gets them, one client per check (cups.online
// refuses rooms made too fast), unless cups.json turns rooms off or the
// owner took a client's rooms away (Client.NoCups). When cups.online makes
// no rooms, it is asked again after cupsRetry and the doctor says so.
//
// Since November 2026 cups.online lets only a room's creator in, so a list
// carries the session that made its rooms, and the node and the app both
// enter with it. The session expires two weeks after it was made; a list
// gets new rooms cupsRenewBefore that, while it still works and can bring
// the app the new ones itself (renewCups). A list without a session is of
// no use any more and is replaced the same way.

const (
	cupsType = "cupsonline"
	// cupsRooms is how many rooms a channel gets: each room is a lane of
	// its own, and 8 carried no more than 4 (measured 2026-10-17).
	cupsRooms = 4
	// cupsPriority is the rooms' priority, docsPriority the documents'
	// next to them; without rooms the documents keep 100.
	cupsPriority = 100
	docsPriority = 50
	cupsRetry    = time.Hour
	// cupsRenewBefore: rooms whose session expires sooner get new ones.
	cupsRenewBefore = 3 * 24 * time.Hour
	// cupsQuickDeath: a set of rooms gone sooner than this after it was
	// made died for a reason of its own, not because the client stopped
	// using it (2026-12-08: a fresh set was gone in two minutes, with
	// nobody in it).
	cupsQuickDeath = 20 * time.Minute
	// cupsQuickLimit: this many such sets in a row, each lost while the
	// client was heard in the rooms, stop the making for cupsPause:
	// cups.online deletes the fresh rooms anyway, and asking again right
	// away is what it takes for spam.
	cupsQuickLimit = 2
	cupsPause      = 6 * time.Hour
	// cupsIdleRetry: new rooms wait this long after a set died unused
	// while the client was online on other carriers; making them every
	// check would only churn rooms cups.online clears.
	cupsIdleRetry = time.Hour
	// cupsOnlineFor: how recently a client must have been seen to count
	// as online. The bot reads its node's status every minute, and
	// seen.json is written at most once a minute, so other readers of the
	// file may be a little behind.
	cupsOnlineFor = 3 * time.Minute
)

func isCups(d Doc) bool { return d.Transport == cupsType }

// cupsIndex is the position of c's rooms among its documents, -1 if none.
func (c Client) cupsIndex() int {
	for i, d := range c.Docs() {
		if isCups(d) {
			return i
		}
	}
	return -1
}

// roomCount is how many rooms a list holds, 0 when it is not one.
func roomCount(list string) int {
	l, err := cupsonline.ParseRoomList(list)
	if err != nil {
		return 0
	}
	return l.Rooms
}

// cupsRenewal says why rooms that are all there still need new ones: their
// session expires soon, they have none, or they are in the old format. ""
// when they don't.
func cupsRenewal(d Doc, now time.Time) string {
	l, err := cupsonline.ParseRoomList(d.URL)
	switch {
	case err != nil:
		return ""
	case l.Until.IsZero():
		return "the rooms have no session, and cups.online lets only their creator in"
	case l.Version < 5:
		return "the rooms are in the old format, whose calls cups.online deletes over its cursor limits"
	case l.Until.Sub(now) < cupsRenewBefore:
		return "the rooms' session expires " + l.Until.Local().Format("02.01 15:04")
	}
	return ""
}

// cupsSettings is cups.json; without it rooms are on.
type cupsSettings struct {
	Off bool `json:"off,omitempty"`
}

func (s Store) cupsSettingsPath() string { return filepath.Join(s.Root, "cups.json") }

func (s Store) cupsOff() bool {
	var cs cupsSettings
	b, err := os.ReadFile(s.cupsSettingsPath())
	if err != nil {
		return false
	}
	return json.Unmarshal(b, &cs) == nil && cs.Off
}

func (s Store) setCupsOff(off bool) error {
	return writeJSON(s.cupsSettingsPath(), cupsSettings{Off: off})
}

// clientOnline reports whether the client was connected within cupsOnlineFor
// of now on any carrier; whether it used its cups.online rooms is
// cupsUsedSince.
func (s Store) clientOnline(name string, now time.Time) bool {
	seen := s.lastSeen()[name]
	return !seen.IsZero() && now.Sub(seen) <= cupsOnlineFor
}

// cupsState is how making rooms went (docs-state.json).
type cupsState struct {
	Error  string    `json:"error,omitempty"` // the last failure; "" once rooms were made
	Since  time.Time `json:"since,omitzero"`  // failing since
	Failed time.Time `json:"failed,omitzero"` // the last failure
	Made   time.Time `json:"made,omitzero"`   // the last rooms made
	// Quick counts the sets gone within cupsQuickDeath of being made
	// while the client was heard in the rooms; Paused keeps the making off
	// until it (cupsQuickLimit of them in a row means cups.online deletes
	// the rooms, not the client).
	Quick  int       `json:"quick,omitempty"`
	Paused time.Time `json:"paused,omitzero"`
	// Unused is when rooms were found gone unused: no client was online,
	// or it was online on other carriers without entering the rooms
	// (cups.online clears rooms nobody is in, every morning around 05:00
	// UTC). Such a death is not a quick one, and the automatic making
	// waits until a client is seen online after it, and after a death
	// while online on other carriers until IdleUntil.
	Unused    time.Time `json:"unused,omitzero"`
	IdleUntil time.Time `json:"idle_until,omitzero"`
}

var (
	errCupsWait = errors.New("cups.online made no rooms a while ago; asked again after an hour")
	// errCupsPaused: fresh sets kept dying, so no rooms are made for a
	// while; the channel goes on over the documents.
	errCupsPaused = errors.New("cups.online deletes fresh rooms; no new ones for a while")
	// errCupsIdle: the rooms went unused, so no new ones are made until a
	// client connects (or, if it was online on other carriers, after
	// cupsIdleRetry); the channel goes on over the documents.
	errCupsIdle = errors.New("the rooms went unused; new ones come later")
	// errCupsNoSession: an egress image from before session lists made
	// rooms that nobody but it can enter.
	errCupsNoSession = errors.New("the egress made rooms without their session; update the images (reflux update)")
	// errCupsOldFormat: an egress image from before the v5 list makes rooms
	// whose calls go over cups.online's cursor limits (128 cursors, coordinates
	// up to 65535), so the server deletes them.
	errCupsOldFormat = errors.New("the egress made rooms in the old format; update the images (reflux update)")
)

// createRoomsInEgress has the egress make n rooms.
func (s Store) createRoomsInEgress(n int) (string, int, error) {
	var out strings.Builder
	if err := runDockerIn(strings.NewReader(""), &out, "exec", "reflux-egress", "reflux-egress", "create-rooms", strconv.Itoa(n)); err != nil {
		return "", 0, fmt.Errorf("the egress could not make rooms: %w", err)
	}
	var r struct {
		List  string `json:"list"`
		Rooms int    `json:"rooms"`
		Error string `json:"error"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out.String())), &r); err != nil {
		return "", 0, fmt.Errorf("the egress's answer: %w", err)
	}
	switch {
	case r.Error != "":
		return "", 0, errors.New(r.Error)
	case r.Rooms == 0 || validURL(r.List) != nil:
		return "", 0, errors.New("the egress made no usable room list")
	}
	if l, err := cupsonline.ParseRoomList(r.List); err != nil || l.Until.IsZero() {
		return "", 0, errCupsNoSession
	} else if l.Version < 5 {
		return "", 0, errCupsOldFormat
	}
	return r.List, r.Rooms, nil
}

// makeRooms makes a channel's rooms, unless cups.online refused less than
// cupsRetry ago, or fresh ones kept dying and the pause holds (force asks
// anyway: the owner asked by hand); st records how it went.
func (s Store) makeRooms(st *docsState, now time.Time, force bool) (Doc, error) {
	if !force && st.Cups.Paused.After(now) {
		return Doc{}, errCupsPaused
	}
	if !force && st.Cups.Error != "" && now.Sub(st.Cups.Failed) < cupsRetry {
		return Doc{}, errCupsWait
	}
	list, _, err := s.createRoomsInEgress(cupsRooms)
	if err != nil {
		if st.Cups.Error == "" {
			st.Cups.Since = now
		}
		st.Cups.Error, st.Cups.Failed = err.Error(), now
		return Doc{}, err
	}
	quick := st.Cups.Quick // a fresh set does not clear the run of quick deaths
	st.Cups = cupsState{Made: now, Quick: quick}
	return Doc{Transport: cupsType, URL: list}, nil
}

// addCups gives a client rooms, after its documents.
func (s Store) addCups(name string, d Doc) (Client, error) {
	c, err := s.Get(name)
	if err != nil {
		return Client{}, err
	}
	switch {
	case c.cupsIndex() >= 0:
		return Client{}, fmt.Errorf("%s has cups.online rooms already", name)
	case len(c.Docs()) >= maxDocs:
		return Client{}, fmt.Errorf("%s has %d documents already, the most a client gets", name, maxDocs)
	}
	if err := validURL(d.URL); err != nil {
		return Client{}, err
	}
	c.Backups = append(c.Backups, d)
	c.NoCups = false
	return c, s.Save(c)
}

// ensureCups gives rooms to the first active client that should have them
// and has none: one per check. Failures go to st, not to the changes: the
// doctor tells the owner while cups.online makes no rooms.
func (s Store) ensureCups(st *docsState, now time.Time) ([]docChange, error) {
	if s.cupsOff() {
		return nil, nil
	}
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	for _, c := range clients {
		if !c.Active(now) || c.NoCups || c.cupsIndex() >= 0 || len(c.Docs()) >= maxDocs {
			continue
		}
		// A fresh set went unused and the client has not been seen online
		// since, or it died unused while the client was online on other
		// carriers and the retry time has not come: new rooms would only
		// be cleared unused again (cups.online does that with rooms nobody
		// is in), so wait.
		if !st.Cups.Unused.IsZero() && !s.clientOnline(c.Name, now) {
			continue
		}
		if st.Cups.IdleUntil.After(now) {
			continue
		}
		d, err := s.makeRooms(st, now, false)
		if err != nil {
			return nil, nil
		}
		_, err = s.addCups(c.Name, d)
		return []docChange{{Cups: true, Client: c.Name, New: &d, Err: err}}, nil
	}
	return nil, nil
}

// replaceCups gives a client new rooms in place of a list with gone rooms.
// When cups.online makes none, the old list goes (the channel stays on
// mail.ru) and a later check brings new ones. changed: client.json changed.
func (s Store) replaceCups(name string, dead Doc, st *docsState, now time.Time) (fresh *Doc, changed bool, err error) {
	c, err := s.Get(name)
	if err != nil {
		return nil, false, err
	}
	i := -1
	for j, d := range c.Docs() {
		if d.URL == dead.URL {
			i = j
		}
	}
	if i < 0 {
		return nil, false, errors.New("the rooms are no longer the client's")
	}
	// A set that is gone right after it was made died for a reason of its
	// own. Only a set the client was heard in while it lived was in use:
	// count that death, and when such sets keep dying stop asking
	// cups.online for more for a while instead of churning them. A set
	// gone without the client ever entering the rooms (online over
	// mail.ru or Telemost is not enough) or while it was offline went
	// unused: it is not a quick death and no pause.
	used := s.cupsUsedSince(name, st.Cups.Made)
	if !st.Cups.Made.IsZero() && now.Sub(st.Cups.Made) < cupsQuickDeath {
		if used {
			st.Cups.Quick++
			if st.Cups.Quick >= cupsQuickLimit {
				st.Cups.Paused = now.Add(cupsPause)
			}
		}
	} else {
		st.Cups.Quick = 0
	}
	// Rooms the client never used (or that went while it was offline) are
	// dropped: new ones would go the same way. Wait until the client is
	// online, and after an online-but-unused death retry only after
	// cupsIdleRetry (an active pause still runs its course through
	// makeRooms below).
	online := s.clientOnline(name, now)
	if !st.Cups.Paused.After(now) && (!used || !online) {
		st.Cups.Unused = now
		if !used && online {
			st.Cups.IdleUntil = now.Add(cupsIdleRetry)
		}
		if len(c.Docs()) == 1 {
			return nil, false, errCupsIdle
		}
		if _, rerr := s.RemoveDoc(name, i); rerr != nil {
			return nil, false, rerr
		}
		return nil, true, errCupsIdle
	}
	d, err := s.makeRooms(st, now, false)
	if err != nil {
		if len(c.Docs()) == 1 {
			return nil, false, err
		}
		if _, rerr := s.RemoveDoc(name, i); rerr != nil {
			return nil, false, rerr
		}
		return nil, true, err
	}
	c.setDoc(i, d)
	return &d, true, s.Save(c)
}

// setDoc puts d in place of c's document i.
func (c *Client) setDoc(i int, d Doc) {
	if i == 0 {
		c.URL = d.URL
	} else {
		c.Backups[i-1] = d
	}
}

// renewCups gives new rooms to the first active client whose rooms need
// them before any is gone (cupsRenewal), one client per check. Unlike gone
// rooms, the old list stays when cups.online makes none: it still works.
func (s Store) renewCups(st *docsState, now time.Time) ([]docChange, error) {
	if s.cupsOff() {
		return nil, nil
	}
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	for _, c := range clients {
		i := c.cupsIndex()
		if i < 0 || !c.Active(now) {
			continue
		}
		// Same as ensureCups: after rooms died unused, wait for the client
		// instead of making fresh ones nobody is in, and after a death
		// while online on other carriers wait for cupsIdleRetry.
		if !st.Cups.Unused.IsZero() && !s.clientOnline(c.Name, now) {
			continue
		}
		if st.Cups.IdleUntil.After(now) {
			continue
		}
		old := c.Docs()[i]
		why := cupsRenewal(old, now)
		if why == "" {
			continue
		}
		d, err := s.makeRooms(st, now, false)
		if err != nil {
			return nil, nil // the doctor tells; asked again after cupsRetry
		}
		c.setDoc(i, d)
		return []docChange{{Cups: true, Doc: old, Reason: why, Client: c.Name, New: &d, Err: s.Save(c)}}, nil
	}
	return nil, nil
}

// ---- the owner's side ----

// cupsChangeMessage tells the owner what happened to a client's rooms.
func cupsChangeMessage(ch docChange) (string, []any) {
	e := html.EscapeString
	switch {
	case ch.Doc.URL == "" && ch.Err != nil:
		return "docs.cups.failed", []any{e(ch.Client), e(ch.Err.Error())}
	case ch.Doc.URL == "":
		return "docs.cups.added", []any{e(ch.Client), roomCount(ch.New.URL)}
	case ch.New == nil && errors.Is(ch.Err, errCupsIdle):
		return "docs.cups.idle", []any{e(ch.Client), e(ch.Reason)}
	case ch.New == nil && ch.Err != nil:
		return "docs.cups.dropped", []any{e(ch.Client), e(ch.Reason), e(ch.Err.Error())}
	}
	return "docs.cups.replaced", []any{e(ch.Client), e(ch.Reason)}
}

// cups is the doctor's line about making rooms.
func (d *doctor) cups(s Store) {
	st, err := s.loadDocsState()
	if err != nil || s.cupsOff() {
		return
	}
	if now := time.Now(); st.Cups.Paused.After(now) {
		d.warn("cups", "cups.paused", st.Cups.Quick, st.Cups.Paused.Local().Format("02.01 15:04"))
		return
	}
	if st.Cups.Error == "" {
		return
	}
	d.warn("cups", "cups.failing", st.Cups.Since.Local().Format("02.01 15:04"), st.Cups.Error)
}

// cupsLines adds the rooms' switch to the owner bot's settings.
func (b *bot) cupsLines(t *strings.Builder, kb keyboard) keyboard {
	state, button := "ui.cups.on", "b.cups.off"
	if b.s.cupsOff() {
		state, button = "ui.cups.off", "b.cups.on"
	}
	t.WriteString("\n" + b.tr(state) + "\n")
	return append(kb, []telegram.Button{b.btn(button, "cupsw")})
}

// toggleCups is the settings button.
func (b *bot) toggleCups() screen {
	if err := b.s.setCupsOff(!b.s.cupsOff()); err != nil {
		return b.failed(err, b.btn("b.home", "home"))
	}
	return b.settingsScreen()
}

// giveCups is the documents screen's button: rooms for this client now.
func (b *bot) giveCups(name string) screen {
	return b.changeDocs(name, func() (string, error) {
		c, err := cupsNow(b.s, name, time.Now())
		if err != nil {
			return "", err
		}
		return b.tr("ui.docs.cups", roomCount(c.Docs()[c.cupsIndex()].URL)), nil
	})
}

// cupsNow makes rooms for a client at once, whatever the last failure
// was. The caller holds the store lock.
func cupsNow(s Store, name string, now time.Time) (Client, error) {
	st, err := s.loadDocsState()
	if err != nil {
		return Client{}, err
	}
	c, err := s.Get(name)
	if err != nil {
		return Client{}, err
	}
	var d Doc
	if i := c.cupsIndex(); i >= 0 {
		if d, err = s.makeRooms(&st, now, true); err == nil {
			if i == 0 {
				c.URL = d.URL
			} else {
				c.Backups[i-1] = d
			}
			c.NoCups = false
			err = s.Save(c)
		}
	} else if d, err = s.makeRooms(&st, now, true); err == nil {
		c, err = s.addCups(name, d)
	}
	if serr := s.saveDocsState(st); err == nil {
		err = serr
	}
	return c, err
}

// cmdCups is `reflux cups [on | off | add <name> | remove <name>]`.
func cmdCups(s Store, args []string, stdout io.Writer) error {
	usage := errors.New("cups: reflux cups [on | off | add <name> | remove <name>]")
	switch {
	case len(args) == 0:
		return printCups(s, stdout)
	case len(args) == 1 && (args[0] == "on" || args[0] == "off"):
		if err := s.setCupsOff(args[0] == "off"); err != nil {
			return err
		}
		if args[0] == "off" {
			fmt.Fprintln(stdout, "cups.online rooms: off. Clients keep the rooms they have (reflux cups remove <name>); new ones get none.")
		} else {
			fmt.Fprintln(stdout, "cups.online rooms: on. Active clients without rooms get them at the document checks, one per check (every 15 minutes).")
		}
		return nil
	case len(args) == 2 && (args[0] == "add" || args[0] == "remove"):
	default:
		return usage
	}
	name := args[1]
	var c Client
	var err error
	if args[0] == "add" {
		if c, err = cupsNow(s, name, time.Now()); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: %d cups.online rooms (the existing ones replaced, if any).\n", name, roomCount(c.Docs()[c.cupsIndex()].URL))
	} else {
		if c, err = s.Get(name); err != nil {
			return err
		}
		i := c.cupsIndex()
		if i < 0 {
			return fmt.Errorf("%s has no cups.online rooms", name)
		}
		if c, err = s.TakeDoc(name, i); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: cups.online rooms removed; it gets none until reflux cups add %s.\n", name, name)
	}
	if c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	}
	fmt.Fprintln(stdout, "The app picks the change up over the channel by itself (the node's ConfigOffer).")
	return nil
}

func printCups(s Store, stdout io.Writer) error {
	clients, err := s.List()
	if err != nil {
		return err
	}
	state := "on"
	if s.cupsOff() {
		state = "off"
	}
	fmt.Fprintf(stdout, "cups.online rooms: %s (%d per client, priority %d; mail.ru documents %d next to them)\n", state, cupsRooms, cupsPriority, docsPriority)
	if st, err := s.loadDocsState(); err == nil && st.Cups.Error != "" {
		fmt.Fprintf(stdout, "cups.online makes no rooms since %s: %s\n", st.Cups.Since.Local().Format("02.01 15:04"), st.Cups.Error)
	}
	for _, c := range clients {
		what := "no rooms"
		switch i := c.cupsIndex(); {
		case i >= 0:
			what = fmt.Sprintf("%d rooms", roomCount(c.Docs()[i].URL))
		case c.NoCups:
			what = "no rooms (taken away: reflux cups add " + c.Name + ")"
		}
		fmt.Fprintf(stdout, "  %-16s %s\n", c.Name, what)
	}
	return nil
}
