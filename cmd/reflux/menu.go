package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
)

// The interactive menu: plain `reflux` on a terminal or `reflux menu`.
// Model: selected host, section and selected item; actions call the same
// Go functions and fleet JSON code as the CLI commands. Links and keys are
// shown only after a confirmation and are never logged.

const (
	menuActionHost    = "host"
	menuActionList    = "list"
	menuActionStatus  = "status"
	menuActionDoctor  = "doctor"
	menuActionPause   = "pause"
	menuActionResume  = "resume"
	menuActionRestart = "restart"
	menuActionHeal    = "heal"
	menuActionUpdate  = "update"
	menuActionBackup  = "backup"
	menuActionAccess  = "access"
	menuActionQuit    = "quit"
)

var (
	menuArrowStep = 120 * time.Millisecond
	menuNow       = time.Now
)

func menuArrowStepAllowed(kind, last keyKind, lastAt, now time.Time) bool {
	return kind != last || now.Sub(lastAt) >= menuArrowStep
}

type menuItem struct {
	Key    string
	Label  string
	Icon   string
	Action string
}

type menuSection struct {
	Title string
	Items []menuItem
}

// menuModel is the menu state: the selected host, the selected section and
// item, the sections and the header info block.
type menuModel struct {
	Host      string
	HostLabel string
	Section   int
	Selected  int
	Sections  []menuSection
	Info      menuInfo
}

func newMenuModel(host, hostLabel string) menuModel {
	m := menuModel{
		Host:      host,
		HostLabel: hostLabel,
		Info:      menuInfo{Labels: menuInfoLabels},
	}
	m.Sections = []menuSection{
		{Title: "ХОСТ", Items: []menuItem{
			{Key: "h", Label: "Хост: " + hostLabel, Icon: "◈", Action: menuActionHost},
		}},
		{Title: "ОБЗОР", Items: []menuItem{
			{Key: "1", Label: "Список клиентов (list)", Icon: "▤", Action: menuActionList},
			{Key: "2", Label: "Статус (status)", Icon: "◉", Action: menuActionStatus},
			{Key: "3", Label: "Проверка (doctor)", Icon: "○", Action: menuActionDoctor},
		}},
		{Title: "УПРАВЛЕНИЕ", Items: []menuItem{
			{Key: "4", Label: "Пауза (pause)", Icon: "■", Action: menuActionPause},
			{Key: "5", Label: "Продолжить (resume)", Icon: "▶", Action: menuActionResume},
			{Key: "6", Label: "Перезапуск (restart)", Icon: "◷", Action: menuActionRestart},
			{Key: "7", Label: "Лечение (heal)", Icon: "✚", Action: menuActionHeal},
			{Key: "8", Label: "Обновление (update)", Icon: "↑", Action: menuActionUpdate},
			{Key: "9", Label: "Резервная копия (backup)", Icon: "▣", Action: menuActionBackup},
		}},
		{Title: "ДОСТУП", Items: []menuItem{
			{Key: "l", Label: "Ссылка / QR", Icon: "◆", Action: menuActionAccess},
		}},
		{Title: "ВЫХОД", Items: []menuItem{
			{Key: "0", Label: "Выход", Icon: "×", Action: menuActionQuit},
		}},
	}
	return m
}

func (m *menuModel) setHost(host, label string) {
	m.Host, m.HostLabel = host, label
	for si := range m.Sections {
		for ii := range m.Sections[si].Items {
			if m.Sections[si].Items[ii].Action == menuActionHost {
				m.Sections[si].Items[ii].Label = "Хост: " + label
			}
		}
	}
}

// move selects the next (delta > 0) or previous actionable item across all
// sections, wrapping around.
func (m *menuModel) move(delta int) bool {
	total, cur := 0, -1
	for si, s := range m.Sections {
		for ii := range s.Items {
			if si == m.Section && ii == m.Selected {
				cur = total
			}
			total++
		}
	}
	if total == 0 || cur < 0 {
		return false
	}
	target := (cur + delta) % total
	if target < 0 {
		target += total
	}
	idx := 0
	for si, s := range m.Sections {
		for ii := range s.Items {
			if idx == target {
				m.Section, m.Selected = si, ii
				return true
			}
			idx++
		}
	}
	return false
}

func (m *menuModel) selected() menuItem {
	if m.Section >= 0 && m.Section < len(m.Sections) &&
		m.Selected >= 0 && m.Selected < len(m.Sections[m.Section].Items) {
		return m.Sections[m.Section].Items[m.Selected]
	}
	return menuItem{}
}

