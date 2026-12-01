package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
)

func TestTelemostLoginAndCreate(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}

	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}

	// Status before login.
	var out strings.Builder
	if err := run([]string{"telemost"}, nil, &out); err != nil {
		t.Fatalf("status before login: %v", err)
	}
	if !strings.Contains(out.String(), "no cookies saved") || !strings.Contains(out.String(), "Clients with telemost: none.") {
		t.Errorf("unexpected status before login:\n%s", out.String())
	}

	// Login must refuse arguments and cookies without Session_id=.
	if err := run([]string{"telemost", "login", "Session_id=from-argv"}, nil, &out); err == nil {
		t.Fatal("login accepted cookies on argv")
	}
	if err := run([]string{"telemost", "login"}, strings.NewReader("yandexuid=12345; foo=bar\n"), &out); err == nil || !strings.Contains(err.Error(), "Session_id=") {
		t.Fatalf("login without Session_id=: err = %v", err)
	}

	// A session without the numeric user id is refused: the Telemost API
	// wants that id in X-Uid, so such cookies could never create a meeting.
	if err := run([]string{"telemost", "login"}, strings.NewReader("yandexuid=12345; Session_id=3:1700000000.5.0.plain\n"), &out); err == nil || !strings.Contains(err.Error(), "numeric user id") {
		t.Fatalf("login with a session without a numeric uid: err = %v", err)
	}

	// Login via stdin saves 0600 cookies and secret-free login.json.
	const fakeUID = "4242424242"
	const fakeSession = "3:1700000000.5.0|" + fakeUID + ".-1.20000.0"
	const fakeCookieHeader = "yandexuid=998877; Session_id=" + fakeSession + "; i=testval"
	out.Reset()
	if err := run([]string{"telemost", "login"}, strings.NewReader(fakeCookieHeader+"\n"), &out); err != nil {
		t.Fatalf("login: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), fakeSession) || strings.Contains(out.String(), "998877") {
		t.Errorf("cookie value leaked to stdout:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "saved 3 cookie(s)") {
		t.Errorf("login output did not report count:\n%s", out.String())
	}
	fi, err := os.Stat(s.telemostCookiesPath())
	if err != nil {
		t.Fatalf("stat cookies: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("cookies mode = %o, want 0600", fi.Mode().Perm())
	}
	loginJSON, err := os.ReadFile(s.telemostStatePath())
	if err != nil {
		t.Fatalf("read login.json: %v", err)
	}
	if strings.Contains(string(loginJSON), fakeSession) || strings.Contains(string(loginJSON), "998877") {
		t.Errorf("cookie value leaked into login.json:\n%s", loginJSON)
	}

	// Fake Telemost API server.
	const wantMeetingURL = "https://telemost.yandex.ru/j/88936358186517"
	var gotMethod, gotRequestURI, gotBody string
	var gotHeaders http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotRequestURI = r.URL.RequestURI()
		gotHeaders = r.Header.Clone()
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"uri":     wantMeetingURL,
			"room_id": "room-1",
		})
	}))
	defer srv.Close()
	oldAPI := telemostAPI
	telemostAPI = srv.URL
	t.Cleanup(func() { telemostAPI = oldAPI })

	// Create for a client.
	out.Reset()
	if err := run([]string{"telemost", "create", "phone"}, nil, &out); err != nil {
		t.Fatalf("create phone: %v\n%s", err, out.String())
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotRequestURI != "/conferences?next_gen_media_platform_allowed=true" {
		t.Errorf("request URI = %q, want /conferences?next_gen_media_platform_allowed=true", gotRequestURI)
	}
	if gotBody != "{}" {
		t.Errorf("body = %q, want {}", gotBody)
	}
	if got := gotHeaders.Get("X-Uid"); got != fakeUID {
		t.Errorf("X-Uid = %q, want the numeric uid %q", got, fakeUID)
	}
	if got := gotHeaders.Get("Client-Instance-Id"); got == "" {
		t.Error("Client-Instance-Id header is empty: the API answers 400 without it")
	}
	if got := gotHeaders.Get("Cookie"); got != fakeCookieHeader {
		t.Errorf("Cookie = %q, want %q", got, fakeCookieHeader)
	}
	if got := gotHeaders.Get("Content-Type"); got != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", got)
	}
	if got := gotHeaders.Get("Idempotency-Key"); got == "" {
		t.Error("Idempotency-Key header is empty")
	}
	if got := gotHeaders.Get("Origin"); got != "https://telemost.yandex.ru" {
		t.Errorf("Origin = %q", got)
	}
	if got := gotHeaders.Get("X-Telemost-Client-Version"); got != telemostClientVersion {
		t.Errorf("X-Telemost-Client-Version = %q", got)
	}
	if got := gotHeaders.Get("User-Agent"); got != telemostUserAgent {
		t.Errorf("User-Agent = %q", got)
	}

	// Client documents, node.conf, and shareConfig / link.
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	docs := c.Docs()
	if len(docs) != 2 || docs[1] != (Doc{Transport: "telemost", URL: wantMeetingURL}) {
		t.Fatalf("client docs = %+v", docs)
	}
	conf := nodeConf(c)
	wantSection := "[Transport \"telemost\"]\nType = telemost\nPriority = 120\nURL = " + wantMeetingURL + "\n"
	if !strings.Contains(conf, wantSection) {
		t.Errorf("nodeConf lacks %q:\n%s", wantSection, conf)
	}
	wantMailru := "[Transport \"mailru\"]\nType = mailru\nPriority = 50\nURL = " + testURL + "\n"
	if !strings.Contains(conf, wantMailru) {
		t.Errorf("nodeConf mailru priority not 50:\n%s", conf)
	}

	key, err := s.Key("phone")
	if err != nil {
		t.Fatal(err)
	}
	cfg := shareConfig(c, key)
	if !cfg.Negotiate || len(cfg.Transports) != 2 {
		t.Fatalf("shareConfig = %+v", cfg)
	}
	if tr := cfg.Transports[1]; tr.Type != "telemost" || tr.Name != "telemost" || tr.Priority != 120 || tr.URL != wantMeetingURL {
		t.Errorf("telemost transport in shareConfig = %+v", tr)
	}
	link, err := share.MakeLink(cfg)
	if err != nil {
		t.Fatalf("MakeLink: %v", err)
	}
	parsed, err := share.Decode(link)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if len(parsed.Transports) != 2 || parsed.Transports[1].Type != "telemost" || parsed.Transports[1].URL != wantMeetingURL || parsed.Transports[1].Priority != 120 {
		t.Errorf("parsed link transports = %+v", parsed.Transports)
	}

	// Status after login and create shows both.
	out.Reset()
	if err := run([]string{"telemost"}, nil, &out); err != nil {
		t.Fatalf("status after create: %v", err)
	}
	if !strings.Contains(out.String(), "cookies saved") || !strings.Contains(out.String(), "phone") || !strings.Contains(out.String(), wantMeetingURL) {
		t.Errorf("unexpected status after create:\n%s", out.String())
	}

	// Create without a client appends to docs-pool.txt and pool() reads it back.
	out.Reset()
	if err := run([]string{"telemost", "create"}, nil, &out); err != nil {
		t.Fatalf("create pool: %v\n%s", err, out.String())
	}
	poolRaw, err := os.ReadFile(s.poolPath())
	if err != nil {
		t.Fatalf("read docs-pool.txt: %v", err)
	}
	if !strings.Contains(string(poolRaw), "telemost "+wantMeetingURL+"\n") {
		t.Errorf("docs-pool.txt = %q", string(poolRaw))
	}
	poolDocs, err := s.pool()
	if err != nil {
		t.Fatalf("pool(): %v", err)
	}
	if len(poolDocs) != 1 || poolDocs[0] != (Doc{Transport: "telemost", URL: wantMeetingURL}) {
		t.Errorf("poolDocs = %+v", poolDocs)
	}
}

