package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeRooms answers the egress's create-rooms in fakeEgressCheck: nil
// makes none, as in the tests that are not about rooms.
var fakeRooms func(n int) (string, error)

// fakeEgressCheck answers check-docs: the links in dead are dead, the rest
// open; and create-rooms (fakeRooms). It records whether a link ever went
// into the arguments.
func fakeEgressCheck(t *testing.T, dead ...string) *[]string {
	var calls []string
	old := runDockerIn
	runDockerIn = func(stdin io.Reader, stdout io.Writer, args ...string) error {
		call := strings.Join(args, " ")
		calls = append(calls, call)
		if strings.Contains(call, "http") {
			t.Errorf("a document link in the docker arguments: %s", call)
		}
		if n, ok := strings.CutPrefix(call, "exec reflux-egress reflux-egress create-rooms "); ok {
			r := map[string]any{"rooms": 0, "error": "no rooms in this test"}
			if fakeRooms != nil {
				count, _ := strconv.Atoi(n)
				if list, err := fakeRooms(count); err != nil {
					r["error"] = err.Error()
				} else {
					r = map[string]any{"list": list, "rooms": roomCount(list)}
				}
			}
			return json.NewEncoder(stdout).Encode(r)
		}
		if call != "exec -i reflux-egress reflux-egress check-docs" {
			return fmt.Errorf("unexpected docker %s", call)
		}
		b, _ := io.ReadAll(stdin)
		for i, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			v := map[string]any{"line": i + 1, "state": "ok"}
			for _, d := range dead {
				if strings.HasSuffix(line, " "+d) {
					v["state"], v["error"] = "dead", "API returned status 404"
				}
			}
			json.NewEncoder(stdout).Encode(v)
		}
		return nil
	}
	t.Cleanup(func() { runDockerIn = old })
	return &calls
}

// A client's document that stops opening is replaced from the pool after
// two checks in a row, not after one, and goes to the dead list.
func TestDeadDocumentIsReplaced(t *testing.T) {
	s := Store{Root: t.TempDir()}
	writeFile(t, s.poolPath(), "mailru "+docB+"\nmailru "+docC+"\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t, testURL)
	now := time.Now()

	// The first check finds one bad answer, which is not enough, and
	// gives the single-document client a backup.
	changes, changed, err := s.checkDocs(now)
	if err != nil || len(changes) != 1 || !changes[0].Backup || changes[0].Doc.URL != docB || !changed {
		t.Fatalf("first check: %+v %v %v", changes, changed, err)
	}
	changes, changed, err = s.checkDocs(now.Add(docCheckEvery))
	if err != nil || len(changes) != 1 || !changed {
		t.Fatalf("second check: %+v %v %v", changes, changed, err)
	}
	ch := changes[0]
	if ch.Backup || ch.Client != "phone" || ch.New == nil || ch.New.URL != docC || ch.Err != nil || ch.Reason == "" {
		t.Errorf("change %+v", ch)
	}
	c, _ := s.Get("phone")
	if c.URL != docB || len(c.Docs()) != 2 || c.Docs()[1].URL != docC || c.context() != testURL {
		t.Errorf("client after: %+v (the backup moves up, the context stays the first document)", c)
	}
	st, _ := s.loadDocsState()
	if d := st.Docs[testURL]; d == nil || d.State != stateDead || d.Client != "phone" {
		t.Errorf("dead list: %+v", st.Docs)
	}
	if d, err := s.freeDoc(c); err == nil {
		t.Errorf("a free document left: %+v", d)
	}
	if msg, _ := docChangeMessage(ch); msg != "docs.dead.replaced" {
		t.Errorf("message %s", msg)
	}
}

// Without a free document, a dead backup goes and the client keeps its
// working one; a dead only document stays, and the owner hears why.
func TestDeadDocumentWithoutAFreeOne(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{"mailru", docB}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("tablet", "mailru", docC); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t, docB, docC)
	now := time.Now()
	s.checkDocs(now)
	changes, changed, err := s.checkDocs(now)
	if err != nil || len(changes) != 2 || !changed {
		t.Fatalf("changes %+v %v %v", changes, changed, err)
	}
	for _, ch := range changes {
		switch ch.Client {
		case "phone":
			if ch.New != nil || ch.Err != nil {
				t.Errorf("phone %+v", ch)
			}
			if c, _ := s.Get("phone"); len(c.Docs()) != 1 || c.URL != testURL {
				t.Errorf("phone keeps its working document: %+v", c)
			}
			if m, _ := docChangeMessage(ch); m != "docs.dead.dropped" {
				t.Errorf("phone message %s", m)
			}
		case "tablet":
			if ch.New != nil || ch.Err == nil {
				t.Errorf("tablet %+v", ch)
			}
			if c, _ := s.Get("tablet"); c.URL != docC {
				t.Errorf("tablet lost its only document: %+v", c)
			}
			if m, _ := docChangeMessage(ch); m != "docs.dead.nofree" {
				t.Errorf("tablet message %s", m)
			}
		}
	}
}

