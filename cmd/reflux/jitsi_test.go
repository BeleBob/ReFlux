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

	"github.com/p1neappleXpress/OpenFlux/transport/ipc"
	"github.com/p1neappleXpress/OpenFlux/transport/jitsi"
)

const (
	jitsiRoom1 = "https://meet.mirox.chat/room-0123456789abcdef0123456789abcdef"
	jitsiRoom2 = "https://conf.expressmoney.com/room-fedcba9876543210fedcba9876543210"
	jitsiRoom3 = "https://m.catonmoon.com/room-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	jitsiRoom4 = "https://meet.riddlerx.org/room-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

	// roomFromSeed is the room name randomJitsiRoom makes when jitsiRand
	// repeats seed 0xab 16 times.
	jitsiSeedRoom = "room-abababababababababababababababab"
)

func jitsiRoomOn(host string) string { return "https://" + host + "/" + jitsiSeedRoom }

// withJitsi replaces the deep probe and the room-name bytes for a test.
func withJitsi(t *testing.T, probe func(context.Context, string) error, seed byte) {
	t.Helper()
	oldProbe, oldRand := jitsiProbe, jitsiRand
	if probe != nil {
		jitsiProbe = probe
	}
	jitsiRand = func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = seed
		}
		return b
	}
	t.Cleanup(func() { jitsiProbe, jitsiRand = oldProbe, oldRand })
}

func withJitsiReady(t *testing.T) {
	t.Helper()
	old := jitsiCarrierReady
	jitsiCarrierReady = true
	t.Cleanup(func() { jitsiCarrierReady = old })
}

func withoutJitsiReady(t *testing.T) {
	t.Helper()
	old := jitsiCarrierReady
	jitsiCarrierReady = false
	t.Cleanup(func() { jitsiCarrierReady = old })
}

// probeFail returns a probe that fails every URL with the given reason, or
// succeeds when reason is empty.
func probeFail(reason string) func(context.Context, string) error {
	return func(context.Context, string) error {
		if reason == "" {
			return nil
		}
		return &jitsi.ProbeError{Reason: reason, Err: errors.New("probe " + reason)}
	}
}

// probeOldRoomFails fails the given room URL (and optionally only hosts in
// failHosts) and lets every other room through.
func probeOldRoomFails(old string) func(context.Context, string) error {
	return func(_ context.Context, url string) error {
		if url == old {
			return &jitsi.ProbeError{Reason: jitsi.ProbeBridge, Err: errors.New("bridge did not open")}
		}
		return nil
	}
}

func TestJitsiNotReadyRefusesClients(t *testing.T) {
	withoutJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	calls := 0
	withJitsi(t, func(context.Context, string) error { calls++; return nil }, 0xab)
	var out strings.Builder

	if err := run([]string{"jitsi", "create", "phone"}, nil, &out); !errors.Is(err, errJitsiNotReady) {
		t.Fatalf("jitsi create phone = %v, want errJitsiNotReady", err)
	}
	if !strings.Contains(errJitsiNotReady.Error(), "not available in this build") {
		t.Errorf("refusal does not say the carrier is missing: %q", errJitsiNotReady)
	}
	if err := run([]string{"jitsi", "renew", "phone"}, nil, &out); !errors.Is(err, errJitsiNotReady) {
		t.Fatalf("jitsi renew = %v, want errJitsiNotReady", err)
	}
	if calls != 0 {
		t.Errorf("probe called %d time(s) though refused", calls)
	}
	if err := run([]string{"docs", "phone", "add", "--transport", "jitsi", jitsiRoom1}, nil, &out); !errors.Is(err, errJitsiNotReady) {
		t.Errorf("docs add jitsi = %v, want errJitsiNotReady", err)
	}
	if _, err := s.AddDoc("phone", Doc{"jitsi", jitsiRoom1}); !errors.Is(err, errJitsiNotReady) {
		t.Errorf("AddDoc(jitsi) = %v, want errJitsiNotReady", err)
	}
	// The gate keeps a jitsi room out of node.conf and the client's link.
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	if conf := nodeConf(c); !strings.Contains(conf, "Transport = mailru") || strings.Contains(conf, "jitsi") {
		t.Errorf("mailru-only node.conf changed:\n%s", conf)
	}
	withJitsiDoc := Client{Name: "x", Transport: "mailru", URL: testURL, Backups: []Doc{{Transport: "jitsi", URL: jitsiRoom1}}}
	if got := usableDocs(withJitsiDoc); len(got) != 1 || got[0].Transport != "mailru" {
		t.Errorf("usableDocs = %+v, want only the mailru document", got)
	}
	if conf := nodeConfAt(withJitsiDoc, classicNodePaths()); strings.Contains(conf, "jitsi") {
		t.Errorf("node.conf names a jitsi room without the carrier:\n%s", conf)
	}
}