// itemByKey finds an item by its key and selects it.
func (m *menuModel) itemByKey(key string) (menuItem, bool) {
	for si := range m.Sections {
		for ii := range m.Sections[si].Items {
			if m.Sections[si].Items[ii].Key == key {
				m.Section, m.Selected = si, ii
				return m.Sections[si].Items[ii], true
			}
		}
	}
	return menuItem{}, false
}

// ---- Backend: the same Go functions / fleet JSON as the CLI ----

type menuHostChoice struct {
	Name  string // "local", "all", or a fleet host name
	Label string
}

type menuSnapshot struct {
	Clients string
	Egress  string
	Doctor  string
	Updated time.Time
}

type menuBackend struct {
	Hosts    func() ([]menuHostChoice, string, error)
	Snapshot func(host string) menuSnapshot
	List     func(host string) (string, error)
	Status   func(host string) (string, error)
	Doctor   func(host string) (string, error)
	Clients  func(host string) ([]string, error)
	Pause    func(host, client string) (string, error)
	Resume   func(host, client string) (string, error)
	Restart  func(host string) (string, error)
	Heal     func(host string) (string, error)
	Update   func(host string) (string, error)
	Backup   func(host string) (string, error)
	Access   func(host, client string) (string, error)
}

var menuBackendFor = defaultMenuBackend

func defaultMenuBackend() *menuBackend {
	return &menuBackend{
		Hosts:    menuHostChoices,
		Snapshot: menuDefaultSnapshot,
		List:     func(host string) (string, error) { return menuReadAction(host, menuActionList) },
		Status:   func(host string) (string, error) { return menuReadAction(host, menuActionStatus) },
		Doctor:   func(host string) (string, error) { return menuReadAction(host, menuActionDoctor) },
		Clients:  menuDefaultClients,
		Pause: func(host, client string) (string, error) {
			return menuRunCommand(host, menuActionPause, []string{client})
		},
		Resume: func(host, client string) (string, error) {
			return menuRunCommand(host, menuActionResume, []string{client})
		},
		Restart: func(host string) (string, error) { return menuRunCommand(host, menuActionRestart, nil) },
		Heal:    func(host string) (string, error) { return menuRunCommand(host, menuActionHeal, nil) },
		Update:  func(host string) (string, error) { return menuRunCommand(host, menuActionUpdate, nil) },
		Backup:  func(host string) (string, error) { return menuRunCommand(host, menuActionBackup, nil) },
		Access:  func(host, client string) (string, error) { return menuRunCommand(host, "show", []string{client}) },
	}
}

// menuHostChoices lists "all", every host from fleet.json, or just the
// local machine when there is no fleet config.
func menuHostChoices() ([]menuHostChoice, string, error) {
	cfg, _, err := loadFleet()
	if errors.Is(err, os.ErrNotExist) {
		return []menuHostChoice{{Name: "local", Label: "локально"}}, "local", nil
	}
	if err != nil {
		return nil, "", err
	}
	choices := []menuHostChoice{{Name: "all", Label: "все хосты"}}
	for _, h := range cfg.Hosts {
		label := h.Name
		if h.Role != "" {
			label += " · " + h.Role
		}
		choices = append(choices, menuHostChoice{Name: h.Name, Label: label})
	}
	def := cfg.Default
	if def == "" {
		def = "all"
	}
	return choices, def, nil
}

// menuCollectJSONRaw runs one of the JSON readers (local, one fleet host or
// all hosts) and returns its JSON output, even when the command reports a
// failure after printing it (doctor FAIL, a failed host in --all).
func menuCollectJSONRaw(host, cmd string) ([]byte, error) {
	var buf bytes.Buffer
	var err error
	switch host {
	case "", "local":
		root, derr := dataDir()
		if derr != nil {
			return nil, derr
		}
		s := Store{Root: root}
		switch cmd {
		case menuActionList:
			err = cmdListJSON(s, fleetLocalLabel, &buf)
		case menuActionStatus:
			err = cmdStatusJSON(s, fleetLocalLabel, &buf)
		case menuActionDoctor:
			err = cmdDoctorJSON(s, fleetLocalLabel, &buf)
		default:
			return nil, fmt.Errorf("unknown menu action %q", cmd)
		}
	case "all":
		cfg, _, cerr := loadFleet()
		if cerr != nil {
			return nil, cerr
		}
		err = runAllJSON(cfg, cmd, &buf)
	default:
		cfg, path, cerr := loadFleet()
		if cerr != nil {
			return nil, cerr
		}
		h, ok := cfg.host(host)
		if !ok {
			return nil, fmt.Errorf("host %q is not in %s (hosts: %s)", host, path, strings.Join(cfg.hostNames(), ", "))
		}
		err = runHostJSON(h, cmd, &buf)
	}
	return buf.Bytes(), err
}