func TestTelemostLoginWrappedHeader(t *testing.T) {
	const fakeSession = "3:1700000000.5.0|4242424242.-1.20000.0"
	const singleLine = "yandexuid=998877; Session_id=" + fakeSession + "; i=testval"

	// Baseline: single-line form.
	singleHome := t.TempDir()
	t.Setenv("REFLUX_HOME", singleHome)
	var out strings.Builder
	if err := run([]string{"telemost", "login"}, strings.NewReader(singleLine+"\n"), &out); err != nil {
		t.Fatalf("single-line login: %v", err)
	}
	sSingle := Store{Root: singleHome}
	wantSaved, err := sSingle.telemostCookies()
	if err != nil {
		t.Fatal(err)
	}
	wantMeta, _, err := sSingle.telemostLogin()
	if err != nil {
		t.Fatal(err)
	}

	// Wrapped over three lines: one break right after ';', one inside a value.
	wrappedHome := t.TempDir()
	t.Setenv("REFLUX_HOME", wrappedHome)
	sWrapped := Store{Root: wrappedHome}

	// Arguments are still refused.
	if err := run([]string{"telemost", "login", "Session_id=from-argv"}, nil, &out); err == nil {
		t.Fatal("login accepted cookies on argv")
	}

	// A wrapped header without Session_id= is still refused and leaves no file.
	wrappedNoSession := "yandexuid=998877;\n  foo=part1\npart2; i=testval\n"
	if err := run([]string{"telemost", "login"}, strings.NewReader(wrappedNoSession), &out); err == nil || !strings.Contains(err.Error(), "Session_id=") {
		t.Fatalf("wrapped without Session_id=: err = %v", err)
	}
	if _, err := os.Stat(sWrapped.telemostCookiesPath()); !os.IsNotExist(err) {
		t.Fatalf("cookies file exists after refused login: %v", err)
	}

	// Stray CR inside a line is rejected with the updated message.
	if _, _, err := sWrapped.SaveTelemostLogin("yandexuid=998877;\rSession_id="+fakeSession, wantMeta.Saved); err == nil {
		t.Fatal("stray CR was accepted")
	} else if strings.Contains(err.Error(), "single line") {
		t.Errorf("error still says single line: %v", err)
	}

	wrapped := "yandexuid=998877;\n  Session_id=3:1700000000.5.0|4242424242\n.-1.20000.0; i=testval\n"
	out.Reset()
	if err := run([]string{"telemost", "login"}, strings.NewReader(wrapped), &out); err != nil {
		t.Fatalf("wrapped login: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), fakeSession) || strings.Contains(out.String(), "998877") {
		t.Errorf("cookie value leaked to stdout:\n%s", out.String())
	}
	gotSaved, err := sWrapped.telemostCookies()
	if err != nil {
		t.Fatal(err)
	}
	if gotSaved != wantSaved {
		t.Errorf("saved header = %q, want %q", gotSaved, wantSaved)
	}
	if gotUID := telemostSessionID(gotSaved); gotUID != fakeSession {
		t.Errorf("session id = %q, want %q", gotUID, fakeSession)
	}
	gotMeta, have, err := sWrapped.telemostLogin()
	if err != nil || !have {
		t.Fatalf("telemostLogin: have=%v err=%v", have, err)
	}
	if gotMeta.Cookies != wantMeta.Cookies {
		t.Errorf("cookie count = %d, want %d", gotMeta.Cookies, wantMeta.Cookies)
	}
	if fi, err := os.Stat(sWrapped.telemostCookiesPath()); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("cookies file mode = %v, err = %v", fi, err)
	}

	// CRLF-wrapped header with a Cookie: prefix yields the exact same result.
	wrappedCRLF := "Cookie: yandexuid=998877; \r\nSession_id=3:1700000000.5.0|4242424242\r\n.-1.20000.0; i=testval\r\n"
	if _, _, err := sWrapped.SaveTelemostLogin(wrappedCRLF, wantMeta.Saved); err != nil {
		t.Fatalf("CRLF wrapped login: %v", err)
	}
	if got, _ := sWrapped.telemostCookies(); got != wantSaved {
		t.Errorf("CRLF saved header = %q, want %q", got, wantSaved)
	}
}