// A free pool document that died is not handed out; checked again and
// open, it comes back after the quarantine.
func TestDeadPoolDocumentAndRecheck(t *testing.T) {
	s := Store{Root: t.TempDir()}
	writeFile(t, s.poolPath(), "mailru "+docB+"\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t, docB)
	now := time.Now()
	s.checkDocs(now)
	if changes, _, _ := s.checkDocs(now); len(changes) != 1 || changes[0].Client != "" {
		t.Fatalf("changes %+v", changes)
	}
	c, _ := s.Get("phone")
	if _, err := s.freeDoc(c); err == nil {
		t.Error("a dead document handed out")
	}
	if back, still, err := s.recheckDead(nil, now); err != nil || back != 0 || still != 1 {
		t.Errorf("still dead: %d %d %v", back, still, err)
	}

	fakeEgressCheck(t)
	if back, still, err := s.recheckDead([]string{docB}, now); err != nil || back != 1 || still != 0 {
		t.Fatalf("recheck: %d %d %v", back, still, err)
	}
	st, _ := s.loadDocsState()
	if d := st.Docs[docB]; d == nil || d.State != stateQuarantine || !d.Until.Equal(now.Add(docQuarantine)) {
		t.Fatalf("after the recheck %+v", st.Docs[docB])
	}
	if _, err := s.freeDoc(c); err == nil {
		t.Error("handed out during the quarantine")
	}
	if st.blocked(docB, now.Add(docQuarantine+time.Minute)) {
		t.Error("still blocked after the quarantine")
	}
	if len(st.deadDocs()) != 0 {
		t.Errorf("dead list %+v", st.deadDocs())
	}
}

// A revoked client's documents go back to the pool after the quarantine.
func TestRevokeQuarantinesDocuments(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if _, err := s.Revoke("phone", now); err != nil {
		t.Fatal(err)
	}
	pool, _ := s.poolStatus()
	if len(pool) != 1 || pool[0].URL != testURL || pool[0].free() || pool[0].State == nil || pool[0].State.State != stateQuarantine {
		t.Errorf("pool after revoke %+v", pool)
	}
}

// The bot's documents screen lists the dead ones, and its button checks
// one again.
func TestBotPoolScreen(t *testing.T) {
	s, f, owner, cb := bots(t)
	owner.clientBot = cb
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	c, _ := s.Get("phone")
	c.Telegram = &TGAccount{ID: 101, Username: "dima"}
	s.Save(c)
	writeFile(t, s.poolPath(), "mailru "+docB+"\nmailru "+docC+"\n")
	fakeEgressCheck(t, testURL)
	now := time.Now()
	owner.docsTick(now)
	owner.docsTick(now.Add(docCheckEvery))
	var told []string
	for _, m := range f.to(42) {
		told = append(told, m.Text)
	}
	if !strings.Contains(strings.Join(told, "\n"), "больше не открывается") {
		t.Errorf("owner not told: %q", told)
	}
	var toClient []string
	for _, m := range f.to(101) {
		toClient = append(toClient, m.Text)
	}
	if len(toClient) != 0 || f.photoCount() != 0 {
		t.Errorf("the client bot told the person about the changed link: %q", toClient)
	}
	sc := owner.poolScreen()
	kb, _ := json.Marshal(sc.kb)
	if !strings.Contains(sc.text, testURL) || !strings.Contains(sc.text, "был у phone") || !strings.Contains(string(kb), `"pk:`+docKey(testURL)+`"`) {
		t.Errorf("screen:\n%s\n%s", sc.text, kb)
	}
	fakeEgressCheck(t)
	sc = owner.poolPress("pk", docKey(testURL))
	if !strings.Contains(sc.text, "Ожили: 1") || strings.Contains(sc.text, "<code>"+testURL) {
		t.Errorf("after the recheck:\n%s", sc.text)
	}
}

// reflux pool lists the states, and pool check / recheck act on them.
func TestPoolCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	writeFile(t, s.poolPath(), "mailru "+docB+"\nmailru "+docC+"\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t, docC)
	var out strings.Builder
	for i := 0; i < 2; i++ {
		out.Reset()
		if err := run([]string{"pool", "check"}, strings.NewReader(""), &out); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(out.String(), "no longer opens") {
		t.Errorf("check:\n%s", out.String())
	}
	out.Reset()
	if err := run([]string{"pool"}, strings.NewReader(""), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Dead (reflux pool recheck") || !strings.Contains(out.String(), "0 of 2 free") {
		t.Errorf("pool:\n%s", out.String())
	}
	fakeEgressCheck(t)
	out.Reset()
	if err := run([]string{"pool", "recheck"}, strings.NewReader(""), &out); err != nil || !strings.Contains(out.String(), "Back: 1") {
		t.Errorf("recheck: %v\n%s", err, out.String())
	}
}

// Backups go to active clients with one document only, from documents
// that passed their last check.
func TestEnsureBackups(t *testing.T) {
	s := Store{Root: t.TempDir()}
	writeFile(t, s.poolPath(), "mailru "+docB+"\nmailru "+docC+"\n")
	for _, n := range []string{"phone", "paused"} {
		url := testURL
		if n == "paused" {
			url = "https://cloud.mail.ru/public/PPPP/pppp"
		}
		if _, err := s.Add(n, "mailru", url); err != nil {
			t.Fatal(err)
		}
	}
	p, _ := s.Get("paused")
	p.Paused = true
	s.Save(p)
	st, _ := s.loadDocsState()
	st.Suspect[docB] = 1
	changes, err := s.ensureBackups(st, time.Now())
	if err != nil || len(changes) != 1 || changes[0].Client != "phone" || changes[0].Doc.URL != docC {
		t.Fatalf("backups %+v %v", changes, err)
	}
	if c, _ := s.Get("paused"); len(c.Docs()) != 1 {
		t.Error("a paused client got a backup")
	}
	if changes, _ := s.ensureBackups(st, time.Now()); len(changes) != 0 {
		t.Errorf("a second backup %+v", changes)
	}
}

// A third document comes for speed, one per check, and only while the
// pool keeps poolReserve free documents for dead ones' replacements and
// new clients; nobody gets a fourth.
func TestEnsureBackupsAddsAThirdDocumentFromASparePool(t *testing.T) {
	s := Store{Root: t.TempDir()}
	pool := []string{docB, docC, "https://cloud.mail.ru/public/DDDD/dddd"}
	writeFile(t, s.poolPath(), "mailru "+strings.Join(pool, "\nmailru ")+"\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	st, _ := s.loadDocsState()
	docs := func() int { c, _ := s.Get("phone"); return len(c.Docs()) }

	if changes, err := s.ensureBackups(st, time.Now()); err != nil || len(changes) != 1 || docs() != 2 {
		t.Fatalf("second document: %+v %v, %d documents", changes, err, docs())
	}
	// Two free documents left: the reserve, not a third document.
	if changes, _ := s.ensureBackups(st, time.Now()); len(changes) != 0 || docs() != 2 {
		t.Fatalf("a third document out of the reserve: %+v", changes)
	}
	writeFile(t, s.poolPath(), "mailru "+strings.Join(append(pool, "https://cloud.mail.ru/public/EEEE/eeee"), "\nmailru ")+"\n")
	if changes, _ := s.ensureBackups(st, time.Now()); len(changes) != 1 || docs() != 3 {
		t.Fatalf("third document from a spare pool: %+v, %d documents", changes, docs())
	}
	if changes, _ := s.ensureBackups(st, time.Now()); len(changes) != 0 || docs() != 3 {
		t.Fatalf("a fourth document: %+v", changes)
	}
}

// Dead documents are checked again by themselves every 12 hours, so a
// wrong verdict does not keep a document out of the pool for good; before
// that they are left alone.
func TestDeadDocumentsAreRecheckedEvery12Hours(t *testing.T) {
	s := Store{Root: t.TempDir()}
	writeFile(t, s.poolPath(), "mailru "+docB+"\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	fakeEgressCheck(t, docB)
	now := time.Now()
	s.checkDocs(now)
	s.checkDocs(now)
	if st, _ := s.loadDocsState(); st.Docs[docB] == nil || st.Docs[docB].State != stateDead {
		t.Fatalf("not dead: %+v", st.Docs[docB])
	}

	calls := fakeEgressCheck(t) // it opens again
	if back, still, err := s.recheckDue(now.Add(deadRecheckEvery - time.Minute)); err != nil || back != 0 || still != 0 || len(*calls) != 0 {
		t.Fatalf("checked again too early: back %d still %d err %v calls %d", back, still, err, len(*calls))
	}
	if back, still, err := s.recheckDue(now.Add(deadRecheckEvery)); err != nil || back != 1 || still != 0 {
		t.Fatalf("after 12 h: back %d still %d err %v", back, still, err)
	}
	if st, _ := s.loadDocsState(); st.Docs[docB] == nil || st.Docs[docB].State != stateQuarantine {
		t.Fatalf("after the recheck %+v", st.Docs[docB])
	}

	// One that is still dead waits another 12 hours.
	fakeEgressCheck(t, docB)
	later := now.Add(3 * deadRecheckEvery)
	st, _ := s.loadDocsState()
	st.markDead(Doc{Transport: "mailru", URL: docB}, "", "API returned status 404", now)
	s.saveDocsState(st)
	if back, still, err := s.recheckDue(later); err != nil || back != 0 || still != 1 {
		t.Fatalf("still dead: back %d still %d err %v", back, still, err)
	}
	calls = fakeEgressCheck(t, docB)
	if _, _, err := s.recheckDue(later.Add(deadRecheckEvery - time.Minute)); err != nil || len(*calls) != 0 {
		t.Fatalf("checked again before its next 12 h: %v, %d calls", err, len(*calls))
	}
}

// Automatic backups never exceed the document limit: an active client
// already at maxDocs gets nothing, even with a pool to spare. The maxDocs
// guard in ensureBackups is not isolated here: for an ordinary client the
// wantedDocs bound (3 non-cups documents) is hit long before maxDocs; this
// case pins a client exactly at the limit and checks nothing is added.
func TestEnsureBackupsRespectsMaxDocs(t *testing.T) {
	s := Store{Root: t.TempDir()}
	writeFile(t, s.poolPath(), "mailru "+docB+"\nmailru "+docC+"\n")
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < maxDocs; i++ {
		if _, err := s.AddDoc("phone", Doc{"mailru", fmt.Sprintf("https://cloud.mail.ru/public/L%d/l", i)}); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := s.loadDocsState()
	if changes, err := s.ensureBackups(st, time.Now()); err != nil || len(changes) != 0 {
		t.Fatalf("ensureBackups at maxDocs: %+v %v", changes, err)
	}
	if c, _ := s.Get("phone"); len(c.Docs()) != maxDocs {
		t.Fatalf("client has %d documents, want %d", len(c.Docs()), maxDocs)
	}
}