func menuDecodeAll(raw []byte) []json.RawMessage {
	var wrap struct {
		Hosts []json.RawMessage `json:"hosts"`
	}
	if json.Unmarshal(raw, &wrap) != nil {
		return nil
	}
	return wrap.Hosts
}

func menuHostErr(raw []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(raw, &e) != nil {
		return ""
	}
	return e.Error
}

func menuEgressUp(state string) bool {
	lc := strings.ToLower(state)
	if strings.Contains(lc, "not running") || strings.Contains(lc, "unhealthy") ||
		strings.Contains(lc, "exited") || strings.Contains(lc, "dead") {
		return false
	}
	return strings.Contains(lc, "running") || strings.HasPrefix(lc, "up ") || strings.Contains(lc, "healthy")
}

func menuSummaryList(host string, raw []byte, err error) string {
	if len(raw) == 0 {
		return "—"
	}
	if host == "all" {
		total, bad := 0, 0
		for _, item := range menuDecodeAll(raw) {
			var l jsonList
			if json.Unmarshal(item, &l) != nil || !l.OK {
				bad++
				continue
			}
			total += len(l.Clients)
		}
		if total == 0 && bad == 0 {
			return "—"
		}
		if bad > 0 {
			return fmt.Sprintf("%d · !%d", total, bad)
		}
		return strconv.Itoa(total)
	}
	var l jsonList
	if json.Unmarshal(raw, &l) != nil || !l.OK {
		return "—"
	}
	return strconv.Itoa(len(l.Clients))
}

func menuSummaryStatus(host string, raw []byte, err error) string {
	if len(raw) == 0 {
		return "—"
	}
	if host == "all" {
		items := menuDecodeAll(raw)
		if len(items) == 0 {
			return "—"
		}
		up := 0
		for _, item := range items {
			var st jsonStatus
			if json.Unmarshal(item, &st) == nil && st.OK && st.Egress != nil && menuEgressUp(st.Egress.Container) {
				up++
			}
		}
		dot := "● "
		if up < len(items) {
			dot = "○ "
		}
		return fmt.Sprintf("%s%d/%d", dot, up, len(items))
	}
	var st jsonStatus
	if json.Unmarshal(raw, &st) != nil || !st.OK || st.Egress == nil {
		return "—"
	}
	if menuEgressUp(st.Egress.Container) {
		return "● " + st.Egress.Container
	}
	return "○ " + st.Egress.Container
}

func menuSummaryDoctor(host string, raw []byte, err error) string {
	if len(raw) == 0 {
		return "—"
	}
	if host == "all" {
		items := menuDecodeAll(raw)
		if len(items) == 0 {
			return "—"
		}
		ok := 0
		for _, item := range items {
			var d jsonDoctor
			if json.Unmarshal(item, &d) == nil && d.OK && d.Problems == 0 && menuHostErr(item) == "" {
				ok++
			}
		}
		if ok == len(items) {
			return fmt.Sprintf("● %d/%d", ok, len(items))
		}
		return fmt.Sprintf("○ %d/%d", ok, len(items))
	}
	var d jsonDoctor
	if json.Unmarshal(raw, &d) != nil || menuHostErr(raw) != "" {
		return "—"
	}
	if d.OK && d.Problems == 0 {
		return "● ok"
	}
	return fmt.Sprintf("○ %d пробл.", d.Problems)
}

// menuDefaultSnapshot fills the header info block from the fleet JSON
// calls, in parallel.
func menuDefaultSnapshot(host string) menuSnapshot {
	type result struct {
		cmd string
		raw []byte
		err error
	}
	ch := make(chan result, 3)
	for _, cmd := range []string{menuActionList, menuActionStatus, menuActionDoctor} {
		go func(cmd string) {
			raw, err := menuCollectJSONRaw(host, cmd)
			ch <- result{cmd: cmd, raw: raw, err: err}
		}(cmd)
	}
	snap := menuSnapshot{Updated: menuNow()}
	for i := 0; i < 3; i++ {
		r := <-ch
		switch r.cmd {
		case menuActionList:
			snap.Clients = menuSummaryList(host, r.raw, r.err)
		case menuActionStatus:
			snap.Egress = menuSummaryStatus(host, r.raw, r.err)
		case menuActionDoctor:
			snap.Doctor = menuSummaryDoctor(host, r.raw, r.err)
		}
	}
	return snap
}