func TestTelemostPriorityAndAdd(t *testing.T) {
	// With telemost and cups together: telemost=120, cups=100, rest=50.
	docs := []Doc{
		{Transport: "mailru", URL: testURL},
		{Transport: cupsType, URL: "rooms"},
		{Transport: "telemost", URL: "https://telemost.yandex.ru/j/11111111111111"},
	}
	if got := docPriority(docs, 0); got != 50 {
		t.Errorf("mailru priority = %d, want 50", got)
	}
	if got := docPriority(docs, 1); got != 100 {
		t.Errorf("cups priority = %d, want 100", got)
	}
	if got := docPriority(docs, 2); got != 120 {
		t.Errorf("telemost priority = %d, want 120", got)
	}

	// Store.Add accepts telemost directly.
	s := Store{Root: t.TempDir()}
	const u = "https://telemost.yandex.ru/j/22222222222222"
	c, err := s.Add("laptop", "telemost", u)
	if err != nil {
		t.Fatalf("Add telemost: %v", err)
	}
	if c.Transport != "telemost" || c.URL != u {
		t.Errorf("client = %+v", c)
	}
	if !strings.Contains(strings.Join(supportedTransports(), ", "), "telemost") {
		t.Errorf("supportedTransports = %v", supportedTransports())
	}
}