func TestJitsiCreateAndDocs(t *testing.T) {
	withJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	var probed []string
	withJitsi(t, func(_ context.Context, url string) error { probed = append(probed, url); return nil }, 0xab)
	var out strings.Builder
	if err := run([]string{"jitsi", "create", "phone"}, nil, &out); err != nil {
		t.Fatalf("jitsi create: %v\n%s", err, out.String())
	}
	want := jitsiRoomOn(jitsiDefaultInstances[0])
	if !strings.Contains(out.String(), "jitsi room added as document 2 (priority 50, standby)") ||
		!strings.Contains(out.String(), want) ||
		!strings.Contains(out.String(), "does not know the jitsi type") {
		t.Errorf("unexpected create output:\n%s", out.String())
	}
	if len(probed) != 1 || probed[0] != want {
		t.Errorf("create probed %v, want exactly the room it handed out (%s)", probed, want)
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	docs := c.Docs()
	if len(docs) != 2 || docs[1] != (Doc{Transport: "jitsi", URL: want}) {
		t.Fatalf("client docs = %+v", docs)
	}
	conf := nodeConf(c)
	if !strings.Contains(conf, "[Transport \"jitsi\"]\nType = jitsi\nPriority = 50\nURL = "+want+"\n") {
		t.Errorf("nodeConf lacks the jitsi section:\n%s", conf)
	}
	if !strings.Contains(conf, "[Transport \"mailru\"]\nType = mailru\nPriority = 100\nURL = "+testURL+"\n") {
		t.Errorf("jitsi in standby must not push mailru to 50:\n%s", conf)
	}
	state, err := s.loadJitsiState()
	if err != nil {
		t.Fatal(err)
	}
	rs := state.Clients["phone"]
	if rs.URL != want || rs.Created.IsZero() || !rs.Alive || rs.Checked.IsZero() {
		t.Errorf("state = %+v, want the room recorded alive", rs)
	}
	if inst := state.Instances[jitsiDefaultInstances[0]]; !inst.Alive || inst.Checked.IsZero() {
		t.Errorf("instance state = %+v, want alive", inst)
	}
	st, err := os.Stat(s.jitsiStatePath())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("state mode = %v, want 0600", st.Mode().Perm())
	}
	if dir, err := os.Stat(s.jitsiDir()); err != nil || dir.Mode().Perm() != 0o700 {
		t.Errorf("state dir = %v %v, want 0700", dir, err)
	}

	// docs add --transport jitsi normalises a looser link and validates it.
	out.Reset()
	if err := run([]string{"docs", "phone", "add", "--transport", "jitsi", "--no-apply", "https://MEET.Riddlerx.ORG/Room-CCC123456789/"}, nil, &out); err != nil {
		t.Fatalf("docs add jitsi: %v\n%s", err, out.String())
	}
	c, _ = s.Get("phone")
	got := c.Docs()[2]
	if got != (Doc{Transport: "jitsi", URL: "https://meet.riddlerx.org/room-ccc123456789"}) {
		t.Errorf("normalised doc = %+v", got)
	}
	if _, err := s.AddDoc("phone", Doc{"jitsi", "https://meet.example.org/abc"}); err == nil {
		t.Error("a short room name was accepted")
	}
}

func TestJitsiCreateAllInstancesDown(t *testing.T) {
	withJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	var probed []string
	withJitsi(t, func(_ context.Context, url string) error {
		probed = append(probed, jitsiHostOf(url))
		return &jitsi.ProbeError{Reason: jitsi.ProbeUnreachable, Err: errors.New("dial")}
	}, 0xab)
	var out strings.Builder
	err := run([]string{"jitsi", "create", "phone"}, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "no Jitsi instance answered the deep probe") {
		t.Fatalf("create with all instances down = %v", err)
	}
	if len(probed) != len(jitsiDefaultInstances) {
		t.Errorf("probed %v, want every instance tried", probed)
	}
	c, _ := s.Get("phone")
	if len(c.Docs()) != 1 {
		t.Errorf("a document was added although create failed: %+v", c.Docs())
	}
	state, _ := s.loadJitsiState()
	for _, h := range jitsiDefaultInstances {
		if inst := state.Instances[h]; inst.Alive || inst.Reason != jitsi.ProbeUnreachable || inst.RetryAt.IsZero() {
			t.Errorf("instance %s state = %+v, want dead unreachable with retry", h, inst)
		}
	}
}

func TestJitsiRoomsStayOutOfDocsPool(t *testing.T) {
	withJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	withJitsi(t, probeFail(""), 0xab)
	var out strings.Builder
	if err := run([]string{"pool", "add", jitsiRoom1}, nil, &out); err == nil || !strings.Contains(err.Error(), "jitsi rooms are kept in the room pool") {
		t.Errorf("pool add jitsi = %v", err)
	}
	if err := run([]string{"jitsi", "create"}, nil, &out); err != nil {
		t.Fatalf("jitsi create (pool): %v\n%s", err, out.String())
	}
	pool, err := s.loadJitsiRooms()
	if err != nil {
		t.Fatal(err)
	}
	want := jitsiRoomOn(jitsiDefaultInstances[0])
	if len(pool.Rooms) != 1 || pool.Rooms[0].URL != want || !pool.Rooms[0].Alive {
		t.Errorf("room pool = %+v", pool.Rooms)
	}
	if !strings.Contains(out.String(), "room pool") || !strings.Contains(out.String(), want) {
		t.Errorf("pool create output:\n%s", out.String())
	}
	if st, err := os.Stat(s.jitsiRoomsPath()); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("rooms.json = %v %v, want 0600", st, err)
	}
	// The pool document cannot be added to the shared documents pool.
	if _, err := s.addToPool([]Doc{{Transport: "jitsi", URL: jitsiRoom1}}); err == nil {
		t.Error("addToPool accepted a jitsi room")
	}
}

