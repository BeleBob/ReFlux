package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Yandex Telemost meetings. A meeting is created once through the owner's
// Yandex account; joining an existing meeting needs no cookies, so nodes
// and apps connect anonymously using only the meeting URL.
//
//	telemost/cookies     the Cookie header of telemost.yandex.ru (0600)
//	telemost/login.json  when the cookies were saved and how many (TelemostLogin)
//
// Cookies are read from stdin only, never from command-line arguments, and
// their values are never printed or written into login.json.

const (
	telemostType    = "telemost"
	telemostDirName = "telemost"
	// telemostPriority is a Telemost meeting's priority: the fastest
	// carrier (~245 KB/s on a mobile network vs ~50 for cups.online), so
	// it takes the flows ahead of cups.online (100) and documents (50).
	telemostPriority = 120
	// telemostRenewBefore: how long before its end a meeting is worth telling
	// the owner about. It changes nothing by itself - the bot replaces a
	// meeting that will not live until the next quiet hour (telemostRenewDue).
	telemostRenewBefore = 6 * time.Hour
	// telemostRenewHour is the local hour when a meeting that would not live
	// until the next such hour is replaced by itself: the node restarts for a
	// few seconds, so it happens while nobody is usually online, once a day.
	// A meeting that has already stopped working is replaced at once,
	// whatever the hour - the bot may have been off for a day.
	telemostRenewHour = 4

	// Copied from transport/yandex/telemost.go (unexported telemostUserAgent).
	telemostUserAgent     = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/153.0.0.0 Safari/537.36"
	telemostClientVersion = "211.2.0"
)

// telemostAPI is the Telemost conference API base URL; tests point it at an
// httptest server.
var telemostAPI = "https://cloud-api.yandex.ru/telemost_front/v2/telemost"

func isTelemost(d Doc) bool { return d.Transport == telemostType }

// transportLabel returns the readable label for a telemost document in l,
// leaving every other transport name unchanged.
func transportLabel(l lang, transport string) string {
	switch transport {
	case telemostType:
		return tr(l, "ui.doc.telemost")
	case vkteamsType:
		return tr(l, "ui.doc.vkteams")
	case jitsiType:
		return tr(l, "ui.doc.jitsi")
	}
	return transport
}

// telemost reports how many clients have a Yandex Telemost meeting and,
// when any does without saved cookies, records a silent ok note that new
// meetings cannot be created until `reflux telemost login` (existing
// meetings join anonymously and need no cookies).
func (d *doctor) telemost(s Store) {
	clients, err := s.List()
	if err != nil {
		return
	}
	n := 0
	for _, c := range clients {
		for _, doc := range c.Docs() {
			if isTelemost(doc) {
				n++
				break
			}
		}
	}
	if n == 0 {
		d.ok("telemost", "clients.telemost.none")
		return
	}
	d.ok("telemost", "clients.telemost", n)
	meetings, err := s.telemostMeetings()
	if err != nil {
		return
	}
	now := time.Now()
	for _, c := range clients {
		held := false
		for _, doc := range c.Docs() {
			if isTelemost(doc) {
				held = true
				break
			}
		}
		m := meetings[c.Name]
		if !held || m.Expires.IsZero() {
			continue
		}
		switch left := m.Expires.Sub(now); {
		case left <= 0:
			d.warn("telemost:"+c.Name, "clients.telemost.expired", c.Name, c.Name)
		case left < telemostRenewBefore:
			d.warn("telemost:"+c.Name, "clients.telemost.expiring", c.Name, durationPhrase(left), c.Name)
		}
	}
	if _, have, err := s.telemostLogin(); err == nil && !have {
		d.silent(levelOK, "telemost:cookies", "clients.telemost.nocookies")
	}
}

func (s Store) telemostDir() string         { return filepath.Join(s.Root, telemostDirName) }
func (s Store) telemostCookiesPath() string { return filepath.Join(s.telemostDir(), "cookies") }
func (s Store) telemostStatePath() string   { return filepath.Join(s.telemostDir(), "login.json") }

