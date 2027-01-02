package main

import (
	"bytes"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

var ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func stripANSI(s string) string { return ansiRe.ReplaceAllString(s, "") }

func visibleWidth(line string) int { return runeLen(stripANSI(line)) }

func menuTestInfo() menuInfo {
	return menuInfo{
		Labels: menuInfoLabels,
		Values: [5]string{"edge · primary", "2", "● running", "● ok", "10:11:12"},
	}
}

func TestMenuFrameLayoutAndPalette(t *testing.T) {
	m := newMenuModel("edge", "edge · primary")
	m.Info = menuTestInfo()

	plain := renderMainFrame(&m, ashPalette(false))
	if strings.Contains(plain, "\x1b") {
		t.Fatalf("uncolored frame contains ANSI:\n%q", plain)
	}
	lines := strings.Split(strings.TrimSuffix(plain, "\n"), "\n")
	if len(lines) < 12 {
		t.Fatalf("frame has %d lines:\n%s", len(lines), plain)
	}
	for i, line := range lines {
		if w := visibleWidth(line); w > menuWidth {
			t.Errorf("plain line %d is %d columns wide (max %d): %q", i+1, w, menuWidth, line)
		}
	}
	if got := runeLen(lines[0]); got != menuWidth || !strings.HasPrefix(lines[0], "─") {
		t.Errorf("top rule = %q (%d columns), want a dashed %d-column rule", lines[0], got, menuWidth)
	}
	if !strings.HasPrefix(lines[1], "█") || !strings.HasPrefix(lines[5], "█") {
		t.Errorf("header logo lines do not start at column 0:\n%s", strings.Join(lines[:7], "\n"))
	}
	// Five logo rows with the info block beside them, then the second rule.
	for i := 1; i <= 5; i++ {
		if !strings.Contains(lines[i], menuInfoLabels[i-1]) {
			t.Errorf("header row %d lacks info label %q: %q", i, menuInfoLabels[i-1], lines[i])
		}
	}
	if !strings.HasPrefix(lines[6], "─") {
		t.Errorf("header bottom rule = %q", lines[6])
	}
	for _, want := range []string{
		"ХОСТ", "ОБЗОР", "УПРАВЛЕНИЕ", "ДОСТУП", "ВЫХОД",
		"[h]", "[1]", "[2]", "[3]", "[4]", "[5]", "[6]", "[7]", "[8]", "[9]", "[l]", "[0]",
		"Список клиентов (list)", "Статус (status)", "Проверка (doctor)",
		"Пауза (pause)", "Продолжить (resume)", "Перезапуск (restart)",
		"Лечение (heal)", "Обновление (update)", "Резервная копия (backup)",
		"Ссылка / QR", "Выход", "10:11:12", "↑↓ · Enter · q",
	} {
		if !strings.Contains(plain, want) {
			t.Errorf("frame lacks %q:\n%s", want, plain)
		}
	}
	if !strings.Contains(plain, "»") {
		t.Errorf("selected row pointer » missing:\n%s", plain)
	}

	colored := renderMainFrame(&m, ashPalette(true))
	for _, code := range []string{
		"38;2;167;178;189", // accents #A7B2BD
		"38;2;191;176;186", // #BFB0BA (keys, dot)
		"38;2;223;226;230", // TXT #DFE2E6
		"38;2;246;247;249", // BR #F6F7F9
		"38;2;160;166;174", // MUT #A0A6AE
		"38;2;120;127;135", // RULE #787F87
		"38;2;192;141;150", // SEC #C08D96
		"38;2;201;208;214", // logo #C9D0D6
		"38;2;170;179;188", // #AAB3BC
		"38;2;140;149;159", // #8C959F
		"\x1b[1;4m",        // bright bold underline selected label
		"\x1b[1m",
	} {
		if !strings.Contains(colored, code) {
			t.Errorf("colored frame lacks %q", code)
		}
	}
	if strings.Contains(colored, "\x1b[48;") {
		t.Error("colored frame has a background fill")
	}
	for i, line := range strings.Split(strings.TrimSuffix(colored, "\n"), "\n") {
		if w := visibleWidth(line); w > menuWidth {
			t.Errorf("colored line %d is %d columns wide: %q", i+1, w, stripANSI(line))
			break
		}
	}

	// Long info values are cut; the frame never passes 78 columns.
	long := m
	long.Info.Values[0] = strings.Repeat("очень длинное имя ", 8)
	long.Info.Values[1] = strings.Repeat("9999 ", 8)
	longFrame := renderMainFrame(&long, ashPalette(true))
	for i, line := range strings.Split(strings.TrimSuffix(longFrame, "\n"), "\n") {
		if w := visibleWidth(line); w > menuWidth {
			t.Errorf("long frame line %d is %d columns wide", i+1, w)
		}
	}
	longPanel := renderPanelFrame(&long, "ЗАГОЛОВОК", []string{strings.Repeat("x", 200)}, "любая клавиша — назад", ashPalette(false))
	for i, line := range strings.Split(strings.TrimSuffix(longPanel, "\n"), "\n") {
		if w := visibleWidth(line); w > menuWidth {
			t.Errorf("panel line %d is %d columns wide", i+1, w)
		}
	}
}

func TestMenuArrowStepAllowed(t *testing.T) {
	t0 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.Local)
	if !menuArrowStepAllowed(keyDown, keyKind(-1), time.Time{}, t0) {
		t.Error("first arrow was not allowed")
	}
	if menuArrowStepAllowed(keyDown, keyDown, t0, t0.Add(30*time.Millisecond)) {
		t.Error("repeat after 30ms was allowed, want the 120ms throttle")
	}
	if menuArrowStepAllowed(keyDown, keyDown, t0, t0.Add(119*time.Millisecond)) {
		t.Error("repeat after 119ms was allowed")
	}
	if !menuArrowStepAllowed(keyDown, keyDown, t0, t0.Add(120*time.Millisecond)) {
		t.Error("repeat after 120ms was not allowed")
	}
	if !menuArrowStepAllowed(keyUp, keyDown, t0, t0.Add(10*time.Millisecond)) {
		t.Error("a different arrow was throttled")
	}
}