func TestJitsiRenewPreservesContext(t *testing.T) {
	withJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "jitsi", jitsiRoom1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"mailru", testURL}); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Get("phone")
	if c.Docs()[0].Transport != "jitsi" || c.Docs()[1].Transport != "mailru" {
		t.Fatalf("docs = %+v", c.Docs())
	}
	withJitsi(t, probeOldRoomFails(jitsiRoom1), 0xab)
	var out strings.Builder
	if err := run([]string{"jitsi", "renew", "phone"}, nil, &out); err != nil {
		t.Fatalf("jitsi renew: %v\n%s", err, out.String())
	}
	c, _ = s.Get("phone")
	want := jitsiRoomOn("conf.expressmoney.com")
	if c.Docs()[0] != (Doc{Transport: "jitsi", URL: want}) {
		t.Errorf("main doc after renew = %+v, want %s", c.Docs()[0], want)
	}
	if c.Context != jitsiRoom1 {
		t.Errorf("Context = %q, want the old main document %q kept", c.Context, jitsiRoom1)
	}
	if !strings.Contains(out.String(), "new jitsi room as document 1 (priority 50)") ||
		!strings.Contains(out.String(), "does not know the jitsi type") {
		t.Errorf("renew output:\n%s", out.String())
	}
	state, _ := s.loadJitsiState()
	if rs := state.Clients["phone"]; rs.URL != want || !rs.Alive || rs.RenewErr != "" {
		t.Errorf("state after renew = %+v", rs)
	}
	// A single-document client is refused: the app would lose its only link.
	if _, err := s.Add("solo", "jitsi", jitsiRoom3); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"jitsi", "renew", "solo"}, nil, nil); err == nil || !strings.Contains(err.Error(), "only this document") {
		t.Errorf("renew of a single-document client = %v", err)
	}
}

func TestJitsiDocPriority(t *testing.T) {
	withJitsiReady(t)
	for _, c := range []struct {
		name string
		docs []Doc
		want []int
	}{
		{"jitsi alone", []Doc{{Transport: "jitsi", URL: jitsiRoom1}}, []int{50}},
		{"mailru with standby jitsi", []Doc{{Transport: "mailru", URL: testURL}, {Transport: "jitsi", URL: jitsiRoom1}}, []int{100, 50}},
		{"telemost, jitsi, mailru", []Doc{
			{Transport: "mailru", URL: testURL},
			{Transport: "telemost", URL: "https://telemost.yandex.ru/j/11111111111111"},
			{Transport: "jitsi", URL: jitsiRoom1},
		}, []int{50, 120, 50}},
		{"cups, jitsi, mailru", []Doc{
			{Transport: "mailru", URL: testURL},
			{Transport: cupsType, URL: "rooms"},
			{Transport: "jitsi", URL: jitsiRoom1},
		}, []int{50, 100, 50}},
		{"mailru alone", []Doc{{Transport: "mailru", URL: testURL}}, []int{100}},
	} {
		for i, want := range c.want {
			if got := docPriority(c.docs, i); got != want {
				t.Errorf("%s: doc %d priority = %d, want %d", c.name, i+1, got, want)
			}
		}
	}
	if jitsiPriority != 50 {
		t.Errorf("jitsiPriority = %d, want 50 (standby until the 72 h run and the phone measurement)", jitsiPriority)
	}
}