func menuClientsFromJSON(raw []byte) ([]string, error) {
	var l jsonList
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, err
	}
	if !l.OK {
		if l.Error != "" {
			return nil, errors.New(l.Error)
		}
		return nil, errors.New("list failed")
	}
	names := make([]string, 0, len(l.Clients))
	for _, c := range l.Clients {
		names = append(names, c.Name)
	}
	return names, nil
}

func menuDefaultClients(host string) ([]string, error) {
	if host == "all" {
		return nil, errors.New("выберите один хост")
	}
	raw, err := menuCollectJSONRaw(host, menuActionList)
	if len(raw) == 0 {
		if err != nil {
			return nil, err
		}
		return nil, errors.New("нет данных о клиентах")
	}
	return menuClientsFromJSON(raw)
}

// menuReadAction formats one of the read commands from its fleet JSON.
func menuReadAction(host, cmd string) (string, error) {
	raw, err := menuCollectJSONRaw(host, cmd)
	if len(raw) == 0 {
		return "", err
	}
	text := menuFormatAction(host, cmd, raw)
	if text == "" {
		text = strings.TrimSpace(string(raw))
	}
	return text, nil
}

func menuFormatAction(host, cmd string, raw []byte) string {
	switch cmd {
	case menuActionList:
		return menuFormatList(host, raw)
	case menuActionStatus:
		return menuFormatStatus(host, raw)
	case menuActionDoctor:
		return menuFormatDoctor(host, raw)
	}
	return ""
}

func menuFormatList(host string, raw []byte) string {
	var b strings.Builder
	writeOne := func(hostName string, item []byte, heading bool) {
		var l jsonList
		if json.Unmarshal(item, &l) != nil {
			return
		}
		if heading {
			name := l.Host
			if name == "" {
				name = hostName
			}
			fmt.Fprintf(&b, "Хост: %s\n", name)
		}
		if e := menuHostErr(item); e != "" || !l.OK {
			if e == "" {
				e = l.Error
			}
			if e == "" {
				e = "ошибка"
			}
			fmt.Fprintf(&b, "ошибка: %s\n", e)
			return
		}
		if len(l.Clients) == 0 {
			fmt.Fprintln(&b, "клиентов нет")
			return
		}
		fmt.Fprintln(&b, "ИМЯ            ТРАНСПОРТ  ДОК  ДОСТУП     НОДА       КЛИЕНТ     ТРАФИК")
		for _, c := range l.Clients {
			fmt.Fprintf(&b, "%-14s %-10s %-4d %-10s %-10s %-10s ↓%s ↑%s %s\n",
				c.Name, c.Transport, c.Docs, c.Access, c.Node, c.Client,
				humanBytes(c.DownBytes), humanBytes(c.UpBytes), c.Note)
		}
	}
	if host == "all" {
		items := menuDecodeAll(raw)
		for i, item := range items {
			if i > 0 {
				b.WriteString("\n")
			}
			writeOne("", item, true)
		}
	} else {
		writeOne(host, raw, false)
	}
	return strings.TrimRight(b.String(), "\n")
}