func TestDoctorTelemost(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}

	// No clients with a telemost meeting: one stable ok line, 0 warnings/fails.
	d := &doctor{}
	d.telemost(s)
	if len(d.findings) != 1 || d.findings[0].Key != "telemost" || d.findings[0].Level != levelOK || d.findings[0].Msg != "clients.telemost.none" {
		t.Fatalf("no telemost clients: %+v", d.findings)
	}

	// Two clients with telemost meetings (one having two), no cookies saved:
	// ok count line plus a silent ok finding, still 0 warnings/fails.
	const m1 = "https://telemost.yandex.ru/j/33333333333333"
	const m2 = "https://telemost.yandex.ru/j/44444444444444"
	const m3 = "https://telemost.yandex.ru/j/55555555555555"
	if _, err := s.AddDoc("phone", Doc{Transport: "telemost", URL: m1}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{Transport: "telemost", URL: m2}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Add("laptop", "telemost", m3); err != nil {
		t.Fatal(err)
	}
	d = &doctor{}
	d.telemost(s)
	if len(d.findings) != 2 {
		t.Fatalf("without cookies: got %d findings: %+v", len(d.findings), d.findings)
	}
	if f := d.findings[0]; f.Key != "telemost" || f.Level != levelOK || f.Msg != "clients.telemost" || f.text(langEN) != "telemost: 2 client(s) with a meeting" {
		t.Errorf("finding 0 = %+v (%q)", f, f.text(langEN))
	}
	if f := d.findings[1]; f.Key != "telemost:cookies" || f.Level != levelOK || f.Sig != sigSilent || f.Msg != "clients.telemost.nocookies" {
		t.Errorf("finding 1 = %+v", f)
	}
	if warns, fails := count(d.findings); warns != 0 || fails != 0 {
		t.Errorf("warns=%d fails=%d, want 0/0", warns, fails)
	}
	for _, key := range []string{"telemost", "telemost:cookies"} {
		if got := category(key); got != "nodes" {
			t.Errorf("category(%q) = %q, want nodes", key, got)
		}
	}

	// Once cookies are saved, only the ok count line remains.
	if _, _, err := s.SaveTelemostLogin("Session_id=3:1700000000.5.0|4242424242.-1.20000.0; yandexuid=1", time.Now()); err != nil {
		t.Fatal(err)
	}
	d = &doctor{}
	d.telemost(s)
	if len(d.findings) != 1 || d.findings[0].Key != "telemost" || d.findings[0].Level != levelOK {
		t.Fatalf("with cookies: %+v", d.findings)
	}
}

func TestTelemostInBotAndPanel(t *testing.T) {
	wt := newWebTest(t, "192.168.1.50")
	const meetingURL = "https://telemost.yandex.ru/j/77777777777777"
	if _, err := wt.s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := wt.s.AddDoc("phone", Doc{Transport: "telemost", URL: meetingURL}); err != nil {
		t.Fatal(err)
	}

	// Bot documents screen shows readable label for telemost, bare mailru for mailru.
	wt.s.saveBotConfig(botConfig{Token: testToken, Chat: 42, Lang: "ru"})
	c, _ := wt.s.loadBotConfig()
	b := newBot(wt.s, c)
	sc := b.docsScreen("phone")
	if !strings.Contains(sc.text, "1. mailru\n") || !strings.Contains(sc.text, "2. 📹 Яндекс Телемост\n") {
		t.Errorf("bot docs screen:\n%s", sc.text)
	}

	// Panel add form lists telemost and auto-detects a meeting link as telemost.
	addBody := wt.do("GET", "/add", nil).Body.String()
	if !strings.Contains(addBody, `<option value="telemost">Яндекс Телемост</option>`) {
		t.Errorf("add page lacks telemost option:\n%s", addBody)
	}
	const meetingURL2 = "https://telemost.yandex.ru/j/88888888888888"
	rec := wt.do("POST", "/add", url.Values{"name": {"auto"}, "src": {"url"}, "url": {meetingURL2}, "type": {"auto"}, "start": {"1"}})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("add telemost auto: %d\n%s", rec.Code, rec.Body)
	}
	if added, err := wt.s.Get("auto"); err != nil || added.Transport != "telemost" {
		t.Fatalf("auto-detected telemost client = %+v, err=%v", added, err)
	}

	// Panel client docs table and show page label telemost while leaving mailru untouched.
	clientBody := wt.do("GET", "/c/phone", nil).Body.String()
	if !strings.Contains(clientBody, "<td>mailru</td>") || !strings.Contains(clientBody, "<td>📹 Яндекс Телемост</td>") {
		t.Errorf("client page docs table:\n%s", clientBody)
	}
	showBody := wt.do("POST", "/c/phone/show", url.Values{}).Body.String()
	if !strings.Contains(showBody, "1. mailru · 50") || !strings.Contains(showBody, "2. 📹 Яндекс Телемост · 120") {
		t.Errorf("show page:\n%s", showBody)
	}
}