func TestJitsiAutoRenewDeadRoom(t *testing.T) {
	withJitsiReady(t)
	setup := func(t *testing.T) (Store, time.Time) {
		t.Helper()
		s := Store{Root: t.TempDir()}
		if _, err := s.Add("phone", "mailru", testURL); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddDoc("phone", Doc{"jitsi", jitsiRoom1}); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
		if err := s.saveJitsiState(jitsiState{Clients: map[string]jitsiRoomState{
			"phone": {URL: jitsiRoom1, Created: now.Add(-2 * time.Hour)},
		}}); err != nil {
			t.Fatal(err)
		}
		return s, now
	}

	t.Run("two failed probes replace the room", func(t *testing.T) {
		s, now := setup(t)
		probes := 0
		withJitsi(t, func(_ context.Context, url string) error {
			probes++
			if url == jitsiRoom1 {
				return &jitsi.ProbeError{Reason: jitsi.ProbeBridge, Err: errors.New("bridge did not open")}
			}
			return nil
		}, 0xab)
		changes, err := s.renewJitsi(now)
		if err != nil || len(changes) != 0 || probes != 1 {
			t.Fatalf("first round: changes=%+v err=%v probes=%d, want one probe and no change", changes, err, probes)
		}
		state, _ := s.loadJitsiState()
		rs := state.Clients["phone"]
		if rs.Alive || rs.Failures != 1 || rs.Reason != jitsi.ProbeBridge || !rs.Checked.Equal(now) {
			t.Fatalf("state after the first failure = %+v", rs)
		}
		if want := now.Add(jitsiRetryAfter); !rs.RetryAt.Equal(want) {
			t.Errorf("RetryAt = %v, want %v", rs.RetryAt, want)
		}
		c, _ := s.Get("phone")
		if c.Docs()[1].URL != jitsiRoom1 {
			t.Fatal("the room was replaced after one failure")
		}
		// Half an hour later the retry has not come: no probe, no change.
		if changes, err := s.renewJitsi(now.Add(30 * time.Minute)); err != nil || len(changes) != 0 || probes != 1 {
			t.Fatalf("30m round: changes=%+v err=%v probes=%d", changes, err, probes)
		}
		// An hour after the failure the second probe fails and the room is
		// replaced on another instance.
		at := now.Add(jitsiRetryAfter)
		changes, err = s.renewJitsi(at)
		if err != nil {
			t.Fatal(err)
		}
		if len(changes) != 1 || !changes[0].Jitsi || changes[0].Client != "phone" || changes[0].New == nil {
			t.Fatalf("changes = %+v", changes)
		}
		want := jitsiRoomOn("conf.expressmoney.com")
		if changes[0].New.URL != want {
			t.Errorf("new room = %q, want %q (another instance)", changes[0].New.URL, want)
		}
		if id, args := docChangeMessage(changes[0]); id != "docs.jitsi.renewed" || len(args) != 1 || args[0] != "phone" {
			t.Errorf("docChangeMessage = %q %v", id, args)
		}
		c, _ = s.Get("phone")
		if c.Docs()[1].URL != want || c.Context != "" {
			t.Errorf("client after renewal = %+v", c.Docs())
		}
		state, _ = s.loadJitsiState()
		rs = state.Clients["phone"]
		if rs.URL != want || !rs.Alive || rs.Failures != 0 || !rs.RetryAt.IsZero() || rs.RenewErr != "" {
			t.Errorf("state after renewal = %+v", rs)
		}
	})

	t.Run("single document is not moved", func(t *testing.T) {
		withJitsiReady(t)
		s := Store{Root: t.TempDir()}
		if _, err := s.Add("solo", "jitsi", jitsiRoom1); err != nil {
			t.Fatal(err)
		}
		now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
		if err := s.saveJitsiState(jitsiState{Clients: map[string]jitsiRoomState{
			"solo": {URL: jitsiRoom1, Created: now.Add(-2 * time.Hour)},
		}}); err != nil {
			t.Fatal(err)
		}
		withJitsi(t, probeFail(jitsi.ProbeRefused), 0xab)
		if _, err := s.renewJitsi(now); err != nil {
			t.Fatal(err)
		}
		if _, err := s.renewJitsi(now.Add(jitsiRetryAfter)); err != nil {
			t.Fatal(err)
		}
		c, _ := s.Get("solo")
		if c.URL != jitsiRoom1 {
			t.Error("a single-document client was moved to a new room")
		}
		state, _ := s.loadJitsiState()
		if rs := state.Clients["solo"]; !strings.Contains(rs.RenewErr, "single document") {
			t.Errorf("RenewErr = %q, want the single-document note", rs.RenewErr)
		}
		// The note is settled: rounds that change nothing must not rewrite
		// state.json every 15 minutes.
		before, err := os.Stat(s.jitsiStatePath())
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(10 * time.Millisecond)
		if _, err := s.renewJitsi(now.Add(jitsiRetryAfter + 15*time.Minute)); err != nil {
			t.Fatal(err)
		}
		after, err := os.Stat(s.jitsiStatePath())
		if err != nil {
			t.Fatal(err)
		}
		if !after.ModTime().Equal(before.ModTime()) {
			t.Errorf("state.json rewritten with nothing changed: %v -> %v", before.ModTime(), after.ModTime())
		}
	})

	t.Run("all instances down is recorded", func(t *testing.T) {
		s, now := setup(t)
		withJitsi(t, probeFail(jitsi.ProbeUnreachable), 0xab)
		if _, err := s.renewJitsi(now); err != nil {
			t.Fatal(err)
		}
		changes, err := s.renewJitsi(now.Add(jitsiRetryAfter))
		if err != nil || len(changes) != 0 {
			t.Fatalf("changes=%+v err=%v", changes, err)
		}
		state, _ := s.loadJitsiState()
		if rs := state.Clients["phone"]; !strings.HasPrefix(rs.RenewErr, "create: ") ||
			!strings.Contains(rs.RenewErr, "no Jitsi instance answered") {
			t.Errorf("RenewErr = %q", rs.RenewErr)
		}
		c, _ := s.Get("phone")
		if c.Docs()[1].URL != jitsiRoom1 {
			t.Error("the room changed although no instance answered")
		}
	})

	t.Run("network failure is retried in an hour, not replaced at once", func(t *testing.T) {
		s, now := setup(t)
		probes := 0
		withJitsi(t, func(context.Context, string) error {
			probes++
			return &jitsi.ProbeError{Reason: jitsi.ProbeUnreachable, Err: errors.New("dial timeout")}
		}, 0xab)
		changes, err := s.renewJitsi(now)
		if err != nil || len(changes) != 0 || probes != 1 {
			t.Fatalf("changes=%+v err=%v probes=%d", changes, err, probes)
		}
		state, _ := s.loadJitsiState()
		if rs := state.Clients["phone"]; rs.Alive || rs.Reason != jitsi.ProbeUnreachable || !rs.Checked.Equal(now) {
			t.Errorf("state = %+v", rs)
		}
		if _, err := s.renewJitsi(now.Add(30 * time.Minute)); err != nil {
			t.Fatal(err)
		}
		if probes != 1 {
			t.Errorf("probes after 30 min = %d, want 1", probes)
		}
	})
}