func menuFormatStatus(host string, raw []byte) string {
	var b strings.Builder
	writeOne := func(hostName string, item []byte, heading bool) {
		var st jsonStatus
		if json.Unmarshal(item, &st) != nil {
			return
		}
		if heading {
			name := st.Host
			if name == "" {
				name = hostName
			}
			fmt.Fprintf(&b, "Хост: %s\n", name)
		}
		if e := menuHostErr(item); e != "" || !st.OK {
			if e == "" {
				e = st.Error
			}
			if e == "" {
				e = "ошибка"
			}
			fmt.Fprintf(&b, "ошибка: %s\n", e)
			return
		}
		if m := st.HostMetrics; m != nil {
			fmt.Fprintf(&b, "CPU %.0f%% · память %.0f%% (%s / %s) · load %.2f · uptime %s\n",
				m.CPUPercent, m.MemPercent, humanBytes(m.MemUsedBytes), humanBytes(m.MemTotalBytes),
				m.Load1, durationIn(langRU, time.Duration(m.UptimeSeconds)*time.Second))
		}
		if e := st.Egress; e != nil {
			line := "Egress: " + e.Container
			if e.Status != nil {
				world := e.Status.World
				if e.Status.WorldOK {
					world = "● " + world
				} else {
					world = "○ " + world
				}
				ru := e.Status.RUMode
				if e.Status.RUOK {
					ru = "● " + ru
				} else {
					ru = "○ " + ru
				}
				line += " · мир " + world + " · Россия " + ru
			}
			fmt.Fprintln(&b, line)
		}
		if len(st.Clients) == 0 {
			fmt.Fprintln(&b, "Клиентов нет")
		} else {
			names := make([]string, 0, len(st.Clients))
			for _, c := range st.Clients {
				names = append(names, c.Name)
			}
			fmt.Fprintf(&b, "Клиенты (%d): %s\n", len(names), strings.Join(names, ", "))
		}
	}
	if host == "all" {
		items := menuDecodeAll(raw)
		for i, item := range items {
			if i > 0 {
				b.WriteString("\n")
			}
			writeOne("", item, true)
		}
	} else {
		writeOne(host, raw, false)
	}
	return strings.TrimRight(b.String(), "\n")
}

func menuFormatDoctor(host string, raw []byte) string {
	var b strings.Builder
	writeOne := func(hostName string, item []byte, heading bool) {
		var d jsonDoctor
		if json.Unmarshal(item, &d) != nil {
			return
		}
		if heading {
			name := d.Host
			if name == "" {
				name = hostName
			}
			fmt.Fprintf(&b, "Хост: %s\n", name)
		}
		if e := menuHostErr(item); e != "" {
			fmt.Fprintf(&b, "ошибка: %s\n", e)
			return
		}
		for _, f := range d.Findings {
			fmt.Fprintf(&b, "%-4s %-18s %s\n", f.Level, f.Key, f.Text)
		}
		if len(d.Findings) == 0 {
			fmt.Fprintln(&b, "проверок нет")
		}
		fmt.Fprintf(&b, "проблем: %d, предупреждений: %d\n", d.Problems, d.Warnings)
	}
	if host == "all" {
		items := menuDecodeAll(raw)
		for i, item := range items {
			if i > 0 {
				b.WriteString("\n")
			}
			writeOne("", item, true)
		}
	} else {
		writeOne(host, raw, false)
	}
	return strings.TrimRight(b.String(), "\n")
}

// menuRunCommand runs a command through the same local or fleet paths as
// the CLI: runLocal for this machine, captureFleetCommand over ssh for a
// fleet host. Host fields and client names are validated; no URL or secret
// is ever an argument.
func menuRunCommand(host, cmd string, args []string) (string, error) {
	if host == "all" {
		return "", errors.New("выберите один хост: для всех хостов действие недоступно")
	}
	for _, a := range args {
		if err := validName(a); err != nil {
			return "", err
		}
	}
	if host == "" || host == "local" {
		var buf bytes.Buffer
		err := runLocal(cmd, args, false, strings.NewReader(""), &buf)
		return strings.TrimRight(buf.String(), "\n"), err
	}
	cfg, path, err := loadFleet()
	if err != nil {
		return "", err
	}
	h, ok := cfg.host(host)
	if !ok {
		return "", fmt.Errorf("host %q is not in %s", host, path)
	}
	out, errb, err := captureFleetCommand(h, cmd, args)
	text := strings.TrimRight(string(out), "\n")
	if msg := strings.TrimSpace(string(errb)); msg != "" {
		if text != "" {
			text += "\n"
		}
		text += msg
	}
	return text, err
}

// ---- UI ----

var menuActionTitles = map[string]string{
	menuActionHost:    "ВЫБОР ХОСТА",
	menuActionList:    "СПИСОК КЛИЕНТОВ",
	menuActionStatus:  "СТАТУС",
	menuActionDoctor:  "ПРОВЕРКА (DOCTOR)",
	menuActionPause:   "ПАУЗА",
	menuActionResume:  "ПРОДОЛЖИТЬ",
	menuActionRestart: "ПЕРЕЗАПУСК",
	menuActionHeal:    "ЛЕЧЕНИЕ (HEAL)",
	menuActionUpdate:  "ОБНОВЛЕНИЕ",
	menuActionBackup:  "РЕЗЕРВНАЯ КОПИЯ",
	menuActionAccess:  "ССЫЛКА / QR",
	menuActionQuit:    "ВЫХОД",
}

type menuPickOption struct {
	Label string
	Icon  string
}