// TestTelemostUID pins how the numeric account id is read out of Session_id:
// the conference API rejects the session itself in X-Uid.
func TestTelemostUID(t *testing.T) {
	cases := []struct {
		name    string
		cookies string
		want    string
	}{
		{"session with uid", "yandexuid=1; Session_id=3:1700000000.5.0|4242424242.-1.20000.0; i=x", "4242424242"},
		{"no session", "yandexuid=1; i=x", ""},
		{"session without a pipe", "Session_id=3:1700000000.5.0.plain", ""},
		{"empty uid", "Session_id=3:1700000000.5.0|.-1.20000.0", ""},
		{"non-numeric uid", "Session_id=3:1700000000.5.0|abc.-1", ""},
		{"trailing dot only", "Session_id=|4242424242.", "4242424242"},
		{"two pipes, uid second", "Session_id=9:1700000000.5.0.abcd|4242424242.-1.20000.0|1:1700000000.9.9.x", "4242424242"},
		{"leading non-numeric segment", "Session_id=aaaa.bbbb|4242424242.-1.20000.0", "4242424242"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := telemostUID(tc.cookies); got != tc.want {
				t.Errorf("telemostUID(%q) = %q, want %q", tc.cookies, got, tc.want)
			}
		})
	}
}

// A meeting lives 24 h: renew replaces it with a fresh one and records the
// new expiry, and the old meeting never reaches the pool or the quarantine.
func TestTelemostRenew(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SaveTelemostLogin("yandexuid=1; Session_id=3:1700000000.5.0|4242424242.-1.20000.0; i=x", time.Now()); err != nil {
		t.Fatal(err)
	}
	const (
		first  = "https://telemost.yandex.ru/j/11111111111111"
		second = "https://telemost.yandex.ru/j/22222222222222"
	)
	expires := time.Now().Add(24 * time.Hour).Truncate(time.Second)
	uri := first
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"uri":             uri,
			"expiration_time": expires.UnixMilli(),
		})
	}))
	defer srv.Close()
	oldAPI := telemostAPI
	telemostAPI = srv.URL
	t.Cleanup(func() { telemostAPI = oldAPI })

	var out strings.Builder
	if err := run([]string{"telemost", "create", "phone"}, nil, &out); err != nil {
		t.Fatalf("create: %v\n%s", err, out.String())
	}
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Docs()) != 2 {
		t.Fatalf("documents after create: %+v", c.Docs())
	}
	m, err := s.telemostMeetings()
	if err != nil {
		t.Fatal(err)
	}
	if got := m["phone"].Expires; !got.Equal(expires) {
		t.Errorf("recorded expiry = %v, want %v", got, expires)
	}

	uri = second
	out.Reset()
	if err := run([]string{"telemost", "renew", "phone"}, nil, &out); err != nil {
		t.Fatalf("renew: %v\n%s", err, out.String())
	}
	if calls != 2 {
		t.Errorf("API calls = %d, want 2", calls)
	}
	c, err = s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Docs()) != 2 {
		t.Errorf("documents after renew: %+v", c.Docs())
	}
	seen := false
	for _, d := range c.Docs() {
		if d.URL == first {
			t.Errorf("the old meeting is still a document: %+v", c.Docs())
		}
		if d.URL == second {
			seen = true
		}
	}
	if !seen {
		t.Errorf("the new meeting is not among the documents: %+v", c.Docs())
	}
	if docs, err := s.pool(); err != nil || len(docs) != 0 {
		t.Errorf("the old meeting reached the pool: %+v (%v)", docs, err)
	}
	if st, err := s.loadDocsState(); err == nil && st.Docs[first] != nil {
		t.Errorf("the old meeting was quarantined: %+v", st.Docs)
	}
}