type fakeMenu struct {
	mu        sync.Mutex
	calls     []string
	snapCalls []string
	hosts     []menuHostChoice
	def       string
	snapshots map[string]menuSnapshot
	clients   map[string][]string
	texts     map[string]string
	access    string
}

func newFakeMenu() *fakeMenu {
	updated := time.Date(2027, 1, 2, 10, 11, 12, 0, time.Local)
	return &fakeMenu{
		hosts: []menuHostChoice{
			{Name: "all", Label: "все хосты"},
			{Name: "edge", Label: "edge · primary"},
			{Name: "aeza", Label: "aeza · reserve"},
		},
		def: "edge",
		snapshots: map[string]menuSnapshot{
			"all":  {Clients: "2", Egress: "● 2/2", Doctor: "● 2/2", Updated: updated},
			"edge": {Clients: "1", Egress: "● running", Doctor: "● ok", Updated: updated},
			"aeza": {Clients: "1", Egress: "● running", Doctor: "● ok", Updated: updated},
		},
		clients: map[string][]string{"edge": {"phone"}, "aeza": {"laptop"}},
		texts: map[string]string{
			"list": "LIST-OUT", "status": "STATUS-OUT", "doctor": "DOCTOR-OUT",
			"pause": "PAUSED-OUT", "resume": "RESUMED-OUT", "restart": "RESTARTED-OUT",
			"heal": "HEALED-OUT", "update": "UPDATED-OUT", "backup": "BACKUP-OUT",
		},
		access: "ACCESS-LINK-SECRET",
	}
}

func (f *fakeMenu) record(s string) {
	f.mu.Lock()
	f.calls = append(f.calls, s)
	f.mu.Unlock()
}

func (f *fakeMenu) callList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (f *fakeMenu) snapList() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.snapCalls...)
}