type menuUI struct {
	backend     *menuBackend
	keys        *keySource
	stdout      io.Writer
	tty         bool
	pal         menuPalette
	choices     []menuHostChoice
	choice      menuHostChoice
	model       menuModel
	lastArrow   keyKind
	lastArrowAt time.Time
}

// runMenu is `reflux menu` (also plain `reflux` on a terminal).
func runMenu(stdin io.Reader, stdout io.Writer) error {
	return runMenuWithBackend(menuBackendFor(), stdin, stdout)
}

func runMenuWithBackend(b *menuBackend, stdin io.Reader, stdout io.Writer) error {
	if b == nil {
		b = defaultMenuBackend()
	}
	ttyIn := isCharDevice(stdin)
	ttyOut := isCharDevice(stdout)
	if f, ok := stdin.(*os.File); ok && ttyIn && ttyOut {
		if restoreRaw, ok := enableRaw(f); ok {
			var once sync.Once
			restore := func() { once.Do(restoreRaw) }
			defer restore()
			sigc := make(chan os.Signal, 1)
			signal.Notify(sigc, os.Interrupt, syscall.SIGTERM)
			done := make(chan struct{})
			defer func() {
				close(done)
				signal.Stop(sigc)
			}()
			go func() {
				select {
				case <-sigc:
					restore()
					fmt.Fprint(stdout, "\x1b[0m")
					os.Exit(130)
				case <-done:
				}
			}()
		}
	}
	keys := newKeySource(stdin)
	defer keys.close()
	ui := &menuUI{
		backend:   b,
		keys:      keys,
		stdout:    stdout,
		tty:       ttyOut,
		pal:       ashPalette(ttyOut),
		lastArrow: -1,
	}
	choices, def, err := b.Hosts()
	if err != nil {
		return err
	}
	if len(choices) == 0 {
		return errors.New("no hosts: fleet.json has no hosts")
	}
	ui.choices = choices
	ui.choice = choices[0]
	for _, c := range choices {
		if c.Name == def {
			ui.choice = c
			break
		}
	}
	ui.model = newMenuModel(ui.choice.Name, ui.choice.Label)
	ui.refreshInfo()
	return ui.runMain()
}

func (ui *menuUI) refreshInfo() {
	var snap menuSnapshot
	if ui.backend.Snapshot != nil {
		snap = ui.backend.Snapshot(ui.choice.Name)
	}
	if snap.Updated.IsZero() {
		snap.Updated = menuNow()
	}
	dash := func(s string) string {
		if s == "" {
			return "—"
		}
		return s
	}
	ui.model.setHost(ui.choice.Name, ui.choice.Label)
	ui.model.Info = menuInfo{
		Labels: menuInfoLabels,
		Values: [5]string{
			ui.choice.Label,
			dash(snap.Clients),
			dash(snap.Egress),
			dash(snap.Doctor),
			snap.Updated.Format("15:04:05"),
		},
	}
}

func (ui *menuUI) draw(frame string) {
	if ui.tty {
		_, _ = io.WriteString(ui.stdout, "\x1b[H\x1b[J")
	}
	_, _ = io.WriteString(ui.stdout, frame)
}

func (ui *menuUI) runMain() error {
	for {
		ui.draw(renderMainFrame(&ui.model, ui.pal))
	read:
		for {
			ev := ui.keys.read(0)
			if ev.kind == keyEOF {
				return nil
			}
			switch ev.kind {
			case keyUp, keyDown, keyLeft, keyRight:
				now := menuNow()
				if !menuArrowStepAllowed(ev.kind, ui.lastArrow, ui.lastArrowAt, now) {
					continue
				}
				ui.lastArrow, ui.lastArrowAt = ev.kind, now
				d := 1
				if ev.kind == keyUp || ev.kind == keyLeft {
					d = -1
				}
				ui.model.move(d)
				break read
			case keyEnter:
				ui.lastArrow = -1
				quit := ui.runAction(ui.model.selected().Action)
				if quit {
					return nil
				}
				break read
			case keyEsc, keyCtrlD, keyCtrlC:
				return nil
			case keyRune:
				ui.lastArrow = -1
				k := normalizeMenuKey(ev.r)
				if k == 'q' || k == '0' {
					return nil
				}
				if item, ok := ui.model.itemByKey(string(k)); ok {
					quit := ui.runAction(item.Action)
					if quit {
						return nil
					}
					break read
				}
			}
		}
	}
}

