package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/cupsonline"
	"github.com/p1neappleXpress/OpenFlux/transport/ipc"
)

// resetCupsUsed forgets which clients used cups.online rooms in this
// process, before and after a test.
func resetCupsUsed(t *testing.T) {
	t.Helper()
	clear := func() {
		cupsUsedCache.Lock()
		cupsUsedCache.m, cupsUsedCache.savedAt = map[string]time.Time{}, time.Time{}
		cupsUsedCache.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

// phoneStatus feeds a node status for phone: online over mail.ru, and
// either in its cups.online rooms too or attached to them without a peer.
func phoneStatus(t *testing.T, s Store, now time.Time, inCups bool) {
	t.Helper()
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	cupsLink := ipc.LinkStatus{Name: "cupsonline", Attached: true, Live: inCups}
	if inCups {
		cupsLink.HeardMs = now.UnixMilli()
	}
	s.markSeen([]string{"phone"}, now)
	s.observeCups(c, ipc.StatusPayload{Connected: true, Links: []ipc.LinkStatus{
		{Name: "mailru", Attached: true, Live: true, HeardMs: now.UnixMilli()},
		cupsLink,
	}}, now)
}

// roomsMaker makes room lists for fakeEgressCheck, numbered, until fail.
func roomsMaker(t *testing.T) (made *int, fail *error) {
	var n int
	var err error
	fakeRooms = func(count int) (string, error) {
		if err != nil {
			return "", err
		}
		n++
		ids := make([]string, count)
		for i := range ids {
			ids[i] = fmt.Sprintf("%08d-0000-4000-8000-%012d", n, i)
		}
		return cupsonline.PackRoomList(ids, fmt.Sprintf("sid-%d", n), time.Now().Add(14*24*time.Hour)), nil
	}
	t.Cleanup(func() { fakeRooms = nil })
	return &n, &err
}

// An active client gets rooms at the check: they take the flows, its
// documents stand by, and the context stays its document.
func TestClientGetsRooms(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	old, err := s.Add("old", "mailru", docB)
	if err != nil {
		t.Fatal(err)
	}
	old.Paused = true
	if err := s.Save(old); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t)
	made, _ := roomsMaker(t)

	changes, changed, err := s.checkDocs(time.Now())
	if err != nil || !changed || len(changes) != 1 || !changes[0].Cups || changes[0].Client != "phone" || changes[0].New == nil {
		t.Fatalf("changes %+v %v %v", changes, changed, err)
	}
	if id, args := docChangeMessage(changes[0]); id != "docs.cups.added" || args[1] != cupsRooms {
		t.Errorf("message %s %v", id, args)
	}
	c, _ := s.Get("phone")
	docs := c.Docs()
	if len(docs) != 2 || !isCups(docs[1]) || roomCount(docs[1].URL) != cupsRooms || c.context() != testURL {
		t.Fatalf("client %+v", c)
	}
	if docPriority(docs, 0) != docsPriority || docPriority(docs, 1) != cupsPriority {
		t.Errorf("priorities %d %d", docPriority(docs, 0), docPriority(docs, 1))
	}
	conf := nodeConf(c)
	for _, want := range []string{"[Transport \"mailru\"]\nType = mailru\nPriority = 50\n", "[Transport \"cupsonline\"]\nType = cupsonline\nPriority = 100\nURL = " + docs[1].URL + "\n", "URL = " + testURL + "\n"} {
		if !strings.Contains(conf, want) {
			t.Errorf("node.conf lacks %q:\n%s", want, conf)
		}
	}
	cfg := shareConfig(c, "0123456789abcdef0123")
	if !cfg.Negotiate || cfg.Context != testURL || len(cfg.Transports) != 2 || cfg.Transports[1].Type != cupsType || cfg.Transports[1].Priority != cupsPriority {
		t.Errorf("link %+v", cfg)
	}
	// One client per check, and none twice.
	if changes, _, _ := s.checkDocs(time.Now()); len(changes) != 0 || *made != 1 {
		t.Errorf("second check: %+v, %d lists made", changes, *made)
	}
	if o, _ := s.Get("old"); o.cupsIndex() >= 0 {
		t.Errorf("a paused client got rooms: %+v", o)
	}
}

// A list with a room gone gets new rooms in its place after two checks,
// never a pool document, and goes to no dead list.
func TestGoneRoomsAreReplaced(t *testing.T) {
	resetSeen(t)
	resetCupsUsed(t)
	s := Store{Root: t.TempDir()}
	writeFile(t, s.poolPath(), "mailru "+docC+"\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"mailru", docB}); err != nil {
		t.Fatal(err)
	}
	roomsMaker(t)
	fakeEgressCheck(t)
	now := time.Now().Truncate(time.Second)
	s.checkDocs(now)
	c, _ := s.Get("phone")
	old := c.Docs()[c.cupsIndex()]

	phoneStatus(t, s, now, true)
	fakeEgressCheck(t, old.URL)
	changes, changed, err := s.checkDocs(now)
	if err != nil || !changed || len(changes) != 1 {
		t.Fatalf("changes %+v %v %v", changes, changed, err)
	}
	ch := changes[0]
	if !ch.Cups || ch.Doc.URL != old.URL || ch.New == nil || ch.Err != nil {
		t.Errorf("change %+v", ch)
	}
	if id, _ := docChangeMessage(ch); id != "docs.cups.replaced" {
		t.Errorf("message %s", id)
	}
	c, _ = s.Get("phone")
	docs := c.Docs()
	if len(docs) != 3 || docs[2].URL != ch.New.URL || docs[2].URL == old.URL || docs[1].URL != docB {
		t.Errorf("documents after: %+v", docs)
	}
	st, _ := s.loadDocsState()
	if len(st.Docs) != 0 || st.Suspect[old.URL] != 0 {
		t.Errorf("the gone rooms in the state: %+v", st)
	}
	if d, err := s.freeDoc(c); err != nil || d.URL != docC {
		t.Errorf("the pool document was taken: %+v %v", d, err)
	}
}

// When cups.online makes no rooms, the gone list goes and the channel
// stays on mail.ru; the next tries wait cupsRetry, the doctor says why.
func TestNoRoomsFromCups(t *testing.T) {
	resetSeen(t)
	resetCupsUsed(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	made, fail := roomsMaker(t)
	calls := fakeEgressCheck(t)
	now := time.Now().Truncate(time.Second)
	s.checkDocs(now)
	c, _ := s.Get("phone")
	old := c.Docs()[c.cupsIndex()]

	*fail = errors.New("could not create any room: GET room status 429")
	phoneStatus(t, s, now, true)
	fakeEgressCheck(t, old.URL)
	changes, changed, err := s.checkDocs(now)
	if err != nil || !changed || len(changes) != 1 || changes[0].New != nil || changes[0].Err == nil {
		t.Fatalf("changes %+v %v %v", changes, changed, err)
	}
	if id, _ := docChangeMessage(changes[0]); id != "docs.cups.dropped" {
		t.Errorf("message %s", id)
	}
	if c, _ := s.Get("phone"); len(c.Docs()) != 1 || c.URL != testURL || c.NoCups {
		t.Errorf("client after: %+v", c)
	}
	// Within the hour nobody asks again: neither that check, for the
	// client now without rooms, nor the later ones.
	calls = fakeEgressCheck(t)
	if changes, _, _ := s.checkDocs(now.Add(30 * time.Minute)); len(changes) != 0 {
		t.Errorf("within the hour: %+v", changes)
	}
	for _, c := range *calls {
		if strings.Contains(c, "create-rooms") {
			t.Errorf("rooms asked for within the hour: %v", *calls)
		}
	}
	d := &doctor{}
	d.cups(s)
	if len(d.findings) != 1 || d.findings[0].Msg != "cups.failing" || d.findings[0].Level != levelWarn {
		t.Errorf("doctor %+v", d.findings)
	}
	*fail = nil
	changes, _, _ = s.checkDocs(now.Add(cupsRetry + time.Minute))
	if len(changes) != 1 || !changes[0].Cups || changes[0].New == nil || *made != 2 {
		t.Errorf("after the hour: %+v (%d made)", changes, *made)
	}
	d = &doctor{}
	if d.cups(s); len(d.findings) != 0 {
		t.Errorf("doctor after rooms were made: %+v", d.findings)
	}
}

// Sets that cups.online deletes right after they were made while a client
// was online are not asked for again: after cupsQuickLimit of them in a row
// the making pauses, the client goes on over its documents, the doctor says
// why, and rooms the owner asks for by hand still go.
func TestFreshCupDeathsPauseRooms(t *testing.T) {
	resetSeen(t)
	resetCupsUsed(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	made, _ := roomsMaker(t)
	calls := fakeEgressCheck(t)
	now := time.Now().Truncate(time.Second)
	if changes, _, err := s.checkDocs(now); err != nil || len(changes) != 1 || changes[0].New == nil {
		t.Fatalf("rooms: %+v %v", changes, err)
	}
	c, _ := s.Get("phone")
	dead := c.Docs()[c.cupsIndex()]
	phoneStatus(t, s, now, true)

	// The set is gone two minutes after it was made: the first quick death
	// still gets new rooms.
	fakeEgressCheck(t, dead.URL)
	if changes, _, err := s.checkDocs(now.Add(2 * time.Minute)); err != nil || len(changes) != 1 || changes[0].New == nil {
		t.Fatalf("second set: %+v %v", changes, err)
	}
	c, _ = s.Get("phone")
	dead = c.Docs()[c.cupsIndex()]
	phoneStatus(t, s, now.Add(2*time.Minute), true)

	// The next one too: the pause, no new rooms, the client keeps its
	// documents.
	*calls = nil
	fakeEgressCheck(t, dead.URL)
	changes, changed, err := s.checkDocs(now.Add(4 * time.Minute))
	if err != nil || !changed || len(changes) != 1 || changes[0].New != nil || changes[0].Err == nil {
		t.Fatalf("pause: %+v %v %v", changes, changed, err)
	}
	if id, _ := docChangeMessage(changes[0]); id != "docs.cups.dropped" {
		t.Errorf("message %s", id)
	}
	for _, call := range *calls {
		if strings.Contains(call, "create-rooms") {
			t.Errorf("rooms asked for while paused: %v", *calls)
		}
	}
	if *made != 2 {
		t.Errorf("sets made: %d", *made)
	}
	st, _ := s.loadDocsState()
	if st.Cups.Quick != cupsQuickLimit || !st.Cups.Paused.After(now.Add(cupsPause-time.Hour)) {
		t.Errorf("state %+v", st.Cups)
	}
	d := &doctor{}
	d.cups(s)
	if len(d.findings) != 1 || d.findings[0].Msg != "cups.paused" || d.findings[0].Level != levelWarn {
		t.Errorf("doctor %+v", d.findings)
	}

	// The pause holds for the checks in it, rooms or not.
	*calls = nil
	if changes, _, _ := s.checkDocs(now.Add(cupsPause - time.Minute)); len(changes) != 0 {
		t.Errorf("within the pause: %+v", changes)
	}
	for _, call := range *calls {
		if strings.Contains(call, "create-rooms") {
			t.Errorf("rooms asked for within the pause: %v", *calls)
		}
	}

	// Rooms the owner asks for by hand still go, and clear the pause.
	c, err = cupsNow(s, "phone", now.Add(time.Hour))
	if err != nil || c.cupsIndex() < 0 || *made != 3 {
		t.Fatalf("by hand: %+v %v (%d made)", c, err, *made)
	}
	if st, _ := s.loadDocsState(); !st.Cups.Paused.IsZero() {
		t.Errorf("the pause stayed: %+v", st.Cups)
	}
}

// Sets that go while no client is online (cups.online clears rooms nobody
// is in, every morning around 05:00 UTC) are no quick deaths and do not
// pause the making: no rooms are asked for while the client stays offline,
// and the next check after it connects gives it rooms.
func TestUnusedRoomDeathsDoNotPause(t *testing.T) {
	resetSeen(t)
	resetCupsUsed(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	made, _ := roomsMaker(t)
	fakeEgressCheck(t)
	now := time.Now().Truncate(time.Second)
	if changes, _, err := s.checkDocs(now); err != nil || len(changes) != 1 || changes[0].New == nil {
		t.Fatalf("rooms: %+v %v", changes, err)
	}
	c, _ := s.Get("phone")
	dead := c.Docs()[c.cupsIndex()]

	// The set is gone 15 minutes later, the client offline the whole time:
	// no quick death and no pause; the dead list goes and no rooms are
	// asked for.
	calls := fakeEgressCheck(t, dead.URL)
	changes, changed, err := s.checkDocs(now.Add(15 * time.Minute))
	if err != nil || !changed || len(changes) != 1 || changes[0].New != nil || changes[0].Err == nil {
		t.Fatalf("unused death: %+v %v %v", changes, changed, err)
	}
	if id, _ := docChangeMessage(changes[0]); id != "docs.cups.idle" {
		t.Errorf("message %s", id)
	}
	for _, call := range *calls {
		if strings.Contains(call, "create-rooms") {
			t.Errorf("rooms asked for while the client is offline: %v", *calls)
		}
	}
	if c, _ := s.Get("phone"); c.cupsIndex() >= 0 {
		t.Errorf("the client kept dead rooms: %+v", c)
	}
	st, _ := s.loadDocsState()
	if st.Cups.Quick != 0 || !st.Cups.Paused.IsZero() || st.Cups.Unused.IsZero() {
		t.Errorf("cups state %+v", st.Cups)
	}
	d := &doctor{}
	d.cups(s)
	if len(d.findings) != 0 {
		t.Errorf("doctor %+v", d.findings)
	}

	// While the client stays offline the checks ask for nothing.
	calls = fakeEgressCheck(t)
	for _, at := range []time.Time{now.Add(30 * time.Minute), now.Add(45 * time.Minute)} {
		if changes, _, err := s.checkDocs(at); err != nil || len(changes) != 0 {
			t.Errorf("check at %v: %+v %v", at, changes, err)
		}
	}
	for _, call := range *calls {
		if strings.Contains(call, "create-rooms") {
			t.Errorf("rooms asked for while the client is offline: %v", *calls)
		}
	}
	if *made != 1 {
		t.Errorf("sets made while the client was offline: %d", *made)
	}

	// The client is back: the next check gives it rooms and clears Unused.
	fakeEgressCheck(t)
	online := now.Add(50 * time.Minute)
	s.markSeen([]string{"phone"}, online)
	changes, _, err = s.checkDocs(online.Add(time.Minute))
	if err != nil || len(changes) != 1 || !changes[0].Cups || changes[0].New == nil {
		t.Fatalf("rooms once online: %+v %v", changes, err)
	}
	st, _ = s.loadDocsState()
	if st.Cups.Quick != 0 || !st.Cups.Paused.IsZero() || !st.Cups.Unused.IsZero() || *made != 2 {
		t.Errorf("cups state %+v (%d made)", st.Cups, *made)
	}
	if c, _ := s.Get("phone"); c.cupsIndex() < 0 || len(c.Docs()) != 2 {
		t.Errorf("client after: %+v", c)
	}
}

// A client online over other carriers without ever entering its cups
// rooms is not using them: rooms gone after that are idle, not a quick
// death and no pause; new rooms wait cupsIdleRetry after the death.
func TestOnlineOutsideCupsIsIdle(t *testing.T) {
	resetSeen(t)
	resetCupsUsed(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	made, _ := roomsMaker(t)
	fakeEgressCheck(t)
	now := time.Now().Truncate(time.Second)
	if changes, _, err := s.checkDocs(now); err != nil || len(changes) != 1 || changes[0].New == nil {
		t.Fatalf("rooms: %+v %v", changes, err)
	}
	// The client is online over mail.ru the whole time, never in the rooms.
	phoneStatus(t, s, now, false)
	phoneStatus(t, s, now.Add(15*time.Minute), false)
	c, _ := s.Get("phone")
	dead := c.Docs()[c.cupsIndex()]

	calls := fakeEgressCheck(t, dead.URL)
	changes, changed, err := s.checkDocs(now.Add(15 * time.Minute))
	if err != nil || !changed || len(changes) != 1 || changes[0].New != nil || changes[0].Err == nil {
		t.Fatalf("idle death: %+v %v %v", changes, changed, err)
	}
	if id, _ := docChangeMessage(changes[0]); id != "docs.cups.idle" {
		t.Errorf("message %s", id)
	}
	for _, call := range *calls {
		if strings.Contains(call, "create-rooms") {
			t.Errorf("rooms asked for on an idle death: %v", *calls)
		}
	}
	if c, _ := s.Get("phone"); c.cupsIndex() >= 0 {
		t.Errorf("the client kept dead rooms: %+v", c)
	}
	st, _ := s.loadDocsState()
	if st.Cups.Quick != 0 || !st.Cups.Paused.IsZero() || st.Cups.Unused.IsZero() || st.Cups.IdleUntil.IsZero() {
		t.Errorf("cups state %+v", st.Cups)
	}
	d := &doctor{}
	d.cups(s)
	if len(d.findings) != 0 {
		t.Errorf("doctor %+v", d.findings)
	}

	// Online on other carriers within the idle retry: no new rooms asked.
	calls = fakeEgressCheck(t)
	for _, at := range []time.Time{now.Add(30 * time.Minute), now.Add(60 * time.Minute)} {
		phoneStatus(t, s, at, false)
		if changes, _, err := s.checkDocs(at); err != nil || len(changes) != 0 {
			t.Errorf("check at %v: %+v %v", at, changes, err)
		}
	}
	for _, call := range *calls {
		if strings.Contains(call, "create-rooms") {
			t.Errorf("rooms asked for within the idle retry: %v", *calls)
		}
	}
	if *made != 1 {
		t.Errorf("sets made within the idle retry: %d", *made)
	}

	// After the retry the rooms are made again and the state is cleared.
	at := now.Add(15*time.Minute + cupsIdleRetry + time.Minute)
	fakeEgressCheck(t)
	phoneStatus(t, s, at, false)
	changes, changed, err = s.checkDocs(at)
	if err != nil || !changed || len(changes) != 1 || !changes[0].Cups || changes[0].New == nil {
		t.Fatalf("rooms after the idle retry: %+v %v %v", changes, changed, err)
	}
	st, _ = s.loadDocsState()
	if st.Cups.Quick != 0 || !st.Cups.Paused.IsZero() || !st.Cups.IdleUntil.IsZero() || *made != 2 {
		t.Errorf("cups state after retry %+v (%d made)", st.Cups, *made)
	}
}

// Node status separates the carriers: a peer attached to the cups rooms
// without being heard in them is not using them; a heard one is.
func TestCupsUsedFromNodeStatus(t *testing.T) {
	resetCupsUsed(t)
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.addCups("phone", Doc{cupsType, cupsonline.PackRoomList(testRooms, "s", time.Now().Add(24*time.Hour))}); err != nil {
		t.Fatal(err)
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 28, 14, 0, 0, 0, time.UTC)
	s.observeCups(c, ipc.StatusPayload{Connected: true, Links: []ipc.LinkStatus{
		{Name: "mailru", Attached: true, Live: true, HeardMs: now.UnixMilli()},
		{Name: "cupsonline", Attached: true},
	}}, now)
	if got := s.lastCupsUsed()["phone"]; !got.IsZero() {
		t.Errorf("cups used without a heard peer: %v", got)
	}

	s.observeCups(c, ipc.StatusPayload{Connected: true, Links: []ipc.LinkStatus{
		{Name: "mailru", Attached: true, Live: true, HeardMs: now.UnixMilli()},
		{Name: "cupsonline", Attached: true, Live: true, HeardMs: now.Add(-time.Minute).UnixMilli()},
	}}, now)
	if got := s.lastCupsUsed()["phone"]; !got.Equal(now.Add(-time.Minute)) {
		t.Errorf("cups used at %v, want %v", got, now.Add(-time.Minute))
	}
	if !s.cupsUsedSince("phone", now.Add(-2*time.Minute)) {
		t.Errorf("cupsUsedSince before the heard time is false")
	}
	if s.cupsUsedSince("phone", now) {
		t.Errorf("cupsUsedSince after the heard time is true")
	}
	cupsUsedCache.Lock()
	cupsUsedCache.m, cupsUsedCache.savedAt = map[string]time.Time{}, time.Time{}
	cupsUsedCache.Unlock()
	if got := s.readCupsUsed()["phone"]; !got.Equal(now.Add(-time.Minute)) {
		t.Errorf("cups-used.json has %v, want %v", got, now.Add(-time.Minute))
	}
	if got := s.lastCupsUsed()["phone"]; !got.Equal(now.Add(-time.Minute)) {
		t.Errorf("lastCupsUsed after the cache was cleared has %v, want %v", got, now.Add(-time.Minute))
	}
}

// Rooms the owner takes away stay away and never go to the pool; cups
// add gives them back. With rooms off, nobody gets new ones.
func TestOwnerTakesRoomsAway(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	roomsMaker(t)
	fakeEgressCheck(t)
	now := time.Now()
	s.checkDocs(now)
	c, _ := s.Get("phone")
	rooms := c.Docs()[c.cupsIndex()]
	if c, err := s.TakeDoc("phone", c.cupsIndex()); err != nil || !c.NoCups || len(c.Docs()) != 1 {
		t.Fatalf("take: %+v %v", c, err)
	}
	if docs, _ := s.pool(); len(docs) != 0 {
		t.Errorf("rooms in the pool: %+v", docs)
	}
	if st, _ := s.loadDocsState(); st.Docs[rooms.URL] != nil {
		t.Errorf("rooms in quarantine: %+v", st.Docs)
	}
	if changes, _, _ := s.checkDocs(now); len(changes) != 0 {
		t.Errorf("rooms came back on their own: %+v", changes)
	}
	if c, err := cupsNow(s, "phone", now); err != nil || c.NoCups || c.cupsIndex() < 0 {
		t.Errorf("cups add: %+v %v", c, err)
	}

	if err := s.setCupsOff(true); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("tablet", "mailru", docB); err != nil {
		t.Fatal(err)
	}
	if changes, _, _ := s.checkDocs(now); len(changes) != 0 {
		t.Errorf("rooms while off: %+v", changes)
	}
}

// Backups are counted without the rooms: a client with rooms gets its
// documents up to docsWithCups, not further.
func TestBackupsBesideRooms(t *testing.T) {
	s := Store{Root: t.TempDir()}
	writeFile(t, s.poolPath(), "mailru "+docB+"\nmailru "+docC+"\nmailru https://cloud.mail.ru/public/DDDD/dddd\nmailru https://cloud.mail.ru/public/EEEE/eeee\nmailru https://cloud.mail.ru/public/FFFF/ffff\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	roomsMaker(t)
	fakeEgressCheck(t)
	if _, err := cupsNow(s, "phone", time.Now()); err != nil {
		t.Fatal(err)
	}
	changes, _, err := s.checkDocs(time.Now())
	if err != nil || len(changes) != 1 || !changes[0].Backup || changes[0].Doc.URL != docB {
		t.Fatalf("changes %+v %v", changes, err)
	}
	c, _ := s.Get("phone")
	if names := carrierNames(c.Docs()); strings.Join(names, ",") != "mailru,cupsonline,mailru-2" {
		t.Errorf("carriers %v", names)
	}
	// A pool with plenty to spare gives a third document beside rooms,
	// but never a fourth.
	changes, _, err = s.checkDocs(time.Now())
	if err != nil || len(changes) != 1 || !changes[0].Backup || changes[0].Doc.URL != docC {
		t.Fatalf("third document beside rooms: %+v %v", changes, err)
	}
	c, _ = s.Get("phone")
	if names := carrierNames(c.Docs()); strings.Join(names, ",") != "mailru,cupsonline,mailru-2,mailru-3" {
		t.Errorf("carriers %v", names)
	}
	if changes, _, _ := s.checkDocs(time.Now()); len(changes) != 0 {
		t.Errorf("a fourth document beside rooms: %+v", changes)
	}
}

// clientWithRooms is an active client with a document and the rooms list.
func clientWithRooms(t *testing.T, s Store, list string) {
	t.Helper()
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.addCups("phone", Doc{cupsType, list}); err != nil {
		t.Fatal(err)
	}
}

func cupsURL(t *testing.T, s Store) string {
	t.Helper()
	c, err := s.Get("phone")
	if err != nil || c.cupsIndex() < 0 {
		t.Fatalf("client %+v %v", c, err)
	}
	return c.Docs()[c.cupsIndex()].URL
}

var testRooms = []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}

// Rooms get new ones while their session still works, cupsRenewBefore it
// expires; until then they are left alone, and when cups.online makes none
// the old ones stay.
func TestRoomsRenewedBeforeTheirSessionExpires(t *testing.T) {
	s := Store{Root: t.TempDir()}
	now := time.Now()
	list := cupsonline.PackRoomList(testRooms, "old", now.Add(cupsRenewBefore+time.Hour))
	clientWithRooms(t, s, list)
	writeFile(t, s.poolPath(), "mailru "+docB+"\n")
	fakeEgressCheck(t)
	made, fail := roomsMaker(t)

	s.checkDocs(now) // gives the client its backup
	if changes, _, err := s.checkDocs(now); len(changes) != 0 || err != nil || *made != 0 {
		t.Fatalf("session good for longer: %+v %v, %d made", changes, err, *made)
	}
	later := now.Add(2 * time.Hour)
	*fail = errors.New("cups.online said no")
	if changes, _, _ := s.checkDocs(later); len(changes) != 0 || cupsURL(t, s) != list {
		t.Fatalf("no new rooms: %+v, the list is now %q", changes, cupsURL(t, s))
	}
	*fail = nil
	later = later.Add(cupsRetry)
	changes, changed, err := s.checkDocs(later)
	if err != nil || !changed || len(changes) != 1 {
		t.Fatalf("renewal: %+v %v %v", changes, changed, err)
	}
	ch := changes[0]
	if !ch.Cups || ch.Doc.URL != list || ch.New == nil || ch.Err != nil || !strings.Contains(ch.Reason, "expires") {
		t.Fatalf("change %+v", ch)
	}
	if id, _ := docChangeMessage(ch); id != "docs.cups.replaced" {
		t.Errorf("message %s", id)
	}
	if got := cupsURL(t, s); got != ch.New.URL {
		t.Fatalf("the client has %q, want the new list", got)
	}
	if changes, _, _ := s.checkDocs(later); len(changes) != 0 {
		t.Fatalf("renewed twice: %+v", changes)
	}
}

// A list from before sessions can't get anyone in: it gets new rooms.
func TestRoomsWithoutSessionAreRenewed(t *testing.T) {
	s := Store{Root: t.TempDir()}
	list := transport.PackRooms(testRooms, true)
	clientWithRooms(t, s, list)
	fakeEgressCheck(t)
	roomsMaker(t)
	changes, _, err := s.checkDocs(time.Now())
	var renewed *docChange
	for i := range changes {
		if changes[i].Cups {
			renewed = &changes[i]
		}
	}
	if err != nil || renewed == nil || renewed.Doc.URL != list || renewed.New == nil || !strings.Contains(renewed.Reason, "no session") {
		t.Fatalf("changes %+v %v", changes, err)
	}
	if roomCount(cupsURL(t, s)) != cupsRooms {
		t.Fatalf("the client has %q", cupsURL(t, s))
	}
}

// v4List packs rooms with their session the way the tool did before the
// server's cursor limits (v5): the v4 wire carried coordinates over 65535
// and cups.online deletes those rooms.
func v4List(t *testing.T, ids []string, until time.Time) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"v": 4, "rooms": ids, "sid": "old-session", "until": until.Unix()})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(raw)
}

// A v4 list still carries its session, but its calls go over the server's
// cursor limits and the server deletes the rooms, so they are replaced
// while the session lasts; the new list is v5.
func TestOldFormatRoomsAreRenewed(t *testing.T) {
	s := Store{Root: t.TempDir()}
	clientWithRooms(t, s, v4List(t, testRooms, time.Now().Add(48*time.Hour)))
	fakeEgressCheck(t)
	made, _ := roomsMaker(t)
	changes, _, err := s.checkDocs(time.Now())
	var renewed *docChange
	for i := range changes {
		if changes[i].Cups {
			renewed = &changes[i]
		}
	}
	if err != nil || renewed == nil || !strings.Contains(renewed.Reason, "old format") {
		t.Fatalf("changes %+v %v", changes, err)
	}
	if *made != 1 {
		t.Fatalf("made rooms %d times", *made)
	}
	if l, err := cupsonline.ParseRoomList(cupsURL(t, s)); err != nil || l.Version != 5 {
		t.Fatalf("the client got %q (%+v, %v), want the current v5 format", cupsURL(t, s), l, err)
	}
}

// An egress from before the v5 list makes v4 lists too: they are refused
// rather than handed out, and the doctor says to update.
func TestOldFormatEgressRoomsAreRefused(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t)
	fakeRooms = func(n int) (string, error) {
		return v4List(t, testRooms, time.Now().Add(14*24*time.Hour)), nil
	}
	t.Cleanup(func() { fakeRooms = nil })
	if changes, _, _ := s.checkDocs(time.Now()); len(changes) != 0 {
		t.Fatalf("changes %+v", changes)
	}
	if c, _ := s.Get("phone"); c.cupsIndex() >= 0 {
		t.Fatalf("the client got old-format rooms: %+v", c)
	}
	st, _ := s.loadDocsState()
	if !strings.Contains(st.Cups.Error, "old format") || !strings.Contains(st.Cups.Error, "update the images") {
		t.Fatalf("cups state %+v", st.Cups)
	}
}

// An egress too old to give its rooms' session makes rooms nobody can
// enter: they are not handed out, and the doctor says to update.
func TestOldEgressRoomsAreRefused(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t)
	fakeRooms = func(n int) (string, error) { return transport.PackRooms(testRooms[:1], true), nil }
	t.Cleanup(func() { fakeRooms = nil })
	if changes, _, _ := s.checkDocs(time.Now()); len(changes) != 0 {
		t.Fatalf("changes %+v", changes)
	}
	if c, _ := s.Get("phone"); c.cupsIndex() >= 0 {
		t.Fatalf("the client got rooms without a session: %+v", c)
	}
	st, _ := s.loadDocsState()
	if !strings.Contains(st.Cups.Error, "update the images") {
		t.Fatalf("cups state %+v", st.Cups)
	}
}