func (f *fakeMenu) backend() *menuBackend {
	read := func(action string) func(string) (string, error) {
		return func(host string) (string, error) {
			f.record(action + ":" + host)
			return f.texts[action], nil
		}
	}
	clientCmd := func(action string) func(string, string) (string, error) {
		return func(host, client string) (string, error) {
			f.record(action + ":" + host + ":" + client)
			return f.texts[action], nil
		}
	}
	oneCmd := func(action string) func(string) (string, error) {
		return func(host string) (string, error) {
			f.record(action + ":" + host)
			return f.texts[action], nil
		}
	}
	return &menuBackend{
		Hosts: func() ([]menuHostChoice, string, error) { return f.hosts, f.def, nil },
		Snapshot: func(host string) menuSnapshot {
			f.mu.Lock()
			f.snapCalls = append(f.snapCalls, host)
			f.mu.Unlock()
			if s, ok := f.snapshots[host]; ok {
				return s
			}
			return menuSnapshot{Clients: "—", Egress: "—", Doctor: "—", Updated: time.Now()}
		},
		List:   read("list"),
		Status: read("status"),
		Doctor: read("doctor"),
		Clients: func(host string) ([]string, error) {
			return f.clients[host], nil
		},
		Pause:   clientCmd("pause"),
		Resume:  clientCmd("resume"),
		Restart: oneCmd("restart"),
		Heal:    oneCmd("heal"),
		Update:  oneCmd("update"),
		Backup:  oneCmd("backup"),
		Access: func(host, client string) (string, error) {
			f.record("access:" + host + ":" + client)
			return f.access, nil
		},
	}
}

func runMenuInput(t *testing.T, fb *fakeMenu, input string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := runMenuWithBackend(fb.backend(), strings.NewReader(input), &out)
	return out.String(), err
}

func TestMenuNavigationFakeInput(t *testing.T) {
	t.Run("arrows and Enter run list", func(t *testing.T) {
		fb := newFakeMenu()
		out, err := runMenuInput(t, fb, "\x1b[B\r q")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 1 || got[0] != "list:edge" {
			t.Errorf("calls = %v, want [list:edge]", got)
		}
		if !strings.Contains(out, "LIST-OUT") {
			t.Errorf("result screen lacks LIST-OUT:\n%s", out)
		}
		if strings.Contains(out, "\x1b") {
			t.Errorf("non-tty menu output has ANSI:\n%q", out)
		}
	})
	t.Run("digits select directly", func(t *testing.T) {
		fb := newFakeMenu()
		out, err := runMenuInput(t, fb, "3q0")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 1 || got[0] != "doctor:edge" {
			t.Errorf("calls = %v, want [doctor:edge]", got)
		}
		if !strings.Contains(out, "DOCTOR-OUT") {
			t.Errorf("output lacks DOCTOR-OUT:\n%s", out)
		}
	})
	t.Run("Russian layout maps to keys", func(t *testing.T) {
		fb := newFakeMenu()
		// р -> h opens the host picker; 3 picks aeza; й -> q exits.
		out, err := runMenuInput(t, fb, "р3й")
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, h := range fb.snapList() {
			if h == "aeza" {
				seen = true
			}
		}
		if !seen {
			t.Errorf("host picker did not switch to aeza; snapshots %v", fb.snapList())
		}
		if !strings.Contains(out, "Хост: aeza") {
			t.Errorf("new host not drawn:\n%s", out)
		}
	})
	t.Run("pause picks client and runs", func(t *testing.T) {
		fb := newFakeMenu()
		out, err := runMenuInput(t, fb, "4 0")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 1 || got[0] != "pause:edge:phone" {
			t.Errorf("calls = %v, want [pause:edge:phone]", got)
		}
		if !strings.Contains(out, "PAUSED-OUT") {
			t.Errorf("output lacks PAUSED-OUT:\n%s", out)
		}
	})
	t.Run("mutation on all hosts is refused", func(t *testing.T) {
		fb := newFakeMenu()
		// h -> host picker, 1 -> all hosts, 6 -> restart (refused), space -> back, 0 -> exit
		out, err := runMenuInput(t, fb, "h16 0")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 0 {
			t.Errorf("calls = %v, want none", got)
		}
		if !strings.Contains(out, "Выберите один хост") {
			t.Errorf("output lacks the refusal:\n%s", out)
		}
	})
	t.Run("arrow hold is throttled to 120ms", func(t *testing.T) {
		fb := newFakeMenu()
		oldNow := menuNow
		t.Cleanup(func() { menuNow = oldNow })
		t0 := time.Date(2027, 1, 2, 10, 0, 0, 0, time.Local)
		times := []time.Time{t0, t0.Add(30 * time.Millisecond), t0.Add(140 * time.Millisecond)}
		n := 0
		menuNow = func() time.Time {
			if n < len(times) {
				v := times[n]
				n++
				return v
			}
			return t0.Add(time.Second)
		}
		// Three downs: host -> list (t0), repeat skipped (t0+30ms), status
		// (t0+140ms); Enter runs status.
		out, err := runMenuInput(t, fb, "\x1b[B\x1b[B\x1b[B\r 0")
		if err != nil {
			t.Fatal(err)
		}
		got := fb.callList()
		if len(got) != 1 || got[0] != "status:edge" {
			t.Errorf("calls = %v, want [status:edge] (a held arrow moved twice)", got)
		}
		if !strings.Contains(out, "STATUS-OUT") {
			t.Errorf("output lacks STATUS-OUT:\n%s", out)
		}
	})
}