func (ui *menuUI) runAction(action string) bool {
	title := menuActionTitles[action]
	if title == "" {
		title = strings.ToUpper(action)
	}
	switch action {
	case menuActionQuit:
		return true
	case menuActionHost:
		choice, back, quit := ui.pickHost()
		if quit {
			return true
		}
		if back {
			return false
		}
		ui.choice = choice
		ui.refreshInfo()
		return false
	case menuActionList, menuActionStatus, menuActionDoctor:
		var text string
		var err error
		switch action {
		case menuActionList:
			if ui.backend.List != nil {
				text, err = ui.backend.List(ui.choice.Name)
			}
		case menuActionStatus:
			if ui.backend.Status != nil {
				text, err = ui.backend.Status(ui.choice.Name)
			}
		case menuActionDoctor:
			if ui.backend.Doctor != nil {
				text, err = ui.backend.Doctor(ui.choice.Name)
			}
		}
		return ui.showResult(title, menuResultText(text, err))
	case menuActionPause, menuActionResume:
		if ui.choice.Name == "all" {
			return ui.showResult(title, "Выберите один хост: для всех хостов действие недоступно.")
		}
		client, back, quit := ui.pickClient(title)
		if quit {
			return true
		}
		if back {
			return false
		}
		var text string
		var err error
		if action == menuActionPause && ui.backend.Pause != nil {
			text, err = ui.backend.Pause(ui.choice.Name, client)
		} else if action == menuActionResume && ui.backend.Resume != nil {
			text, err = ui.backend.Resume(ui.choice.Name, client)
		}
		quit = ui.showResult(title+" · "+client, menuResultText(text, err))
		if quit {
			return true
		}
		ui.refreshInfo()
		return false
	case menuActionRestart, menuActionHeal, menuActionUpdate, menuActionBackup:
		if ui.choice.Name == "all" {
			return ui.showResult(title, "Выберите один хост: для всех хостов действие недоступно.")
		}
		var text string
		var err error
		switch action {
		case menuActionRestart:
			if ui.backend.Restart != nil {
				text, err = ui.backend.Restart(ui.choice.Name)
			}
		case menuActionHeal:
			if ui.backend.Heal != nil {
				text, err = ui.backend.Heal(ui.choice.Name)
			}
		case menuActionUpdate:
			if ui.backend.Update != nil {
				text, err = ui.backend.Update(ui.choice.Name)
			}
		case menuActionBackup:
			if ui.backend.Backup != nil {
				text, err = ui.backend.Backup(ui.choice.Name)
			}
		}
		quit := ui.showResult(title, menuResultText(text, err))
		if quit {
			return true
		}
		ui.refreshInfo()
		return false
	case menuActionAccess:
		if ui.choice.Name == "all" {
			return ui.showResult(title, "Выберите один хост: ссылка и ключ есть только у одного хоста.")
		}
		client, back, quit := ui.pickClient(title)
		if quit {
			return true
		}
		if back {
			return false
		}
		yes, quit := ui.confirmAccess(client)
		if quit {
			return true
		}
		if !yes {
			return false
		}
		var text string
		var err error
		if ui.backend.Access != nil {
			text, err = ui.backend.Access(ui.choice.Name, client)
		}
		return ui.showResult(title+" · "+client, menuResultText(text, err))
	}
	return false
}

func (ui *menuUI) pickHost() (menuHostChoice, bool, bool) {
	opts := make([]menuPickOption, len(ui.choices))
	cur := 0
	for i, c := range ui.choices {
		opts[i] = menuPickOption{Label: c.Label, Icon: "◈"}
		if c.Name == ui.choice.Name {
			cur = i
		}
	}
	idx, back, quit := ui.pick("ВЫБОР ХОСТА", opts, cur, menuMainHint)
	if quit || back {
		return menuHostChoice{}, back, quit
	}
	return ui.choices[idx], false, false
}

func (ui *menuUI) pickClient(title string) (string, bool, bool) {
	if ui.backend.Clients == nil {
		return "", true, false
	}
	names, err := ui.backend.Clients(ui.choice.Name)
	if err != nil {
		quit := ui.showResult(title, menuResultText("", err))
		return "", true, quit
	}
	if len(names) == 0 {
		quit := ui.showResult(title, "клиентов нет")
		return "", true, quit
	}
	if len(names) == 1 {
		return names[0], false, false
	}
	opts := make([]menuPickOption, len(names))
	for i, n := range names {
		opts[i] = menuPickOption{Label: n, Icon: "◇"}
	}
	idx, back, quit := ui.pick(title, opts, 0, menuMainHint)
	if quit || back {
		return "", true, quit
	}
	return names[idx], false, false
}