func TestJitsiCreateStaysWithinProbeBudget(t *testing.T) {
	withJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	oldTotal, oldOne := jitsiProbeTotal, jitsiCreateProbeTimeout
	jitsiProbeTotal, jitsiCreateProbeTimeout = 150*time.Millisecond, 60*time.Millisecond
	t.Cleanup(func() { jitsiProbeTotal, jitsiCreateProbeTimeout = oldTotal, oldOne })
	var mu sync.Mutex
	calls := 0
	withJitsi(t, func(ctx context.Context, _ string) error {
		mu.Lock()
		calls++
		mu.Unlock()
		select {
		case <-ctx.Done():
			return &jitsi.ProbeError{Reason: jitsi.ProbeBridge, Err: ctx.Err()}
		case <-time.After(2 * time.Second):
			return nil
		}
	}, 0xab)
	start := time.Now()
	err := run([]string{"jitsi", "create", "phone"}, nil, nil)
	took := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "no Jitsi instance answered the deep probe") {
		t.Fatalf("create = %v, want the budget failure", err)
	}
	if !strings.Contains(err.Error(), "probe budget") {
		t.Errorf("error does not name the spent budget: %v", err)
	}
	if took > 2*time.Second {
		t.Errorf("create took %v, want the 150ms budget to bound it", took)
	}
	mu.Lock()
	n := calls
	mu.Unlock()
	if n >= len(jitsiDefaultInstances) {
		t.Errorf("probed %d hosts, want the budget to stop before all %d", n, len(jitsiDefaultInstances))
	}
	if n == 0 {
		t.Error("no host was probed")
	}
	state, _ := s.loadJitsiState()
	for _, inst := range state.Instances {
		if inst.Alive {
			t.Errorf("instance %s marked alive although every probe failed", inst.Host)
		}
	}
}

