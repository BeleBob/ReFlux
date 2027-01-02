package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport/ipc"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
)

const (
	vkRoom  = "https://calls.myteam.mail.ru/join/AbCdEfGhIjKlMnOpQrStUv"
	vkRoom2 = "https://calls.myteam.mail.ru/join/ZyXwVuTsRqPoNmLkJiHgFe"
	vkRoom3 = "https://calls.myteam.mail.ru/join/AnotherRoomHash0123456789"
	vkRoom4 = "https://calls.myteam.mail.ru/join/FourthRoomHash0123456789"
)

// withVKTeams replaces the two room network calls for a test.
func withVKTeams(t *testing.T, create func(context.Context) (string, error), probe func(context.Context, string) error) {
	t.Helper()
	oldCreate, oldProbe := vkteamsCreateRoom, vkteamsProbeRoom
	if create != nil {
		vkteamsCreateRoom = create
	}
	if probe != nil {
		vkteamsProbeRoom = probe
	}
	t.Cleanup(func() { vkteamsCreateRoom, vkteamsProbeRoom = oldCreate, oldProbe })
}

// withVKTeamsReady keeps this build's vkteams carrier enabled for the test
// (the default; restored after it). Its opposite turns the gate off to
// exercise the guards of a build without the carrier.
func withVKTeamsReady(t *testing.T) {
	t.Helper()
	old := vkteamsCarrierReady
	vkteamsCarrierReady = true
	t.Cleanup(func() { vkteamsCarrierReady = old })
}

// withoutVKTeamsReady turns the carrier gate off for a test that exercises
// what a build without the vkteams carrier does.
func withoutVKTeamsReady(t *testing.T) {
	t.Helper()
	old := vkteamsCarrierReady
	vkteamsCarrierReady = false
	t.Cleanup(func() { vkteamsCarrierReady = old })
}

func createReturning(url string) func(context.Context) (string, error) {
	return func(context.Context) (string, error) { return url, nil }
}