func menuOptionKey(i int) string {
	if i < 9 {
		return strconv.Itoa(i + 1)
	}
	return string(rune('a' + (i-9)%26))
}

// pick shows a choice list: arrows move, Enter selects, a digit (or the
// item's key) selects at once, q/Esc/Ctrl+D goes back, 0 exits the menu.
func (ui *menuUI) pick(title string, opts []menuPickOption, selected int, footer string) (int, bool, bool) {
	if len(opts) == 1 {
		return 0, false, false
	}
	if selected < 0 || selected >= len(opts) {
		selected = 0
	}
	items := make([]menuItem, len(opts))
	for i, o := range opts {
		icon := o.Icon
		if icon == "" {
			icon = "◇"
		}
		items[i] = menuItem{Key: menuOptionKey(i), Label: o.Label, Icon: icon, Action: strconv.Itoa(i)}
	}
	pm := menuModel{
		Host: ui.model.Host, HostLabel: ui.model.HostLabel,
		Info:     ui.model.Info,
		Sections: []menuSection{{Title: title, Items: items}},
	}
	lastArrow, lastAt := keyKind(-1), time.Time{}
	pm.Selected = selected
	for {
		ui.draw(renderFrame(pm.Info, renderMenuSections(&pm, ui.pal), footer, ui.pal))
	read:
		for {
			ev := ui.keys.read(0)
			if ev.kind == keyEOF {
				return 0, false, false
			}
			switch ev.kind {
			case keyUp, keyDown, keyLeft, keyRight:
				now := menuNow()
				if !menuArrowStepAllowed(ev.kind, lastArrow, lastAt, now) {
					continue
				}
				lastArrow, lastAt = ev.kind, now
				d := 1
				if ev.kind == keyUp || ev.kind == keyLeft {
					d = -1
				}
				pm.Selected = (pm.Selected + d + len(items)) % len(items)
				break read
			case keyEnter:
				return pm.Selected, false, false
			case keyEsc, keyCtrlD, keyCtrlC:
				return 0, true, false
			case keyRune:
				k := normalizeMenuKey(ev.r)
				if k == 'q' {
					return 0, true, false
				}
				if k == '0' {
					return 0, false, true
				}
				for i, it := range items {
					if it.Key == string(k) {
						pm.Selected = i
						return i, false, false
					}
				}
			}
		}
	}
}

func (ui *menuUI) confirmAccess(client string) (yes, quit bool) {
	lines := []string{
		fmt.Sprintf("Показать ссылку и ключ клиента %s?", client),
		"Ссылка и ключ дают доступ к каналу; в журнал они не пишутся.",
	}
	for {
		ui.draw(renderPanelFrame(&ui.model, "ССЫЛКА / QR · ПОДТВЕРЖДЕНИЕ", lines, "y/д — показать · q — назад", ui.pal))
		ev := ui.keys.read(0)
		if ev.kind == keyEOF {
			return false, false
		}
		switch ev.kind {
		case keyEsc, keyCtrlD, keyCtrlC, keyEnter:
			return false, false
		case keyRune:
			raw := unicode.ToLower(ev.r)
			if raw == '0' {
				return false, true
			}
			if raw == 'д' || raw == 'y' {
				return true, false
			}
			if raw == 'н' || raw == 'n' {
				return false, false
			}
			switch normalizeMenuKey(ev.r) {
			case 'q':
				return false, false
			case '0':
				return false, true
			case 'y':
				return true, false
			case 'n':
				return false, false
			}
		}
	}
}

func (ui *menuUI) showResult(title, text string) (quit bool) {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = []string{"готово"}
	}
	footer := "любая клавиша — назад · 0 — выход"
	for {
		ui.draw(renderPanelFrame(&ui.model, title, lines, footer, ui.pal))
		ev := ui.keys.read(0)
		if ev.kind == keyEOF {
			return false
		}
		if ev.kind == keyRune && normalizeMenuKey(ev.r) == '0' {
			return true
		}
		return false
	}
}

func menuResultText(text string, err error) string {
	text = strings.TrimRight(text, "\n")
	if err == nil {
		if text == "" {
			return "готово"
		}
		return text
	}
	msg := "ошибка: " + err.Error()
	if text == "" {
		return msg
	}
	if strings.Contains(text, err.Error()) {
		return text
	}
	return text + "\n" + msg
}