func TestJitsiRenewProbesDueRoomsInParallel(t *testing.T) {
	withJitsiReady(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("tablet", "mailru", "https://cloud.mail.ru/public/BB/bb"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"jitsi", jitsiRoom1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("tablet", Doc{"jitsi", jitsiRoom3}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.saveJitsiState(jitsiState{Clients: map[string]jitsiRoomState{
		"phone":  {URL: jitsiRoom1, Created: now.Add(-time.Hour)},
		"tablet": {URL: jitsiRoom3, Created: now.Add(-time.Hour)},
	}}); err != nil {
		t.Fatal(err)
	}
	// The probe blocks until both rooms are being probed at once; a
	// sequential round would never reach two and time out.
	var mu sync.Mutex
	active := 0
	both := make(chan struct{})
	release := make(chan struct{})
	withJitsi(t, func(ctx context.Context, _ string) error {
		mu.Lock()
		active++
		if active == 2 {
			close(both)
		}
		mu.Unlock()
		select {
		case <-release:
			return &jitsi.ProbeError{Reason: jitsi.ProbeBridge, Err: errors.New("no bridge")}
		case <-ctx.Done():
			return ctx.Err()
		}
	}, 0xab)
	done := make(chan error, 1)
	go func() {
		_, err := s.renewJitsi(now)
		done <- err
	}()
	select {
	case <-both:
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("due rooms were not probed in parallel")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state, _ := s.loadJitsiState()
	for _, name := range []string{"phone", "tablet"} {
		if rs := state.Clients[name]; rs.Alive || rs.Failures != 1 {
			t.Errorf("%s state = %+v, want one failed probe", name, rs)
		}
	}
}

func TestJitsiColdTracking(t *testing.T) {
	withJitsiReady(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"jitsi", jitsiRoom1}); err != nil {
		t.Fatal(err)
	}
	node := serveFakeNode(t, s, "phone")
	probes := 0
	withJitsi(t, func(_ context.Context, url string) error {
		probes++
		if url == jitsiRoom1 {
			return &jitsi.ProbeError{Reason: jitsi.ProbeBridge, Err: errors.New("no bridge")}
		}
		return nil
	}, 0xab)
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.saveJitsiState(jitsiState{Clients: map[string]jitsiRoomState{
		"phone": {URL: jitsiRoom1, Created: now.Add(-time.Hour)},
	}}); err != nil {
		t.Fatal(err)
	}

	// Online, the room is not live: the room is deep-probed once and the
	// cold clock starts.
	node.set(ipc.StatusPayload{Running: true, Connected: true, Links: []ipc.LinkStatus{
		{Name: "mailru", Attached: true, Live: true},
		{Name: "jitsi", Attached: true, Live: false},
	}})
	if _, err := s.renewJitsi(now); err != nil {
		t.Fatal(err)
	}
	state, _ := s.loadJitsiState()
	rs := state.Clients["phone"]
	if !rs.Online || rs.Live || !rs.ColdSince.Equal(now) || probes != 1 {
		t.Errorf("state online/cold = %+v, probes=%d; want online, not live, cold since now, 1 probe", rs, probes)
	}

	// Once the room carries traffic it proves itself: no probe, no clock.
	node.set(ipc.StatusPayload{Running: true, Connected: true, Links: []ipc.LinkStatus{
		{Name: "mailru", Attached: true, Live: true},
		{Name: "jitsi", Attached: true, Live: true},
	}})
	at := now.Add(7 * time.Hour) // past jitsiProbeEvery, but live traffic is proof
	if _, err := s.renewJitsi(at); err != nil {
		t.Fatal(err)
	}
	state, _ = s.loadJitsiState()
	rs = state.Clients["phone"]
	if !rs.Online || !rs.Live || !rs.ColdSince.IsZero() || !rs.Alive || !rs.Checked.Equal(at) {
		t.Errorf("state with a live room = %+v", rs)
	}
	if probes != 1 {
		t.Errorf("probes with live traffic = %d, want 1 (no probe while the room carries traffic)", probes)
	}

	// The client went away: no judgement, the cold clock resets.
	node.set(ipc.StatusPayload{Running: true, Connected: false})
	if _, err := s.renewJitsi(at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	state, _ = s.loadJitsiState()
	if rs := state.Clients["phone"]; rs.Online || !rs.ColdSince.IsZero() {
		t.Errorf("state after the client left = %+v", rs)
	}
}

func TestJitsiDoctor(t *testing.T) {
	withJitsiReady(t)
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
	d.jitsi(s)
	if len(d.findings) != 1 || d.findings[0].Key != "jitsi" || d.findings[0].Msg != "clients.jitsi.none" {
		t.Fatalf("no jitsi clients: %+v", d.findings)
	}

	s = newStore(t)
	if _, err := s.AddDoc("phone", Doc{"jitsi", jitsiRoom1}); err != nil {
		t.Fatal(err)
	}
	d = &doctor{}
	d.jitsi(s)
	if len(d.findings) != 1 || d.findings[0].Msg != "clients.jitsi" || d.findings[0].Level != levelOK {
		t.Fatalf("count only: %+v", d.findings)
	}
	if got := d.findings[0].text(langEN); got != "jitsi: 1 client(s) with a room" {
		t.Errorf("count text = %q", got)
	}

	now := time.Now()
	save := func(rs jitsiRoomState, inst jitsiInstanceState) {
		t.Helper()
		rs.URL = jitsiRoom1
		if err := s.saveJitsiState(jitsiState{
			Clients:   map[string]jitsiRoomState{"phone": rs},
			Instances: map[string]jitsiInstanceState{"meet.mirox.chat": inst},
		}); err != nil {
			t.Fatal(err)
		}
	}

	// A failed probe: warn with the renew command and the reason.
	save(jitsiRoomState{Checked: now, Alive: false, Reason: jitsi.ProbeBridge}, jitsiInstanceState{Checked: now, Alive: false, Reason: jitsi.ProbeBridge})
	d = &doctor{}
	d.jitsi(s)
	f := find(d, "jitsi:phone")
	if f == nil || f.Level != levelWarn || f.Msg != "clients.jitsi.dead" || !strings.Contains(f.text(langEN), "reflux jitsi renew phone") ||
		!strings.Contains(f.text(langEN), jitsi.ProbeBridge) {
		t.Errorf("dead room finding = %+v (text %q)", f, f.text(langEN))
	}

	// A failed replacement is a warning of its own.
	save(jitsiRoomState{Checked: now, Alive: false, Reason: jitsi.ProbeRefused, RenewErr: "create: no instance"},
		jitsiInstanceState{Checked: now, Alive: false, Reason: jitsi.ProbeRefused})
	d = &doctor{}
	d.jitsi(s)
	f = find(d, "jitsi:phone")
	if f == nil || f.Level != levelWarn || f.Msg != "clients.jitsi.renewfailed" {
		t.Errorf("renew failed finding = %+v", f)
	}

	// Online but not heard over the room for 3 h: cold warning.
	save(jitsiRoomState{Checked: now, Alive: true, Online: true, ColdSince: now.Add(-3 * time.Hour)},
		jitsiInstanceState{Checked: now, Alive: true})
	d = &doctor{}
	d.jitsi(s)
	f = find(d, "jitsi-usage:phone")
	if f == nil || f.Level != levelWarn || f.Msg != "clients.jitsi.cold" || !strings.Contains(f.text(langEN), "3h") {
		t.Errorf("cold finding = %+v (text %q)", f, f.text(langEN))
	}

	// Without the carrier in the build the cold check stays quiet.
	jitsiCarrierReady = false
	d = &doctor{}
	d.jitsi(s)
	jitsiCarrierReady = true
	if f := find(d, "jitsi-usage:phone"); f != nil {
		t.Errorf("cold check fired without the carrier: %+v", f)
	}

	// The client is not online: told apart, silent.
	save(jitsiRoomState{Checked: now, Alive: true, Online: false}, jitsiInstanceState{Checked: now, Alive: true})
	d = &doctor{}
	d.jitsi(s)
	f = find(d, "jitsi-usage:phone")
	if f == nil || f.Sig != sigSilent || f.Level != levelOK || f.Msg != "clients.jitsi.offline" {
		t.Errorf("offline finding = %+v", f)
	}
	if warns, fails := count(d.findings); warns != 0 || fails != 0 {
		t.Errorf("offline: warns=%d fails=%d, want 0/0", warns, fails)
	}

	// No instance known alive while some were checked: instance warning.
	save(jitsiRoomState{Checked: now, Alive: true, Online: false}, jitsiInstanceState{Checked: now, Alive: false, Reason: jitsi.ProbeUnreachable})
	d = &doctor{}
	d.jitsi(s)
	if f := find(d, "jitsi-instances"); f == nil || f.Level != levelWarn || f.Msg != "jitsi.instances.none" {
		t.Errorf("instances finding = %+v", f)
	}

	for _, key := range []string{"jitsi", "jitsi:phone", "jitsi-usage:phone", "jitsi-instances"} {
		if got := category(key); got != "nodes" {
			t.Errorf("category(%q) = %q, want nodes", key, got)
		}
	}
}

func TestJitsiStatusInstancesAndCheck(t *testing.T) {
	withJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	var out strings.Builder
	if err := run([]string{"jitsi"}, nil, &out); err != nil {
		t.Fatalf("status without rooms: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "No jitsi rooms") {
		t.Errorf("empty status:\n%s", out.String())
	}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"jitsi", jitsiRoom1}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.saveJitsiState(jitsiState{Clients: map[string]jitsiRoomState{
		"phone": {URL: jitsiRoom1, Created: now.Add(-time.Hour), Checked: now.Add(-time.Hour), Alive: true},
	}}); err != nil {
		t.Fatal(err)
	}
	if err := s.addJitsiRoom(jitsiRoomState{URL: jitsiRoom2, Created: now.Add(-30 * time.Minute), Checked: now.Add(-30 * time.Minute), Alive: true}); err != nil {
		t.Fatal(err)
	}

	withJitsi(t, probeFail(""), 0xab)
	out.Reset()
	if err := run([]string{"jitsi", "status", "--probe"}, nil, &out); err != nil {
		t.Fatalf("status --probe: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "phone  document 2  "+jitsiRoom1) ||
		!strings.Contains(out.String(), "room pool  "+jitsiRoom2) ||
		strings.Count(out.String(), "  probe: alive") != 2 {
		t.Errorf("status after a live probe:\n%s", out.String())
	}
	state, _ := s.loadJitsiState()
	if rs := state.Clients["phone"]; !rs.Alive || rs.Checked.IsZero() || !rs.RetryAt.IsZero() {
		t.Errorf("state after a live probe = %+v", rs)
	}
	pool, _ := s.loadJitsiRooms()
	if len(pool.Rooms) != 1 || !pool.Rooms[0].Alive || pool.Rooms[0].Checked.IsZero() {
		t.Errorf("room pool after a live probe = %+v", pool.Rooms)
	}

	withJitsi(t, probeFail(jitsi.ProbeRefused), 0xab)
	out.Reset()
	if err := run([]string{"jitsi", "status", "--probe"}, nil, &out); err != nil {
		t.Fatalf("status --probe (refused): %v\n%s", err, out.String())
	}
	if strings.Count(out.String(), "probe: not usable (refused)") != 2 {
		t.Errorf("status after a refused probe:\n%s", out.String())
	}
	state, _ = s.loadJitsiState()
	if rs := state.Clients["phone"]; rs.Alive || rs.Reason != jitsi.ProbeRefused {
		t.Errorf("state after a refused probe = %+v", rs)
	}
	if err := run([]string{"jitsi", "bogus"}, nil, nil); err == nil || !strings.Contains(err.Error(), "usage: reflux jitsi") {
		t.Errorf("unknown subcommand: %v", err)
	}

	// instances: the built-in list, then one added from the file first.
	out.Reset()
	if err := run([]string{"jitsi", "instances"}, nil, &out); err != nil {
		t.Fatalf("instances: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "meet.mirox.chat") || !strings.Contains(out.String(), "never checked") {
		t.Errorf("instances output:\n%s", out.String())
	}
	if err := os.MkdirAll(s.jitsiDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, s.jitsiInstancesPath(), "# my hosts\nmeet.custom.example\n")
	list, err := s.jitsiInstanceList()
	if err != nil {
		t.Fatal(err)
	}
	if list[0] != "meet.custom.example" || len(list) != len(jitsiDefaultInstances)+1 {
		t.Errorf("instance list = %v, want the file host first", list)
	}
	var mu sync.Mutex
	var checked []string
	withJitsi(t, func(_ context.Context, url string) error {
		h := jitsiHostOf(url)
		mu.Lock()
		checked = append(checked, h)
		mu.Unlock()
		if h == "meet.custom.example" {
			return &jitsi.ProbeError{Reason: jitsi.ProbeRefused, Err: errors.New("refused")}
		}
		return nil
	}, 0xab)
	out.Reset()
	if err := run([]string{"jitsi", "instances", "--check"}, nil, &out); err != nil {
		t.Fatalf("instances --check: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "meet.custom.example") || !strings.Contains(out.String(), "not usable: refused") {
		t.Errorf("instances --check output:\n%s", out.String())
	}
	if len(checked) != len(list) {
		t.Errorf("checked %v, want every host", checked)
	}
	state, _ = s.loadJitsiState()
	if inst := state.Instances["meet.custom.example"]; inst.Alive || inst.Reason != jitsi.ProbeRefused || inst.Checked.IsZero() {
		t.Errorf("custom instance state = %+v", inst)
	}
	if inst := state.Instances["meet.mirox.chat"]; !inst.Alive || inst.Checked.IsZero() {
		t.Errorf("builtin instance state = %+v", inst)
	}

	// check: one room, its answer and exit status.
	withJitsi(t, probeFail(""), 0xab)
	out.Reset()
	if err := run([]string{"jitsi", "check", jitsiRoom1}, nil, &out); err != nil {
		t.Fatalf("jitsi check: %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), jitsiRoom1+": alive") {
		t.Errorf("check output:\n%s", out.String())
	}
	withJitsi(t, probeFail(jitsi.ProbeBridge), 0xab)
	out.Reset()
	if err := run([]string{"jitsi", "check", jitsiRoom1}, nil, &out); err == nil || !strings.Contains(err.Error(), "bridge") {
		t.Errorf("failed check = %v", err)
	}
	if !strings.Contains(out.String(), "not usable (bridge)") {
		t.Errorf("check failure output:\n%s", out.String())
	}
}

func TestJitsiCheckDocsRenewsAndFastPathLeavesRoomsAlone(t *testing.T) {
	withJitsiReady(t)
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"jitsi", jitsiRoom1}); err != nil {
		t.Fatal(err)
	}
	if err := s.setCupsOff(true); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2027, 1, 2, 12, 0, 0, 0, time.Local)
	if err := s.saveJitsiState(jitsiState{Clients: map[string]jitsiRoomState{
		"phone": {URL: jitsiRoom1, Created: now.Add(-2 * time.Hour)},
	}}); err != nil {
		t.Fatal(err)
	}
	oldIn := runDockerIn
	runDockerIn = func(stdin io.Reader, stdout io.Writer, args ...string) error {
		enc := json.NewEncoder(stdout)
		_ = enc.Encode(map[string]any{"line": 1, "state": "unknown", "error": "no check for mailru documents"})
		_ = enc.Encode(map[string]any{"line": 2, "state": "unknown", "error": "no check for jitsi documents"})
		return nil
	}
	t.Cleanup(func() { runDockerIn = oldIn })
	probes := 0
	withJitsi(t, func(_ context.Context, url string) error {
		probes++
		if url == jitsiRoom1 {
			return &jitsi.ProbeError{Reason: jitsi.ProbeBridge, Err: errors.New("no bridge")}
		}
		return nil
	}, 0xab)

	// The fast path (only != nil) runs every minute for a document a node
	// lost: it must not probe or replace rooms.
	if _, _, err := s.checkClientDocs(now, []string{testURL}); err != nil {
		t.Fatal(err)
	}
	if probes != 0 {
		t.Fatalf("fast path probed the room %d time(s)", probes)
	}
	// The full round's first probe fails; the second (an hour later) makes
	// the room dead and replaces it.
	if _, _, err := s.checkDocs(now); err != nil {
		t.Fatal(err)
	}
	state, _ := s.loadJitsiState()
	if rs := state.Clients["phone"]; rs.Alive || rs.Failures != 1 {
		t.Fatalf("state after first full round = %+v", rs)
	}
	changes, changed, err := s.checkDocs(now.Add(jitsiRetryAfter))
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Error("checkDocs reported no change after renewing a dead room")
	}
	found := false
	for _, ch := range changes {
		if ch.Jitsi && ch.Client == "phone" && ch.New != nil && ch.New.URL == jitsiRoomOn("conf.expressmoney.com") {
			found = true
		}
	}
	if !found {
		t.Errorf("checkDocs changes = %+v, want the jitsi renewal", changes)
	}
	c, _ := s.Get("phone")
	if c.Docs()[1].URL != jitsiRoomOn("conf.expressmoney.com") {
		t.Errorf("client room after checkDocs = %q", c.Docs()[1].URL)
	}
}

func TestJitsiTransportOfAndLabel(t *testing.T) {
	for u, want := range map[string]string{
		jitsiRoom1: "jitsi",
		"https://MEET.MIROX.CHAT/room-0123456789abcdef0123456789abcdef/":  "jitsi",
		"https://meet.riddlerx.org/room-0123456789abcdef0123456789abcdef": "jitsi",
		"https://telemost.yandex.ru/j/88936358186517":                     "telemost",
		"https://cloud.mail.ru/public/Hw4N/auCL457qg":                     "mailru",
		// A custom instance cannot be told from a document link: the owner
		// names the type with --transport jitsi.
		"https://meet.example.org/room-0123456789abcdef0123456789abcdef": "mailru",
	} {
		if got := transportOf(u); got != want {
			t.Errorf("transportOf(%q) = %q, want %q", u, got, want)
		}
	}
	if got := transportLabel(langRU, "jitsi"); got != "🎥 Jitsi" {
		t.Errorf("transportLabel(ru, jitsi) = %q", got)
	}
	if id, args := docChangeMessage(docChange{Jitsi: true, Client: "phone", Err: errors.New("boom")}); id != "docs.jitsi.failed" || args[1] != "boom" {
		t.Errorf("docChangeMessage(failed) = %q %v", id, args)
	}
	if id, args := docChangeMessage(docChange{Jitsi: true, Client: "phone"}); id != "docs.jitsi.renewed" || len(args) != 1 || args[0] != "phone" {
		t.Errorf("docChangeMessage(renewed) = %q %v", id, args)
	}
}

func TestJitsiInstancesFileIsValidated(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if err := os.MkdirAll(s.jitsiDir(), 0o700); err != nil {
		t.Fatal(err)
	}
	writeFile(t, s.jitsiInstancesPath(), "not a host\n")
	if _, err := s.jitsiInstanceList(); err == nil {
		t.Error("a bad line in instances.txt was accepted")
	}
	writeFile(t, s.jitsiInstancesPath(), "# comment\n\n  Meet.Example.ORG  \n")
	list, err := s.jitsiInstanceList()
	if err != nil || list[0] != "meet.example.org" {
		t.Errorf("instances.txt line: %v %v", list, err)
	}
	// A path with no instances file: just the built-in list.
	_ = os.Remove(s.jitsiInstancesPath())
	list, err = s.jitsiInstanceList()
	if err != nil || len(list) != len(jitsiDefaultInstances) {
		t.Errorf("default list = %v, %v", list, err)
	}
	if _, err := os.Stat(filepath.Join(s.jitsiDir(), "instances.txt")); err == nil {
		t.Error("test left instances.txt behind")
	}
}