func TestMenuAccessNeedsConfirmation(t *testing.T) {
	t.Run("declined shows no link", func(t *testing.T) {
		fb := newFakeMenu()
		out, err := runMenuInput(t, fb, "ln0")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 0 {
			t.Errorf("access ran without confirmation: %v", got)
		}
		if strings.Contains(out, "ACCESS-LINK-SECRET") {
			t.Errorf("link shown after declining:\n%s", out)
		}
		if !strings.Contains(out, "Показать ссылку и ключ клиента phone?") {
			t.Errorf("confirmation question missing:\n%s", out)
		}
		if !strings.Contains(out, "y/д — показать · q — назад") {
			t.Errorf("confirmation footer does not name y/д:\n%s", out)
		}
	})
	t.Run("confirmed shows the link", func(t *testing.T) {
		fb := newFakeMenu()
		out, err := runMenuInput(t, fb, "ly 0")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 1 || got[0] != "access:edge:phone" {
			t.Errorf("calls = %v, want [access:edge:phone]", got)
		}
		if !strings.Contains(out, "ACCESS-LINK-SECRET") {
			t.Errorf("confirmed link missing:\n%s", out)
		}
		if strings.Contains(out, "\x1b") {
			t.Errorf("non-tty output has ANSI:\n%q", out)
		}
	})
	t.Run("several clients pick one", func(t *testing.T) {
		fb := newFakeMenu()
		fb.clients["edge"] = []string{"phone", "laptop"}
		out, err := runMenuInput(t, fb, "l2y 0")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 1 || got[0] != "access:edge:laptop" {
			t.Errorf("calls = %v, want [access:edge:laptop]", got)
		}
		if !strings.Contains(out, "ACCESS-LINK-SECRET") {
			t.Errorf("confirmed link missing:\n%s", out)
		}
	})
	t.Run("declined via Russian нет", func(t *testing.T) {
		fb := newFakeMenu()
		_, err := runMenuInput(t, fb, "lн0")
		if err != nil {
			t.Fatal(err)
		}
		if got := fb.callList(); len(got) != 0 {
			t.Errorf("access ran after Cyrillic no: %v", got)
		}
	})
}