// TelemostLogin records when the Yandex Telemost cookies were saved; it
// carries no secrets.
type TelemostLogin struct {
	Saved   time.Time `json:"saved,omitzero"`
	Cookies int       `json:"cookies,omitempty"`
}

// telemostLogin returns the recorded metadata and whether cookies exist.
func (s Store) telemostLogin() (TelemostLogin, bool, error) {
	var st TelemostLogin
	if _, err := os.Stat(s.telemostCookiesPath()); errors.Is(err, os.ErrNotExist) {
		return st, false, nil
	} else if err != nil {
		return st, false, err
	}
	b, err := os.ReadFile(s.telemostStatePath())
	if errors.Is(err, os.ErrNotExist) {
		return st, true, nil
	}
	if err != nil {
		return st, true, err
	}
	return st, true, json.Unmarshal(b, &st)
}

// telemostCookies returns the saved Cookie header, or "" when none is saved.
func (s Store) telemostCookies() (string, error) {
	b, err := os.ReadFile(s.telemostCookiesPath())
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return strings.TrimSpace(string(b)), err
}

func (s Store) saveTelemostState(st TelemostLogin) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.telemostStatePath(), append(b, '\n'))
}

// TelemostExpiry records how long the meeting a client holds keeps working.
// It carries no link: the meeting URL lives in the client's own documents.
type TelemostExpiry struct {
	Created time.Time `json:"created,omitzero"`
	Expires time.Time `json:"expires,omitzero"`
}

func (s Store) telemostMeetingsPath() string { return filepath.Join(s.telemostDir(), "meetings.json") }

