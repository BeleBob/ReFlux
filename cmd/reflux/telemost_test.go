package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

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

	// Login via stdin saves 0600 cookies and secret-free login.json.
	const fakeSession = "3:1700000000.5.0.fake-uid-value"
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
	if got := gotHeaders.Get("X-Uid"); got != fakeSession {
		t.Errorf("X-Uid = %q, want %q", got, fakeSession)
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