func TestMenuCommandPathAndTTYDetection(t *testing.T) {
	fb := newFakeMenu()
	oldBackend := menuBackendFor
	menuBackendFor = fb.backend
	t.Cleanup(func() { menuBackendFor = oldBackend })

	// `reflux menu` with injected buffers runs the menu without ANSI.
	var out bytes.Buffer
	if err := run([]string{"menu"}, strings.NewReader("q"), &out); err != nil {
		t.Fatalf("menu: %v", err)
	}
	if strings.Contains(out.String(), "\x1b") {
		t.Errorf("menu on a buffer has ANSI:\n%q", out.String())
	}
	if !strings.Contains(out.String(), "ОБЗОР") || len(fb.snapList()) != 1 || fb.snapList()[0] != "edge" {
		t.Errorf("menu did not start on the default host: snaps %v\n%s", fb.snapList(), out.String())
	}
	// Flags that do not belong to menu are refused.
	if err := run([]string{"menu", "extra"}, nil, &out); err == nil {
		t.Error("menu extra accepted")
	}
	if err := run([]string{"--json", "menu"}, nil, &out); err == nil || !strings.Contains(err.Error(), "--json") {
		t.Errorf("--json menu: %v", err)
	}
	if err := run([]string{"--host", "edge", "menu"}, nil, &out); err == nil {
		t.Error("--host menu accepted")
	}

	// No arguments with pipes stays the usage text, not the menu.
	out.Reset()
	if err := run(nil, strings.NewReader("q"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "USAGE") {
		t.Errorf("plain reflux on a pipe did not print usage:\n%s", out.String())
	}
	if strings.Contains(out.String(), "ОБЗОР") {
		t.Errorf("plain reflux on a pipe opened the menu:\n%s", out.String())
	}

	// isCharDevice: regular buffers/files are not terminals; /dev/null is a
	// character device.
	if isCharDevice(bytes.NewReader(nil)) || isCharDevice(&bytes.Buffer{}) {
		t.Error("in-memory reader/writer reported as a terminal")
	}
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		t.Skipf("cannot open %s: %v", os.DevNull, err)
	}
	defer devNull.Close()
	if !isCharDevice(devNull) {
		t.Errorf("%s not detected as a character device", os.DevNull)
	}
	// Both char devices and no arguments: plain `reflux` opens the menu.
	devIn, err := os.OpenFile(os.DevNull, os.O_RDONLY, 0)
	if err != nil {
		t.Skipf("cannot open %s: %v", os.DevNull, err)
	}
	defer devIn.Close()
	snapsBefore := len(fb.snapList())
	if err := run(nil, devIn, devNull); err != nil {
		t.Errorf("plain reflux on char devices: %v", err)
	}
	if len(fb.snapList()) != snapsBefore+1 {
		t.Error("plain reflux on character devices did not open the menu")
	}
}

func TestMenuHostChoicesFromFleet(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	choices, def, err := menuHostChoices()
	if err != nil {
		t.Fatal(err)
	}
	if def != "edge" || len(choices) != 3 {
		t.Fatalf("choices = %+v, default %q", choices, def)
	}
	if choices[0].Name != "all" || choices[0].Label != "все хосты" ||
		choices[1].Name != "edge" || choices[1].Label != "edge · primary" ||
		choices[2].Name != "aeza" || choices[2].Label != "aeza · reserve" {
		t.Errorf("choices = %+v", choices)
	}

	t.Setenv("REFLUX_FLEET", t.TempDir()+"/missing.json")
	choices, def, err = menuHostChoices()
	if err != nil || len(choices) != 1 || choices[0].Name != "local" || def != "local" {
		t.Errorf("without fleet: choices=%+v default=%q err=%v", choices, def, err)
	}
}

// The default backend's list action uses the same local JSON reader as
// `reflux list --json`, so a client's URL or key never appears in the menu.
func TestMenuDefaultListActionUsesJSON(t *testing.T) {
	t.Setenv("REFLUX_HOME", t.TempDir())
	t.Setenv("REFLUX_FLEET", t.TempDir()+"/missing.json")
	fakeDocker(t, "")
	if err := run([]string{"add", "phone", "--url", testURL, "--no-apply"}, nil, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	text, err := menuReadAction("local", menuActionList)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "phone") {
		t.Errorf("list output lacks the client:\n%s", text)
	}
	if strings.Contains(text, testURL) || strings.Contains(text, "Encryption") {
		t.Errorf("list output leaks client config:\n%s", text)
	}
}