// telemostMeetings returns the recorded per-client meeting expiry, keyed by
// client name; a missing file is not an error.
func (s Store) telemostMeetings() (map[string]TelemostExpiry, error) {
	b, err := os.ReadFile(s.telemostMeetingsPath())
	if errors.Is(err, os.ErrNotExist) {
		return map[string]TelemostExpiry{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]TelemostExpiry{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	return m, nil
}

// recordTelemostMeeting notes when a client's meeting expires, so the doctor
// (and a later automatic renewal) can see it coming.
func (s Store) recordTelemostMeeting(name string, e TelemostExpiry) error {
	m, err := s.telemostMeetings()
	if err != nil {
		return err
	}
	m[name] = e
	if err := os.MkdirAll(s.telemostDir(), 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(s.telemostMeetingsPath(), append(b, '\n'))
}

// telemostSessionID extracts the value of Session_id= from a Cookie header,
// matching transport/yandex/telemost.go's extractUserIDFromCookie.
func telemostSessionID(cookies string) string {
	for _, part := range strings.Split(cookies, ";") {
		part = strings.TrimSpace(part)
		if strings.HasPrefix(part, "Session_id=") {
			return strings.TrimPrefix(part, "Session_id=")
		}
	}
	return ""
}

// telemostUID returns the numeric Yandex account id inside the Session_id
// cookie value, the form "<session>|<uid>.-1.20000.0". The conference API
// wants that id in X-Uid: sending the session itself is answered with 401,
// and a request without the header with 400.
func telemostUID(cookies string) string {
	session := telemostSessionID(cookies)
	segs := strings.Split(session, "|")
	for _, seg := range segs[1:] {
		uid, _, ok := strings.Cut(seg, ".")
		if !ok || uid == "" {
			continue
		}
		if strings.IndexFunc(uid, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
			continue
		}
		return uid
	}
	return ""
}

// telemostCookieNames returns only the names present in a Cookie header.
func telemostCookieNames(header string) []string {
	var names []string
	for _, part := range strings.Split(header, ";") {
		part = strings.TrimSpace(part)
		if name, _, ok := strings.Cut(part, "="); ok {
			name = strings.TrimSpace(name)
			if name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// unfoldCookieHeader joins a Cookie header that was wrapped across lines by
// a browser or terminal. Each line is trimmed and concatenated; when a wrap
// falls right after ';', the separator space is preserved.
func unfoldCookieHeader(text string) string {
	var b strings.Builder
	endsSemi := false
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if endsSemi {
			b.WriteByte(' ')
		}
		b.WriteString(line)
		endsSemi = strings.HasSuffix(line, ";")
	}
	return b.String()
}

// SaveTelemostLogin validates and stores a Yandex Cookie header for creating
// Telemost meetings. Wrapped multi-line pastes are unfolded before checking.
// It returns the saved metadata and cookie names (never values).
func (s Store) SaveTelemostLogin(text string, now time.Time) (TelemostLogin, []string, error) {
	header := unfoldCookieHeader(text)
	if len(header) >= len("cookie:") && strings.EqualFold(header[:len("cookie:")], "cookie:") {
		header = strings.TrimSpace(header[len("cookie:"):])
	}
	if header == "" {
		return TelemostLogin{}, nil, errors.New("no cookies given on stdin")
	}
	if strings.ContainsAny(header, "\r\n") {
		return TelemostLogin{}, nil, errors.New("invalid Cookie header: expected name=value pairs separated by '; ' (pasting a wrapped header is fine)")
	}
	if telemostSessionID(header) == "" {
		return TelemostLogin{}, nil, errors.New("cookies carry no Session_id= (sign in to telemost.yandex.ru and copy the Cookie header)")
	}
	if telemostUID(header) == "" {
		return TelemostLogin{}, nil, errors.New("Session_id= carries no numeric user id after '|', so the Telemost API would reject X-Uid: copy the Cookie header from a signed-in telemost.yandex.ru")
	}
	names := telemostCookieNames(header)
	if err := writeFileAtomic(s.telemostCookiesPath(), []byte(header+"\n")); err != nil {
		return TelemostLogin{}, nil, err
	}
	st := TelemostLogin{Saved: now, Cookies: len(names)}
	if err := s.saveTelemostState(st); err != nil {
		return TelemostLogin{}, nil, err
	}
	return st, names, nil
}

// createTelemostMeeting creates a Yandex Telemost conference with the given
// Cookie header and returns its meeting URL.
func createTelemostMeeting(cookies string) (string, time.Time, error) {
	uid := telemostUID(cookies)
	if uid == "" {
		return "", time.Time{}, errors.New("saved Yandex Telemost cookies carry no numeric user id inside Session_id=: run 'reflux telemost login' again")
	}
	apiURL := telemostAPI + "/conferences?next_gen_media_platform_allowed=true"
	req, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewBufferString("{}"))
	if err != nil {
		return "", time.Time{}, err
	}
	req.Header.Set("Accept", "*/*")
	req.Header.Set("Accept-Language", "en-US,en;q=0.6")
	req.Header.Set("Client-Instance-Id", uuid.New().String())
	req.Header.Set("Cookie", cookies)
	req.Header.Set("X-Uid", uid)
	req.Header.Set("Origin", "https://telemost.yandex.ru")
	req.Header.Set("Referer", "https://telemost.yandex.ru/")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set("User-Agent", telemostUserAgent)
	req.Header.Set("X-Telemost-Client-Version", telemostClientVersion)
	req.Header.Set("content-type", "application/json")
	req.Header.Set("idempotency-key", uuid.New().String())

	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", time.Time{}, fmt.Errorf("telemost API request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", time.Time{}, fmt.Errorf("telemost API response: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		msg := strings.TrimSpace(string(body))
		if len(msg) > 200 {
			msg = msg[:200] + "..."
		}
		return "", time.Time{}, fmt.Errorf("telemost API returned status %d: %s", resp.StatusCode, msg)
	}
	var out struct {
		URI string `json:"uri"`
		// Expiration is the meeting's end in milliseconds since the epoch;
		// the API grants 24 h from creation and never extends it.
		Expiration int64 `json:"expiration_time"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", time.Time{}, fmt.Errorf("parse telemost API response: %w", err)
	}
	if err := validURL(out.URI); err != nil {
		return "", time.Time{}, fmt.Errorf("telemost API returned no usable meeting uri: %w", err)
	}
	var expires time.Time
	if out.Expiration > 0 {
		expires = time.UnixMilli(out.Expiration)
	}
	return out.URI, expires, nil
}

// cmdTelemost is `reflux telemost [status | login | create [--no-apply] [<client>] | renew [--no-apply] <client>]`.
func cmdTelemost(s Store, args []string, stdin io.Reader, stdout io.Writer) error {
	sub := "status"
	if len(args) > 0 {
		sub = args[0]
	}
	switch sub {
	case "status":
		if len(args) > 1 {
			return errors.New("usage: reflux telemost [status | login | create [--no-apply] [<client>] | renew [--no-apply] <client> | vp8 <client> [kf|frame|auto]]")
		}
		return printTelemostStatus(s, stdout)
	case "login":
		if len(args) > 1 {
			return errors.New("telemost login reads the Cookie header from stdin only, never from arguments (usage: reflux telemost login)")
		}
		fmt.Fprintln(stdout, "Paste the Cookie header of telemost.yandex.ru (pasting a wrapped header is fine), then Ctrl+D:")
		text, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
		if err != nil {
			return err
		}
		if err := s.Init(); err != nil {
			return err
		}
		_, names, err := s.SaveTelemostLogin(string(text), time.Now())
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Yandex Telemost: saved %d cookie(s) (%s) to %s.\n", len(names), strings.Join(names, ", "), s.telemostCookiesPath())
		return nil
	case "create":
		return cmdTelemostCreate(s, args[1:], stdout)
	case "renew":
		return cmdTelemostRenew(s, args[1:], stdout)
	case "vp8":
		return cmdTelemostVP8(s, args[1:], stdout)
	}
	return errors.New("usage: reflux telemost [status | login | create [--no-apply] [<client>] | renew [--no-apply] <client> | vp8 <client> [kf|frame|auto]]")
}

func cmdTelemostCreate(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("telemost create")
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
		return errors.New("usage: reflux telemost create [--no-apply] [<client>]")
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
	cookies, err := s.telemostCookies()
	if err != nil {
		return err
	}
	if cookies == "" {
		return errors.New("no Yandex Telemost cookies saved: run 'reflux telemost login' first")
	}
	uri, expires, err := createTelemostMeeting(cookies)
	if err != nil {
		return err
	}
	d := Doc{Transport: telemostType, URL: uri}
	if name == "" {
		if err := s.Init(); err != nil {
			return err
		}
		if _, err := s.addToPool([]Doc{d}); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "Created telemost meeting and added to %s: %s\n", s.poolPath(), uri)
		return nil
	}
	c, err := s.AddDoc(name, d)
	if err != nil {
		return err
	}
	if err := s.recordTelemostMeeting(name, TelemostExpiry{Created: time.Now(), Expires: expires}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: telemost meeting added as document %d (priority %d): %s\n", c.Name, len(c.Docs()), telemostPriority, uri)
	if !*noApply && c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else {
		if err := s.SyncConf(c); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "The app picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// telemostRenewDue reports whether a meeting that stops working at expires
// should be replaced at now. A meeting lives 24 h, so one that would not
// survive until the next quiet hour is replaced in this one, and every
// meeting is replaced at most once a day; one that has already stopped
// working goes at any hour, because the bot may have been off for a day.
func telemostRenewDue(now, expires time.Time) bool {
	if expires.IsZero() {
		return false
	}
	if !now.Before(expires) {
		return true
	}
	if now.Hour() != telemostRenewHour {
		return false
	}
	nextQuiet := time.Date(now.Year(), now.Month(), now.Day(), telemostRenewHour, 0, 0, 0, now.Location()).Add(24 * time.Hour)
	return expires.Before(nextQuiet)
}

// renewTelemost replaces one client's meeting before its 24 hours are over:
// one client per round, because the API call is slow and the node restarts
// when the document changes. The doctor warns the owner and this keeps the
// carrier alive without him.
func (s Store) renewTelemost(now time.Time) ([]docChange, error) {
	cookies, err := s.telemostCookies()
	if err != nil || cookies == "" {
		return nil, nil // the doctor tells; without cookies nothing can be made
	}
	meetings, err := s.telemostMeetings()
	if err != nil {
		return nil, err
	}
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	for _, c := range clients {
		if !c.Active(now) {
			continue
		}
		i := -1
		for j, d := range c.Docs() {
			if isTelemost(d) {
				i = j
				break
			}
		}
		if i < 0 {
			continue
		}
		if !telemostRenewDue(now, meetings[c.Name].Expires) {
			continue
		}
		uri, expires, err := createTelemostMeeting(cookies)
		if err != nil {
			return nil, nil // the doctor shows why; the next round asks again
		}
		old := c.Docs()[i]
		d := Doc{Transport: telemostType, URL: uri}
		c.setDoc(i, d)
		if err := s.Save(c); err != nil {
			return nil, err
		}
		if err := s.recordTelemostMeeting(c.Name, TelemostExpiry{Created: now, Expires: expires}); err != nil {
			return nil, err
		}
		return []docChange{{Telemost: true, Doc: old, Client: c.Name, New: &d}}, nil
	}
	return nil, nil
}

// cmdTelemostRenew replaces a client's Telemost meeting with a fresh one.
// The API gives every meeting 24 h and cannot extend it or hand out a
// permanent room, so a client that must keep the carrier calls this before
// the old meeting stops working; the doctor warns 6 h in advance.
func cmdTelemostRenew(s Store, args []string, stdout io.Writer) error {
	fs := newFlagSet("telemost renew")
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
	if len(pos) != 1 {
		return errors.New("usage: reflux telemost renew [--no-apply] <client>")
	}
	name := pos[0]
	c, err := s.Get(name)
	if err != nil {
		return err
	}
	idx := -1
	for i, d := range c.Docs() {
		if isTelemost(d) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("%s has no Telemost meeting: reflux telemost create %s", name, name)
	}
	if len(c.Docs()) == 1 {
		return fmt.Errorf("%s has only this document: give it another first, or revoke the client", name)
	}
	cookies, err := s.telemostCookies()
	if err != nil {
		return err
	}
	if cookies == "" {
		return errors.New("no Yandex Telemost cookies saved: run 'reflux telemost login' first")
	}
	uri, expires, err := createTelemostMeeting(cookies)
	if err != nil {
		return err
	}
	// The meeting takes the old one's place: the document order (and with it
	// the priority) stays, and the old link never reaches the pool the way a
	// room or a document would.
	c.setDoc(idx, Doc{Transport: telemostType, URL: uri})
	if err := s.Save(c); err != nil {
		return err
	}
	if err := s.recordTelemostMeeting(name, TelemostExpiry{Created: time.Now(), Expires: expires}); err != nil {
		return err
	}
	fmt.Fprintf(stdout, "%s: new telemost meeting as document %d (priority %d): %s\n", c.Name, idx+1, telemostPriority, uri)
	if !*noApply && c.Active(time.Now()) {
		if err := apply(s, stdout); err != nil {
			return fmt.Errorf("changed, but restarting the node failed: %w", err)
		}
	} else {
		if err := s.SyncConf(c); err != nil {
			return err
		}
	}
	fmt.Fprintf(stdout, "The app picks the change up over the channel by itself (ConfigOffer), or import the new link: reflux show %s\n", c.Name)
	return nil
}

// telemostChangeMessage tells the owner that a meeting was replaced.
func telemostChangeMessage(ch docChange) (string, []any) {
	e := html.EscapeString
	if ch.Err != nil {
		return "docs.telemost.failed", []any{e(ch.Client), e(ch.Err.Error())}
	}
	return "docs.telemost.renewed", []any{e(ch.Client)}
}

func printTelemostStatus(s Store, stdout io.Writer) error {
	st, have, err := s.telemostLogin()
	if err != nil {
		return err
	}
	switch {
	case !have:
		fmt.Fprintln(stdout, "Yandex Telemost: no cookies saved (paste the Cookie header of telemost.yandex.ru into: reflux telemost login)")
	case st.Saved.IsZero():
		fmt.Fprintln(stdout, "Yandex Telemost: cookies saved (time unknown)")
	default:
		fmt.Fprintf(stdout, "Yandex Telemost: cookies saved %s (%d cookie(s))\n", st.Saved.Local().Format("02.01 15:04"), st.Cookies)
	}
	clients, err := s.List()
	if err != nil {
		return err
	}
	meetings, err := s.telemostMeetings()
	if err != nil {
		return err
	}
	var rows []struct {
		name    string
		url     string
		expires time.Time
	}
	for _, c := range clients {
		for _, d := range c.Docs() {
			if isTelemost(d) {
				rows = append(rows, struct {
					name    string
					url     string
					expires time.Time
				}{name: c.Name, url: d.URL, expires: meetings[c.Name].Expires})
			}
		}
	}
	if len(rows) == 0 {
		fmt.Fprintln(stdout, "Clients with telemost: none.")
		return nil
	}
	fmt.Fprintln(stdout, "Clients with telemost:")
	for _, r := range rows {
		line := fmt.Sprintf("  %-16s %s", r.name, r.url)
		if !r.expires.IsZero() {
			line += fmt.Sprintf("  (works until %s, %s left)", r.expires.Local().Format("02.01 15:04"), durationIn(langEN, time.Until(r.expires)))
		}
		fmt.Fprintln(stdout, line)
	}
	return nil
}

// cmdTelemostVP8: reflux telemost vp8 <client> [kf|frame|auto].
//
// The node's Telemost publisher framing (TELEMOST_VP8_MODE): kf is the old
// one-keyframe-per-fragment wire format that every app decodes; frame sends
// one VP8 video frame per publish tick (inter-frames), which only an app with
// the new decoder reads. The setting lives in client.json and is rendered
// into the node container's environment, so apply and update keep it.
// Enable frame on the node only after the app with the new decoder is out.
func cmdTelemostVP8(s Store, args []string, stdout io.Writer) error {
	if len(args) != 1 && len(args) != 2 {
		return errors.New("usage: reflux telemost vp8 <client> [kf|frame|auto]")
	}
	c, err := s.Get(args[0])
	if err != nil {
		return err
	}
	if len(args) == 1 {
		mode := c.TelemostVP8Mode
		if mode == "" {
			mode = "auto (keyframes: the safe default for exits)"
		}
		fmt.Fprintf(stdout, "%s: Telemost VP8 mode %s\n", c.Name, mode)
		return nil
	}
	switch strings.ToLower(args[1]) {
	case "kf", "key", "keyframe":
		args[1] = "kf"
	case "frame", "inter":
		args[1] = "frame"
	case "auto", "default", "":
		args[1] = ""
	default:
		return fmt.Errorf("usage: reflux telemost vp8 <client> [kf|frame|auto] (not %q)", args[1])
	}
	if c.TelemostVP8Mode == args[1] {
		fmt.Fprintf(stdout, "%s already uses Telemost VP8 mode %q.\n", c.Name, args[1])
		return nil
	}
	c.TelemostVP8Mode = args[1]
	if err := s.Save(c); err != nil {
		return err
	}
	if args[1] == "" {
		fmt.Fprintf(stdout, "%s: Telemost VP8 mode back to the default (keyframes on an exit).\n", c.Name)
	} else {
		fmt.Fprintf(stdout, "%s: Telemost VP8 mode %s.\n", c.Name, args[1])
		if args[1] == "frame" {
			fmt.Fprintln(stdout, "frame needs an app with the new decoder (2.1.7 or newer); until then old apps lose Telemost.")
		}
	}
	fmt.Fprintf(stdout, "The node is recreated to pick it up.\n")
	return restartNode(s, c.Name, stdout)
}