// Renew needs a meeting to replace and cookies to make one.
func TestTelemostRenewRefusals(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run([]string{"telemost", "renew", "phone"}, nil, &out); err == nil || !strings.Contains(err.Error(), "no Telemost meeting") {
		t.Fatalf("renew without a meeting: err = %v", err)
	}
	if _, err := s.AddDoc("phone", Doc{Transport: telemostType, URL: "https://telemost.yandex.ru/j/33333333333333"}); err != nil {
		t.Fatal(err)
	}
	if err := run([]string{"telemost", "renew", "phone"}, nil, &out); err == nil || !strings.Contains(err.Error(), "cookies") {
		t.Fatalf("renew without cookies: err = %v", err)
	}
	if err := run([]string{"telemost", "renew"}, nil, &out); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Fatalf("renew without a client: err = %v", err)
	}
}

// A meeting taken away from a client stays out of the pool and out of the
// quarantine: it stops working on its own after 24 h and cannot serve anyone.
func TestTelemostMeetingNeverGoesToThePool(t *testing.T) {
	s := Store{Root: t.TempDir()}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	const meeting = "https://telemost.yandex.ru/j/44444444444444"
	c, err := s.AddDoc("phone", Doc{Transport: telemostType, URL: meeting})
	if err != nil {
		t.Fatal(err)
	}
	if c, err = s.TakeDoc("phone", 1); err != nil {
		t.Fatalf("take: %v", err)
	}
	if len(c.Docs()) != 1 {
		t.Errorf("documents after take: %+v", c.Docs())
	}
	if docs, err := s.pool(); err != nil || len(docs) != 0 {
		t.Errorf("the meeting reached the pool: %+v (%v)", docs, err)
	}
	if st, err := s.loadDocsState(); err == nil && st.Docs[meeting] != nil {
		t.Errorf("the meeting was quarantined: %+v", st.Docs)
	}
}