func TestVKTeamsNotReadyRefusesClients(t *testing.T) {
	withoutVKTeamsReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	calls := 0
	withVKTeams(t,
		func(context.Context) (string, error) { calls++; return vkRoom, nil },
		func(context.Context, string) error { calls++; return nil })
	var out strings.Builder

	// Without the carrier in the build, giving a room to a client is refused
	// before any room is made.
	if err := run([]string{"vkteams", "create", "phone"}, nil, &out); !errors.Is(err, errVKTeamsNotReady) {
		t.Fatalf("vkteams create phone = %v, want errVKTeamsNotReady", err)
	}
	if !strings.Contains(errVKTeamsNotReady.Error(), "not available in this build") {
		t.Errorf("refusal does not say the carrier is missing: %q", errVKTeamsNotReady)
	}
	if calls != 0 {
		t.Errorf("create called the room API %d time(s) though refused", calls)
	}
	if err := run([]string{"vkteams", "renew", "phone"}, nil, &out); !errors.Is(err, errVKTeamsNotReady) {
		t.Fatalf("vkteams renew = %v, want errVKTeamsNotReady", err)
	}
	if calls != 0 {
		t.Errorf("renew called the room API %d time(s) though refused", calls)
	}
	if err := run([]string{"docs", "phone", "add", vkRoom}, nil, &out); !errors.Is(err, errVKTeamsNotReady) {
		t.Errorf("docs add vkteams = %v, want errVKTeamsNotReady", err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); !errors.Is(err, errVKTeamsNotReady) {
		t.Errorf("AddDoc(vkteams) = %v, want errVKTeamsNotReady", err)
	}
	if _, err := s.Add("tablet", "vkteams", vkRoom2); !errors.Is(err, errVKTeamsNotReady) {
		t.Errorf("Add(vkteams) = %v, want errVKTeamsNotReady", err)
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Docs()) != 1 {
		t.Errorf("client docs changed: %+v", c.Docs())
	}
}

func TestVKTeamsCreateAndDocs(t *testing.T) {
	// The carrier is in this build by default: no test gate needed.
	if !vkteamsCarrierReady {
		t.Fatal("vkteamsCarrierReady is false in this build")
	}
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	withVKTeams(t, createReturning(vkRoom), nil)

	var out strings.Builder
	if err := run([]string{"vkteams", "create", "phone"}, nil, &out); err != nil {
		t.Fatalf("vkteams create: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "vkteams room added as document 2 (priority 50, standby)") ||
		!strings.Contains(out.String(), vkRoom) || !strings.Contains(out.String(), "does not know the vkteams type") {
		t.Errorf("unexpected create output:\n%s", out.String())
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	docs := c.Docs()
	if len(docs) != 2 || docs[1] != (Doc{Transport: "vkteams", URL: vkRoom}) {
		t.Fatalf("client docs = %+v", docs)
	}
	conf := nodeConf(c)
	if !strings.Contains(conf, "[Transport \"vkteams\"]\nType = vkteams\nPriority = 50\nURL = "+vkRoom+"\n") {
		t.Errorf("nodeConf lacks the vkteams section:\n%s", conf)
	}
	if !strings.Contains(conf, "[Transport \"mailru\"]\nType = mailru\nPriority = 100\nURL = "+testURL+"\n") {
		t.Errorf("vkteams in standby must not push mailru to 50:\n%s", conf)
	}
	state, err := s.loadVKTeamsState()
	if err != nil {
		t.Fatal(err)
	}
	rs := state.Clients["phone"]
	if rs.URL != vkRoom || rs.Created.IsZero() {
		t.Errorf("state = %+v, want the room recorded as created", rs)
	}
	st, err := os.Stat(s.vkteamsStatePath())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("state.json mode = %o, want 0600", st.Mode().Perm())
	}
	// The room rides a share link as a standby carrier.
	key, err := s.Key("phone")
	if err != nil {
		t.Fatal(err)
	}
	cfg := shareConfig(c, key)
	if len(cfg.Transports) != 2 || !cfg.Negotiate {
		t.Fatalf("shareConfig = %+v", cfg)
	}
	if tr := cfg.Transports[1]; tr.Type != "vkteams" || tr.URL != vkRoom || tr.Priority != 50 {
		t.Errorf("vkteams transport in shareConfig = %+v", tr)
	}
	link, err := share.MakeLink(cfg)
	if err != nil {
		t.Fatalf("MakeLink: %v", err)
	}
	if parsed, err := share.Decode(link); err != nil || len(parsed.Transports) != 2 || parsed.Transports[1].Type != "vkteams" {
		t.Errorf("decoded link = %+v, err %v", parsed, err)
	}
	// The ConfigOffer the node hands its app carries the room too: create
	// ran apply -> render -> writeOffer.
	var off offer
	if raw, err := os.ReadFile(s.offerPath("phone")); err != nil {
		t.Fatalf("offer file: %v", err)
	} else if err := json.Unmarshal(raw, &off); err != nil {
		t.Fatalf("offer file json: %v", err)
	}
	offerLink := strings.Replace(off.Link, refluxPrefix, share.Prefix, 1)
	if parsed, err := share.Decode(offerLink); err != nil {
		t.Fatalf("offer link: %v", err)
	} else if len(parsed.Transports) != 2 || parsed.Transports[1].Type != "vkteams" || parsed.Transports[1].URL != vkRoom {
		t.Errorf("offer link transports = %+v, want the room as the second carrier", parsed.Transports)
	}
}

func TestVKTeamsRoomsStayOutOfDocsPool(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	// A room line someone put into docs-pool.txt by hand is never handed
	// to a client.
	if err := os.WriteFile(s.poolPath(), []byte("vkteams "+vkRoom+"\nmailru https://cloud.mail.ru/public/DD/dd\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A room made without a client goes to the room pool, not docs-pool.txt.
	withVKTeams(t, createReturning(vkRoom2), nil)
	var out strings.Builder
	if err := run([]string{"vkteams", "create"}, nil, &out); err != nil {
		t.Fatalf("vkteams create: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "room pool") || !strings.Contains(out.String(), s.vkteamsRoomsPath()) {
		t.Errorf("unexpected pool create output:\n%s", out.String())
	}
	pool, err := s.loadVKTeamsRooms()
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Rooms) != 1 || pool.Rooms[0].URL != vkRoom2 || pool.Rooms[0].Created.IsZero() {
		t.Fatalf("room pool = %+v", pool.Rooms)
	}
	if st, err := os.Stat(s.vkteamsRoomsPath()); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("rooms.json stat = %v, %v, want 0600", st, err)
	}
	if raw, err := os.ReadFile(s.poolPath()); err != nil {
		t.Fatal(err)
	} else if strings.Contains(string(raw), vkRoom2) {
		t.Errorf("docs-pool.txt got the room: %q", raw)
	}
	// The pool commands refuse rooms too.
	if err := run([]string{"pool", "add", vkRoom3}, nil, &out); err == nil || !strings.Contains(err.Error(), "room pool") {
		t.Errorf("pool add of a room: %v", err)
	}
	if _, err := s.addToPool([]Doc{{Transport: "vkteams", URL: vkRoom3}}); err == nil || !strings.Contains(err.Error(), "room pool") {
		t.Errorf("addToPool(vkteams) = %v, want the room pool refusal", err)
	}
	// freeDoc hands out the mailru document, never the room.
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	d, err := s.freeDoc(c)
	if err != nil || d.URL != "https://cloud.mail.ru/public/DD/dd" {
		t.Errorf("freeDoc = %+v, %v", d, err)
	}
	// With only rooms in the pool no document is offered.
	if err := os.WriteFile(s.poolPath(), []byte("vkteams "+vkRoom+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if d, err := s.freeDoc(c); err == nil {
		t.Errorf("freeDoc handed out a room: %+v", d)
	}
	if n, err := s.freeDocs(nil); err != nil || n != 0 {
		t.Errorf("freeDocs = %d, %v, want 0", n, err)
	}
}

func TestVKTeamsDocAddNormalizesAndValidates(t *testing.T) {
	withVKTeamsReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	// The web client link is accepted and stored in its canonical join form.
	web := "https://myteam.mail.ru/webim/vkcalls.html?saas=1&call_id=NewRoomHash0123456789"
	var out strings.Builder
	if err := run([]string{"docs", "phone", "add", web}, nil, &out); err != nil {
		t.Fatalf("docs add: %v\n%s", err, out.String())
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	const want = "https://calls.myteam.mail.ru/join/NewRoomHash0123456789"
	if len(c.Docs()) != 2 || c.Docs()[1] != (Doc{Transport: "vkteams", URL: want}) {
		t.Fatalf("client docs = %+v, want canonical %s", c.Docs(), want)
	}
	// A non-vkteams link on the vkteams type is refused.
	if err := run([]string{"docs", "--transport", "vkteams", "phone", "add", "https://evil.example/room"}, nil, &out); err == nil {
		t.Fatal("a bad vkteams link was accepted")
	}
	// A room link on the wrong host is refused too.
	if _, err := s.AddDoc("phone", Doc{"vkteams", "https://evil.example/join/AbCdEf123456"}); err == nil {
		t.Fatal("a room link on another host was accepted")
	}
	// The same room cannot serve two clients.
	if _, err := s.Add("tablet", "mailru", "https://cloud.mail.ru/public/BBBB/bbbb"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("tablet", Doc{"vkteams", want}); err == nil {
		t.Fatal("a room already phone's was accepted for tablet")
	}
	// Add normalizes the bare hash and the web link too.
	laptop, err := s.Add("laptop", "vkteams", "AbCdEf123456")
	if err != nil {
		t.Fatal(err)
	}
	if laptop.URL != "https://calls.myteam.mail.ru/join/AbCdEf123456" {
		t.Errorf("Add(bare hash) URL = %q", laptop.URL)
	}

	// Rooms are a channel's own: quarantine never puts one into the pool.
	now := time.Now()
	if err := s.quarantine([]Doc{{Transport: "vkteams", URL: vkRoom3}}, "phone", now); err != nil {
		t.Fatal(err)
	}
	if docs, err := s.pool(); err != nil {
		t.Fatal(err)
	} else {
		for _, d := range docs {
			if d.URL == vkRoom3 {
				t.Error("a vkteams room reached the pool through quarantine")
			}
		}
	}
}

func TestVKTeamsRenewPreservesContext(t *testing.T) {
	withVKTeamsReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "vkteams", vkRoom); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"mailru", testURL}); err != nil {
		t.Fatal(err)
	}
	withVKTeams(t, createReturning(vkRoom2), nil)

	var out strings.Builder
	if err := run([]string{"vkteams", "renew", "phone"}, nil, &out); err != nil {
		t.Fatalf("vkteams renew: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "new vkteams room as document 1 (priority 50)") || !strings.Contains(out.String(), "does not know the vkteams type") {
		t.Errorf("unexpected renew output:\n%s", out.String())
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	if c.URL != vkRoom2 || c.Context != vkRoom || c.context() != vkRoom {
		t.Fatalf("client after renew: URL=%q Context=%q context=%q", c.URL, c.Context, c.context())
	}
	if len(c.Backups) != 1 || c.Backups[0].Transport != "mailru" {
		t.Fatalf("backups = %+v", c.Backups)
	}
	conf := nodeConf(c)
	if !strings.Contains(conf, "URL = "+vkRoom+"\n") {
		t.Errorf("nodeConf lost the preserved context:\n%s", conf)
	}
	if !strings.Contains(conf, "[Transport \"vkteams\"]\nType = vkteams\nPriority = 50\nURL = "+vkRoom2+"\n") {
		t.Errorf("nodeConf lacks the new room:\n%s", conf)
	}
	state, err := s.loadVKTeamsState()
	if err != nil || state.Clients["phone"].URL != vkRoom2 {
		t.Errorf("state after renew = %+v, err %v", state.Clients["phone"], err)
	}

	// A single-document client is refused: its app would lose the only link.
	if _, err := s.Add("solo", "vkteams", vkRoom3); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"vkteams", "renew", "solo"}, nil, &out); err == nil || !strings.Contains(err.Error(), "only this document") {
		t.Fatalf("renew of a single document: %v", err)
	}
	// Document 2 is mailru, not a room; 9 does not exist.
	if err := run([]string{"vkteams", "renew", "phone", "2"}, nil, &out); err == nil || !strings.Contains(err.Error(), "not a vkteams room") {
		t.Fatalf("renew of a mailru document: %v", err)
	}
	if err := run([]string{"vkteams", "renew", "phone", "9"}, nil, &out); err == nil || !strings.Contains(err.Error(), "not a vkteams room") {
		t.Fatalf("renew of a missing document: %v", err)
	}
	if err := run([]string{"vkteams", "renew", "phone", "x"}, nil, &out); err == nil || !strings.Contains(err.Error(), "not a document number") {
		t.Fatalf("renew with a bad number: %v", err)
	}
	// A client without a room.
	if _, err := s.Add("mail-only", "mailru", "https://cloud.mail.ru/public/CCCC/cccc"); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"vkteams", "renew", "mail-only"}, nil, &out); err == nil || !strings.Contains(err.Error(), "has no vkteams room") {
		t.Fatalf("renew without a room: %v", err)
	}
}

func TestVKTeamsDocPriority(t *testing.T) {
	for _, c := range []struct {
		name string
		docs []Doc
		want []int
	}{
		{"vkteams alone", []Doc{{Transport: "vkteams", URL: vkRoom}}, []int{50}},
		{"mailru with standby vkteams", []Doc{{Transport: "mailru", URL: testURL}, {Transport: "vkteams", URL: vkRoom}}, []int{100, 50}},
		{"telemost, vkteams, mailru", []Doc{
			{Transport: "mailru", URL: testURL},
			{Transport: "telemost", URL: "https://telemost.yandex.ru/j/11111111111111"},
			{Transport: "vkteams", URL: vkRoom},
		}, []int{50, 120, 50}},
		{"cups, vkteams, mailru", []Doc{
			{Transport: "mailru", URL: testURL},
			{Transport: cupsType, URL: "rooms"},
			{Transport: "vkteams", URL: vkRoom},
		}, []int{50, 100, 50}},
		{"mailru alone", []Doc{{Transport: "mailru", URL: testURL}}, []int{100}},
	} {
		for i, want := range c.want {
			if got := docPriority(c.docs, i); got != want {
				t.Errorf("%s: doc %d priority = %d, want %d", c.name, i+1, got, want)
			}
		}
	}
}

func TestVKTeamsAutoRenewDeadLink(t *testing.T) {
	withVKTeamsReady(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local) // hour 12, not the quiet hour
	if err := s.recordVKTeamsRoom("phone", vkRoom, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	probes := 0
	withVKTeams(t, createReturning(vkRoom2), func(context.Context, string) error {
		probes++
		return vkteams.ErrLinkUnknown
	})
	changes, err := s.renewVKTeamsAt(now, 4)
	if err != nil {
		t.Fatal(err)
	}
	if probes != 1 {
		t.Errorf("probes = %d, want 1", probes)
	}
	if len(changes) != 1 || !changes[0].VKTeams || changes[0].Client != "phone" || changes[0].New == nil || changes[0].New.URL != vkRoom2 {
		t.Fatalf("changes = %+v", changes)
	}
	if id, args := docChangeMessage(changes[0]); id != "docs.vkteams.renewed" || len(args) != 1 || args[0] != "phone" {
		t.Errorf("docChangeMessage = %q %v", id, args)
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	if c.Docs()[1].URL != vkRoom2 {
		t.Errorf("client room = %q, want the fresh room", c.Docs()[1].URL)
	}
	if c.Context != "" {
		t.Errorf("Context = %q, a backup room must not become the context", c.Context)
	}
	state, err := s.loadVKTeamsState()
	if err != nil {
		t.Fatal(err)
	}
	if rs := state.Clients["phone"]; rs.URL != vkRoom2 || !rs.Alive || rs.Checked.IsZero() || !rs.RetryAt.IsZero() || rs.RenewErr != "" {
		t.Errorf("state after renewal = %+v", rs)
	}
}

func TestVKTeamsAutoRenewSchedule(t *testing.T) {
	withVKTeamsReady(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	probes := 0
	withVKTeams(t, createReturning(vkRoom2), func(context.Context, string) error {
		probes++
		return nil
	})

	// Alive room: no renewal, state remembers the probe.
	if err := s.recordVKTeamsRoom("phone", vkRoom, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	changes, err := s.renewVKTeamsAt(now, 4)
	if err != nil || len(changes) != 0 {
		t.Fatalf("first round: changes=%+v err=%v", changes, err)
	}
	if probes != 1 {
		t.Fatalf("probes = %d, want 1", probes)
	}
	state, _ := s.loadVKTeamsState()
	rs := state.Clients["phone"]
	if !rs.Alive || !rs.Checked.Equal(now) || rs.Reason != "" || !rs.RetryAt.IsZero() {
		t.Errorf("state after probe = %+v", rs)
	}
	// Within the probe interval the link is not probed again.
	if _, err := s.renewVKTeamsAt(now.Add(time.Hour), 4); err != nil {
		t.Fatal(err)
	}
	if probes != 1 {
		t.Errorf("probes after an hour = %d, want 1", probes)
	}

	// Alive and old: not rotated outside the quiet hour, rotated inside it.
	old := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.saveVKTeamsState(vkteamsState{Clients: map[string]vkteamsRoomState{
		"phone": {URL: vkRoom, Created: old.Add(-25 * time.Hour), Checked: old, Alive: true},
	}}); err != nil {
		t.Fatal(err)
	}
	changes, err = s.renewVKTeamsAt(old, 4)
	if err != nil || len(changes) != 0 {
		t.Fatalf("old room outside the quiet hour: changes=%+v err=%v", changes, err)
	}
	changes, err = s.renewVKTeamsAt(old, 12)
	if err != nil || len(changes) != 1 || changes[0].New == nil || changes[0].New.URL != vkRoom2 {
		t.Fatalf("old room in the quiet hour: changes=%+v err=%v", changes, err)
	}
	// A young room is not rotated even in the quiet hour.
	if err := s.saveVKTeamsState(vkteamsState{Clients: map[string]vkteamsRoomState{
		"phone": {URL: vkRoom, Created: old.Add(-time.Hour), Checked: old, Alive: true},
	}}); err != nil {
		t.Fatal(err)
	}
	if changes, err := s.renewVKTeamsAt(old, 12); err != nil || len(changes) != 0 {
		t.Fatalf("young room rotated: changes=%+v err=%v", changes, err)
	}
}

func TestVKTeamsAutoRenewRefusals(t *testing.T) {
	setup := func(t *testing.T) (Store, time.Time) {
		t.Helper()
		withVKTeamsReady(t)
		s := Store{Root: t.TempDir()}
		if _, err := s.Add("phone", "mailru", testURL); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
			t.Fatal(err)
		}
		return s, time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	}

	t.Run("guests refused is not renewed", func(t *testing.T) {
		s, now := setup(t)
		withVKTeams(t, createReturning(vkRoom2), func(context.Context, string) error { return vkteams.ErrGuestsRefused })
		changes, err := s.renewVKTeamsAt(now, 4)
		if err != nil || len(changes) != 0 {
			t.Fatalf("changes=%+v err=%v", changes, err)
		}
		state, _ := s.loadVKTeamsState()
		rs := state.Clients["phone"]
		if rs.Alive || rs.Reason != vkteams.ReasonGuestsRefused || !rs.Checked.Equal(now) || !rs.RetryAt.IsZero() {
			t.Errorf("state = %+v", rs)
		}
		c, _ := s.Get("phone")
		if c.Docs()[1].URL != vkRoom {
			t.Error("the room was replaced after a guests_refused answer")
		}
	})

	t.Run("network failure is retried in an hour", func(t *testing.T) {
		s, now := setup(t)
		probes := 0
		withVKTeams(t, createReturning(vkRoom2), func(context.Context, string) error {
			probes++
			return errors.New("dial vk failed")
		})
		changes, err := s.renewVKTeamsAt(now, 4)
		if err != nil || len(changes) != 0 {
			t.Fatalf("changes=%+v err=%v", changes, err)
		}
		state, _ := s.loadVKTeamsState()
		rs := state.Clients["phone"]
		if rs.Alive || rs.Reason != "network" {
			t.Errorf("state = %+v", rs)
		}
		// Checked stays the real probe time; RetryAt carries the backoff.
		if !rs.Checked.Equal(now) {
			t.Errorf("Checked = %v, want the probe time %v", rs.Checked, now)
		}
		if want := now.Add(time.Hour); !rs.RetryAt.Equal(want) {
			t.Errorf("RetryAt = %v, want %v (retry in an hour)", rs.RetryAt, want)
		}
		if _, err := s.renewVKTeamsAt(now.Add(30*time.Minute), 4); err != nil {
			t.Fatal(err)
		}
		if probes != 1 {
			t.Errorf("probes after 30 min = %d, want 1", probes)
		}
		if _, err := s.renewVKTeamsAt(now.Add(time.Hour), 4); err != nil {
			t.Fatal(err)
		}
		if probes != 2 {
			t.Errorf("probes after an hour = %d, want 2", probes)
		}
	})

	t.Run("create failure is recorded", func(t *testing.T) {
		s, now := setup(t)
		withVKTeams(t, func(context.Context) (string, error) { return "", errors.New("dial failed") },
			func(context.Context, string) error { return vkteams.ErrLinkUnknown })
		changes, err := s.renewVKTeamsAt(now, 4)
		if err != nil || len(changes) != 0 {
			t.Fatalf("changes=%+v err=%v", changes, err)
		}
		state, _ := s.loadVKTeamsState()
		if rs := state.Clients["phone"]; !strings.HasPrefix(rs.RenewErr, "create: ") {
			t.Errorf("RenewErr = %q", rs.RenewErr)
		}
		c, _ := s.Get("phone")
		if c.Docs()[1].URL != vkRoom {
			t.Error("the room changed although creating failed")
		}
	})

	t.Run("single document is not moved", func(t *testing.T) {
		withVKTeamsReady(t)
		s := Store{Root: t.TempDir()}
		if _, err := s.Add("solo", "vkteams", vkRoom); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
		if err := s.recordVKTeamsRoom("solo", vkRoom, now.Add(-2*time.Hour)); err != nil {
			t.Fatal(err)
		}
		withVKTeams(t, createReturning(vkRoom2), func(context.Context, string) error { return vkteams.ErrLinkUnknown })
		changes, err := s.renewVKTeamsAt(now, 4)
		if err != nil || len(changes) != 0 {
			t.Fatalf("changes=%+v err=%v", changes, err)
		}
		c, _ := s.Get("solo")
		if c.URL != vkRoom {
			t.Error("a single-document client was moved to a new room")
		}
		state, _ := s.loadVKTeamsState()
		if rs := state.Clients["solo"]; !strings.Contains(rs.RenewErr, "single document") {
			t.Errorf("RenewErr = %q, want the single-document note", rs.RenewErr)
		}
	})

	t.Run("bad link returned by create is refused", func(t *testing.T) {
		s, now := setup(t)
		withVKTeams(t, createReturning("https://evil.example/room"), func(context.Context, string) error { return vkteams.ErrLinkUnknown })
		changes, err := s.renewVKTeamsAt(now, 4)
		if err != nil || len(changes) != 0 {
			t.Fatalf("changes=%+v err=%v", changes, err)
		}
		state, _ := s.loadVKTeamsState()
		if rs := state.Clients["phone"]; rs.RenewErr != "create: bad room link" {
			t.Errorf("RenewErr = %q", rs.RenewErr)
		}
	})
}

// Every due room is renewed in one round: the quiet hour is not limited to
// one room per round (the rounds are 15 minutes apart, so a break would cap
// the night at about four clients).
func TestVKTeamsRenewsEveryDueRoomInOneRound(t *testing.T) {
	withVKTeamsReady(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("tablet", "mailru", "https://cloud.mail.ru/public/BB/bb"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("tablet", Doc{"vkteams", vkRoom3}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.recordVKTeamsRoom("phone", vkRoom, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.recordVKTeamsRoom("tablet", vkRoom3, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	fresh := []string{vkRoom2, vkRoom4}
	calls := 0
	withVKTeams(t, func(context.Context) (string, error) {
		if calls >= len(fresh) {
			return "", errors.New("too many create calls")
		}
		u := fresh[calls]
		calls++
		return u, nil
	}, func(context.Context, string) error { return vkteams.ErrLinkUnknown })

	changes, err := s.renewVKTeamsAt(now, 4)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 || len(changes) != 2 {
		t.Fatalf("calls=%d changes=%+v, want both rooms renewed in one round", calls, changes)
	}
	phone, _ := s.Get("phone")
	tablet, _ := s.Get("tablet")
	if phone.Docs()[1].URL != vkRoom2 || tablet.Docs()[1].URL != vkRoom4 {
		t.Errorf("rooms after the round: phone %q, tablet %q", phone.Docs()[1].URL, tablet.Docs()[1].URL)
	}
}

// fakeNode answers a node's IPC socket with a status the test can change.
type fakeNode struct {
	mu sync.Mutex
	st ipc.StatusPayload
}

func (f *fakeNode) set(st ipc.StatusPayload) {
	f.mu.Lock()
	f.st = st
	f.mu.Unlock()
}

func serveFakeNode(t *testing.T, s Store, name string) *fakeNode {
	t.Helper()
	fn := &fakeNode{}
	srv := ipc.NewServer(s.ipcPath(name), nil)
	if err := srv.Listen(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	go func() {
		for range time.Tick(20 * time.Millisecond) {
			fn.mu.Lock()
			st := fn.st
			fn.mu.Unlock()
			srv.SendStatus(&st)
		}
	}()
	return fn
}

func TestVKTeamsColdTracking(t *testing.T) {
	withVKTeamsReady(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	node := serveFakeNode(t, s, "phone")
	probes := 0
	withVKTeams(t, createReturning(vkRoom2), func(context.Context, string) error {
		probes++
		return nil
	})
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.recordVKTeamsRoom("phone", vkRoom, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	// Online, the room is not live: the cold clock starts.
	node.set(ipc.StatusPayload{Running: true, Connected: true, Links: []ipc.LinkStatus{
		{Name: "mailru", Attached: true, Live: true},
		{Name: "vkteams", Attached: true, Live: false},
	}})
	if _, err := s.renewVKTeamsAt(now, 4); err != nil {
		t.Fatal(err)
	}
	state, _ := s.loadVKTeamsState()
	rs := state.Clients["phone"]
	if rs.Online != true || rs.Live != false || !rs.ColdSince.Equal(now) {
		t.Errorf("state online/cold = %+v, want online, not live, cold since now", rs)
	}
	if probes != 1 {
		t.Errorf("probes = %d, want 1", probes)
	}

	// Still cold three hours later: the clock keeps its start.
	if _, err := s.renewVKTeamsAt(now.Add(3*time.Hour), 4); err != nil {
		t.Fatal(err)
	}
	state, _ = s.loadVKTeamsState()
	if rs := state.Clients["phone"]; !rs.ColdSince.Equal(now) {
		t.Errorf("ColdSince = %v, want %v kept", rs.ColdSince, now)
	}

	// The client went away: no judgement, the cold clock resets.
	node.set(ipc.StatusPayload{Running: true, Connected: false})
	if _, err := s.renewVKTeamsAt(now.Add(4*time.Hour), 4); err != nil {
		t.Fatal(err)
	}
	state, _ = s.loadVKTeamsState()
	if rs := state.Clients["phone"]; rs.Online || !rs.ColdSince.IsZero() {
		t.Errorf("state after the client left = %+v, want offline and no cold clock", rs)
	}

	// Back online and the room carries traffic: no cold clock either.
	node.set(ipc.StatusPayload{Running: true, Connected: true, Links: []ipc.LinkStatus{
		{Name: "mailru", Attached: true, Live: true},
		{Name: "vkteams", Attached: true, Live: true},
	}})
	if _, err := s.renewVKTeamsAt(now.Add(5*time.Hour), 4); err != nil {
		t.Fatal(err)
	}
	state, _ = s.loadVKTeamsState()
	if rs := state.Clients["phone"]; !rs.Online || !rs.Live || !rs.ColdSince.IsZero() {
		t.Errorf("state with a live room = %+v", rs)
	}
}

func TestVKTeamsDoctor(t *testing.T) {
	withVKTeamsReady(t)
	newStore := func(t *testing.T) Store {
		t.Helper()
		s := Store{Root: t.TempDir()}
		if _, err := s.Add("phone", "mailru", testURL); err != nil {
			t.Fatal(err)
		}
		return s
	}
	find := func(d *doctor, key string) *finding {
		for i := range d.findings {
			if d.findings[i].Key == key {
				return &d.findings[i]
			}
		}
		return nil
	}

	// No clients with a room: one stable ok line.
	s := Store{Root: t.TempDir()}
	d := &doctor{}
	d.vkteams(s)
	if len(d.findings) != 1 || d.findings[0].Key != "vkteams" || d.findings[0].Msg != "clients.vkteams.none" {
		t.Fatalf("no vkteams clients: %+v", d.findings)
	}

	// A room without state yet: only the count line.
	s = newStore(t)
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	d = &doctor{}
	d.vkteams(s)
	if len(d.findings) != 1 || d.findings[0].Msg != "clients.vkteams" || d.findings[0].Level != levelOK {
		t.Fatalf("count only: %+v", d.findings)
	}
	if got := d.findings[0].text(langEN); got != "vkteams: 1 client(s) with a room" {
		t.Errorf("count text = %q", got)
	}

	now := time.Now()
	save := func(rs vkteamsRoomState) {
		t.Helper()
		rs.URL = vkRoom
		if err := s.saveVKTeamsState(vkteamsState{Clients: map[string]vkteamsRoomState{"phone": rs}}); err != nil {
			t.Fatal(err)
		}
	}

	// A gone link: warn with the renew command.
	save(vkteamsRoomState{Checked: now, Alive: false, Reason: vkteams.ReasonLinkUnknown})
	d = &doctor{}
	d.vkteams(s)
	f := find(d, "vkteams:phone")
	if f == nil || f.Level != levelWarn || f.Msg != "clients.vkteams.dead" || !strings.Contains(f.text(langEN), "reflux vkteams renew phone") {
		t.Errorf("dead room finding = %+v", f)
	}

	// A service refusal: warn, with the reason.
	save(vkteamsRoomState{Checked: now, Alive: false, Reason: vkteams.ReasonGuestsRefused})
	d = &doctor{}
	d.vkteams(s)
	f = find(d, "vkteams:phone")
	if f == nil || f.Level != levelWarn || f.Msg != "clients.vkteams.refused" {
		t.Errorf("refused finding = %+v", f)
	}

	// A failed replacement is warned even when the probe was fine.
	save(vkteamsRoomState{Checked: now, Alive: true, RenewErr: "create: network"})
	d = &doctor{}
	d.vkteams(s)
	f = find(d, "vkteams:phone")
	if f == nil || f.Level != levelWarn || f.Msg != "clients.vkteams.renewfailed" {
		t.Errorf("renew failed finding = %+v", f)
	}

	// Online but no traffic for hours: the app may not know the carrier, or
	// the room is dead.
	save(vkteamsRoomState{Checked: now, Alive: true, Online: true, ColdSince: now.Add(-3 * time.Hour)})
	d = &doctor{}
	d.vkteams(s)
	f = find(d, "vkteams-usage:phone")
	if f == nil || f.Level != levelWarn || f.Msg != "clients.vkteams.cold" || len(f.Args) != 3 || !strings.Contains(f.text(langEN), "3h") {
		t.Errorf("cold finding = %+v (text %q)", f, f.text(langEN))
	}

	// Without the carrier in the build there is never traffic over a room:
	// the cold check stays quiet instead of always firing.
	vkteamsCarrierReady = false
	d = &doctor{}
	d.vkteams(s)
	vkteamsCarrierReady = true
	if f := find(d, "vkteams-usage:phone"); f != nil {
		t.Errorf("cold check fired without the carrier: %+v", f)
	}
	if warns, fails := count(d.findings); warns != 0 || fails != 0 {
		t.Errorf("cold without carrier: warns=%d fails=%d, want 0/0", warns, fails)
	}

	// The client is not online: told apart, silent.
	save(vkteamsRoomState{Checked: now, Alive: true, Online: false})
	d = &doctor{}
	d.vkteams(s)
	f = find(d, "vkteams-usage:phone")
	if f == nil || f.Sig != sigSilent || f.Level != levelOK || f.Msg != "clients.vkteams.offline" {
		t.Errorf("offline finding = %+v", f)
	}
	if warns, fails := count(d.findings); warns != 0 || fails != 0 {
		t.Errorf("offline: warns=%d fails=%d, want 0/0", warns, fails)
	}
	// A network failure is not a refusal and raises nothing.
	save(vkteamsRoomState{Checked: now, Alive: false, Reason: "network", Online: true})
	d = &doctor{}
	d.vkteams(s)
	if warns, fails := count(d.findings); warns != 0 || fails != 0 {
		t.Errorf("network probe failure: warns=%d fails=%d, want 0/0 (%+v)", warns, fails, d.findings)
	}

	for _, key := range []string{"vkteams", "vkteams:phone", "vkteams-usage:phone"} {
		if got := category(key); got != "nodes" {
			t.Errorf("category(%q) = %q, want nodes", key, got)
		}
	}
}

func TestVKTeamsStatusProbe(t *testing.T) {
	withVKTeamsReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	// No rooms yet.
	var out strings.Builder
	if err := run([]string{"vkteams"}, nil, &out); err != nil {
		t.Fatalf("status without rooms: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "No vkteams rooms") {
		t.Errorf("empty status:\n%s", out.String())
	}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.recordVKTeamsRoom("phone", vkRoom, now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.addVKTeamsRoom(vkRoom2, now.Add(-30*time.Minute)); err != nil {
		t.Fatal(err)
	}

	withVKTeams(t, nil, func(context.Context, string) error { return nil })
	out.Reset()
	if err := run([]string{"vkteams", "status", "--probe"}, nil, &out); err != nil {
		t.Fatalf("status --probe: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "phone  document 2  "+vkRoom) ||
		!strings.Contains(out.String(), "room pool  "+vkRoom2) ||
		strings.Count(out.String(), "probe: alive") != 2 {
		t.Errorf("status after a live probe:\n%s", out.String())
	}
	state, _ := s.loadVKTeamsState()
	if rs := state.Clients["phone"]; !rs.Alive || rs.Checked.IsZero() || !rs.RetryAt.IsZero() {
		t.Errorf("state after a live probe = %+v", rs)
	}
	pool, _ := s.loadVKTeamsRooms()
	if len(pool.Rooms) != 1 || !pool.Rooms[0].Alive || pool.Rooms[0].Checked.IsZero() {
		t.Errorf("room pool after a live probe = %+v", pool.Rooms)
	}

	withVKTeams(t, nil, func(context.Context, string) error { return vkteams.ErrGuestsRefused })
	out.Reset()
	if err := run([]string{"vkteams", "status", "--probe"}, nil, &out); err != nil {
		t.Fatalf("status --probe (refused): %v\n%s", err, out.String())
	}
	if strings.Count(out.String(), "probe: not usable (guests_refused)") != 2 {
		t.Errorf("status after a refused probe:\n%s", out.String())
	}
	state, _ = s.loadVKTeamsState()
	if rs := state.Clients["phone"]; rs.Alive || rs.Reason != vkteams.ReasonGuestsRefused {
		t.Errorf("state after a refused probe = %+v", rs)
	}
	pool, _ = s.loadVKTeamsRooms()
	if pool.Rooms[0].Alive || pool.Rooms[0].Reason != vkteams.ReasonGuestsRefused {
		t.Errorf("room pool after a refused probe = %+v", pool.Rooms[0])
	}
	if err := run([]string{"vkteams", "bogus"}, nil, &out); err == nil || !strings.Contains(err.Error(), "usage: reflux vkteams") {
		t.Errorf("unknown subcommand: %v", err)
	}
}

// A vkteams room left in client.json by hand (or by a build with the
// carrier) does not break the client in this build: the node keeps its other
// documents, the share link carries only those, and a room-only client is a
// clear error instead of a node config that would crash-loop.
func TestVKTeamsRoomIgnoredUntilCarrierReady(t *testing.T) {
	withoutVKTeamsReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	c.Backups = append(c.Backups, Doc{Transport: "vkteams", URL: vkRoom})
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	conf := nodeConf(c)
	if strings.Contains(conf, "vkteams") {
		t.Errorf("node.conf carries a carrier this build cannot run:\n%s", conf)
	}
	if !strings.Contains(conf, "[Transport \"mailru\"]\nType = mailru\nPriority = 100\nURL = "+testURL+"\n") {
		t.Errorf("node.conf lost the mailru carrier:\n%s", conf)
	}
	key, err := s.Key("phone")
	if err != nil {
		t.Fatal(err)
	}
	cfg := shareConfig(c, key)
	if len(cfg.Transports) != 1 || cfg.Transports[0].Type != "mailru" {
		t.Errorf("shareConfig carries the vkteams room: %+v", cfg)
	}
	if link, err := shownLink(c, key); err != nil || strings.Contains(link, "vkteams") {
		t.Errorf("shownLink = %q, %v", link, err)
	}
	if err := s.SyncConf(c); err != nil {
		t.Fatalf("SyncConf: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(s.clientDir("phone"), "node.conf"))
	if err != nil || strings.Contains(string(raw), "vkteams") {
		t.Errorf("node.conf on disk = %q, err %v", raw, err)
	}
	if err := render(s); err != nil {
		t.Fatalf("render: %v", err)
	}

	// A client whose only document is a room cannot run at all: render and
	// the share link refuse with a clear message.
	if _, err := s.Add("solo", "mailru", "https://cloud.mail.ru/public/CC/cc"); err != nil {
		t.Fatal(err)
	}
	solo, err := s.Get("solo")
	if err != nil {
		t.Fatal(err)
	}
	solo.Transport, solo.URL, solo.Backups = "vkteams", vkRoom3, nil
	if err := s.Save(solo); err != nil {
		t.Fatal(err)
	}
	if err := s.SyncConf(solo); err == nil || !strings.Contains(err.Error(), "no vkteams carrier") {
		t.Errorf("SyncConf of a room-only client: %v", err)
	}
	if conf := nodeConf(solo); strings.Contains(conf, "vkteams") {
		t.Errorf("nodeConf of a room-only client: %q", conf)
	}
	if err := render(s); err == nil || !strings.Contains(err.Error(), "solo") || !strings.Contains(err.Error(), "no vkteams carrier") {
		t.Errorf("render with a room-only client: %v", err)
	}
	soloKey, err := s.Key("solo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shownLink(solo, soloKey); err == nil || !strings.Contains(err.Error(), "no vkteams carrier") {
		t.Errorf("shownLink of a room-only client: %v", err)
	}
}

func TestVKTeamsCheckDocsRenews(t *testing.T) {
	withVKTeamsReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	if err := s.setCupsOff(true); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.recordVKTeamsRoom("phone", vkRoom, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	// The egress check has no verifier for vkteams: answers unknown.
	oldIn := runDockerIn
	runDockerIn = func(stdin io.Reader, stdout io.Writer, args ...string) error {
		enc := json.NewEncoder(stdout)
		_ = enc.Encode(map[string]any{"line": 1, "state": "unknown", "error": "no check for mailru documents"})
		_ = enc.Encode(map[string]any{"line": 2, "state": "unknown", "error": "no check for vkteams documents"})
		return nil
	}
	t.Cleanup(func() { runDockerIn = oldIn })
	withVKTeams(t, createReturning(vkRoom2), func(context.Context, string) error { return vkteams.ErrLinkUnknown })

	changes, changed, err := s.checkDocs(now)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("checkDocs reported no change after renewing a dead room")
	}
	found := false
	for _, ch := range changes {
		if ch.VKTeams && ch.Client == "phone" && ch.New != nil && ch.New.URL == vkRoom2 {
			found = true
		}
	}
	if !found {
		t.Errorf("checkDocs changes = %+v, want the vkteams renewal", changes)
	}
	c, _ := s.Get("phone")
	if c.Docs()[1].URL != vkRoom2 {
		t.Errorf("client room after checkDocs = %q", c.Docs()[1].URL)
	}
}

// The fast path (checkClientDocs, only != nil) runs every minute for the
// documents a node lost: it must not probe or create rooms on the way. The
// full round does the room work.
func TestVKTeamsFastPathLeavesRoomsAlone(t *testing.T) {
	withVKTeamsReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"vkteams", vkRoom}); err != nil {
		t.Fatal(err)
	}
	if err := s.setCupsOff(true); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.recordVKTeamsRoom("phone", vkRoom, now.Add(-2*time.Hour)); err != nil {
		t.Fatal(err)
	}
	probes, creates := 0, 0
	withVKTeams(t,
		func(context.Context) (string, error) { creates++; return vkRoom2, nil },
		func(context.Context, string) error { probes++; return vkteams.ErrLinkUnknown })
	oldIn := runDockerIn
	runDockerIn = func(stdin io.Reader, stdout io.Writer, args ...string) error {
		enc := json.NewEncoder(stdout)
		_ = enc.Encode(map[string]any{"line": 1, "state": "unknown", "error": "no check for mailru documents"})
		return nil
	}
	t.Cleanup(func() { runDockerIn = oldIn })

	if _, _, err := s.checkClientDocs(now, []string{testURL}); err != nil {
		t.Fatal(err)
	}
	if probes != 0 || creates != 0 {
		t.Fatalf("fast path touched the room: probes=%d creates=%d", probes, creates)
	}
	state, _ := s.loadVKTeamsState()
	if !state.Clients["phone"].Checked.IsZero() {
		t.Errorf("fast path probed the room: %+v", state.Clients["phone"])
	}

	if _, _, err := s.checkDocs(now); err != nil {
		t.Fatal(err)
	}
	if probes != 1 || creates != 1 {
		t.Errorf("full round: probes=%d creates=%d, want 1/1", probes, creates)
	}
	c, _ := s.Get("phone")
	if c.Docs()[1].URL != vkRoom2 {
		t.Errorf("client room after the full round = %q, want %q", c.Docs()[1].URL, vkRoom2)
	}
}

func TestVKTeamsTransportOfAndLabel(t *testing.T) {
	for u, want := range map[string]string{
		vkRoom: "vkteams",
		"https://myteam.mail.ru/webim/vkcalls.html?saas=1&call_id=AbCdEf123456": "vkteams",
		"https://telemost.yandex.ru/j/88936358186517":                           "telemost",
		"https://cloud.mail.ru/public/Hw4N/auCL457qg":                           "mailru",
	} {
		if got := transportOf(u); got != want {
			t.Errorf("transportOf(%q) = %q, want %q", u, got, want)
		}
	}
	if got := transportLabel(langRU, "vkteams"); got != "📞 VK Teams" {
		t.Errorf("transportLabel(ru, vkteams) = %q", got)
	}
	if _, args := docChangeMessage(docChange{VKTeams: true, Client: "phone", Err: errors.New("boom")}); args[1] != "boom" {
		t.Errorf("failed change message args = %v", args)
	}
}