// The status line renders the time left, not a phrase placeholder.
func TestTelemostStatusShowsTheTimeLeft(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	fakeDocker(t, "")
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddDoc("phone", Doc{Transport: telemostType, URL: "https://telemost.yandex.ru/j/55555555555555"}); err != nil {
		t.Fatal(err)
	}
	if err := s.recordTelemostMeeting("phone", TelemostExpiry{Created: time.Now(), Expires: time.Now().Add(23*time.Hour + 30*time.Minute)}); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	if err := run([]string{"telemost"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); !strings.Contains(got, "works until") || !strings.Contains(got, "23h left") {
		t.Errorf("status = %q, want the time left", got)
	}
	if strings.Contains(out.String(), "dur.") {
		t.Errorf("status shows a raw phrase: %q", out.String())
	}
}

// The automatic renewal replaces a meeting that is running out, but only in
// the quiet hour; one that has already stopped working goes at once.
func TestRenewTelemostAutomatically(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	if _, err := s.Add("phone", "mailru", testURL); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.SaveTelemostLogin("yandexuid=1; Session_id=3:1700000000.5.0|4242424242.-1.20000.0; i=x", time.Now()); err != nil {
		t.Fatal(err)
	}
	const (
		oldMeeting = "https://telemost.yandex.ru/j/66666666666666"
		newMeeting = "https://telemost.yandex.ru/j/77777777777777"
	)
	if _, err := s.AddDoc("phone", Doc{Transport: telemostType, URL: oldMeeting}); err != nil {
		t.Fatal(err)
	}
	expires := time.Date(2026, 12, 3, 4, 30, 0, 0, time.Local).Add(24 * time.Hour)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"uri": newMeeting, "expiration_time": expires.UnixMilli()})
	}))
	defer srv.Close()
	oldAPI := telemostAPI
	telemostAPI = srv.URL
	t.Cleanup(func() { telemostAPI = oldAPI })

	meetingDoc := func() string {
		c, err := s.Get("phone")
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range c.Docs() {
			if isTelemost(d) {
				return d.URL
			}
		}
		return ""
	}

	// 20 h left, not the quiet hour: leave it alone.
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local)
	if err := s.recordTelemostMeeting("phone", TelemostExpiry{Created: now, Expires: now.Add(20 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if ch, err := s.renewTelemost(now); err != nil || len(ch) != 0 {
		t.Errorf("renewed with 20 h left: %+v (%v)", ch, err)
	}
	if got := meetingDoc(); got != oldMeeting {
		t.Errorf("meeting = %q, want it unchanged", got)
	}

	// 5 h left, still daylight: wait for the quiet hour.
	now = now.Add(15 * time.Hour)
	if err := s.recordTelemostMeeting("phone", TelemostExpiry{Created: now, Expires: now.Add(5 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if ch, err := s.renewTelemost(now); err != nil || len(ch) != 0 {
		t.Errorf("renewed outside the quiet hour: %+v (%v)", ch, err)
	}

	// In the quiet hour a meeting that would not live until the next quiet
	// hour goes; one that was just made stays.
	quiet := time.Date(2026, 12, 4, telemostRenewHour, 30, 0, 0, time.Local)
	if err := s.recordTelemostMeeting("phone", TelemostExpiry{Created: quiet, Expires: quiet.Add(24*time.Hour + 30*time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if ch, err := s.renewTelemost(quiet); err != nil || len(ch) != 0 {
		t.Errorf("renewed a fresh meeting in the quiet hour: %+v (%v)", ch, err)
	}
	if err := s.recordTelemostMeeting("phone", TelemostExpiry{Created: quiet, Expires: quiet.Add(13 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	ch, err := s.renewTelemost(quiet)
	if err != nil || len(ch) != 1 || !ch[0].Telemost || ch[0].Err != nil {
		t.Fatalf("renew in the quiet hour: %+v (%v)", ch, err)
	}
	if got := meetingDoc(); got != newMeeting {
		t.Errorf("meeting = %q, want the new one", got)
	}
	if m, _ := s.telemostMeetings(); !m["phone"].Expires.Equal(expires) {
		t.Errorf("recorded expiry = %v, want %v", m["phone"].Expires, expires)
	}
	if id, args := docChangeMessage(ch[0]); id != "docs.telemost.renewed" || len(args) != 1 {
		t.Errorf("message = %q %v, want the renewal notice", id, args)
	}

	// Already over, any hour: replace it.
	if err := s.recordTelemostMeeting("phone", TelemostExpiry{Created: quiet, Expires: quiet.Add(-time.Minute)}); err != nil {
		t.Fatal(err)
	}
	before := calls
	if ch, err := s.renewTelemost(quiet.Add(3 * time.Hour)); err != nil || len(ch) != 1 {
		t.Errorf("expired meeting was not replaced: %+v (%v)", ch, err)
	}
	if calls != before+1 {
		t.Errorf("API calls = %d, want one more", calls)
	}
}

// TestTelemostRenewDue pins the moment a meeting is replaced by itself: in
// the quiet hour when it would not live until the next one, and any hour
// once it has stopped working (the bot may have been off).
func TestTelemostRenewDue(t *testing.T) {
	quiet := time.Date(2026, 12, 4, telemostRenewHour, 15, 0, 0, time.Local)
	day := time.Date(2026, 12, 4, 12, 0, 0, 0, time.Local)
	cases := []struct {
		name    string
		now     time.Time
		expires time.Time
		want    bool
	}{
		{"no record", day, time.Time{}, false},
		{"20 h left, daytime", day, day.Add(20 * time.Hour), false},
		{"5 h left, daytime", day, day.Add(5 * time.Hour), false},
		{"running out before the next quiet hour", quiet, quiet.Add(13 * time.Hour), true},
		{"just made", quiet, quiet.Add(24*time.Hour + 30*time.Minute), false},
		{"already over, quiet hour", quiet, quiet.Add(-time.Minute), true},
		{"already over, daytime", day, day.Add(-72 * time.Hour), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := telemostRenewDue(tc.now, tc.expires); got != tc.want {
				t.Errorf("telemostRenewDue(%v, %v) = %v, want %v", tc.now, tc.expires, got, tc.want)
			}
		})
	}
}
