package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func testFleetConfig() fleetConfig {
	return fleetConfig{
		Default: "edge",
		Hosts: []fleetHost{
			{Name: "edge", SSH: "ru-vps", SudoUser: "reflux", Bin: "/home/reflux/.local/bin/reflux", Home: "/home/reflux/reflux", Role: "primary"},
			{Name: "aeza", SSH: "mesh", Role: "reserve"},
		},
	}
}

func writeFleetFile(t *testing.T, cfg fleetConfig, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fleet.json")
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b, mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeRawFleet(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "fleet.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// sshRecorder replaces runFleetSSH for a test.
type sshRecorder struct {
	mu      sync.Mutex
	calls   [][]string
	respond func(args []string) (stdout, stderr string, err error)
}

func (r *sshRecorder) snapshot() [][]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]string, len(r.calls))
	for i, c := range r.calls {
		out[i] = append([]string(nil), c...)
	}
	return out
}

func (r *sshRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func fakeFleetSSH(t *testing.T, respond func(args []string) (stdout, stderr string, err error)) *sshRecorder {
	t.Helper()
	r := &sshRecorder{respond: respond}
	old := runFleetSSH
	oldErr := fleetStderr
	runFleetSSH = func(stdout, stderr io.Writer, args ...string) error {
		r.mu.Lock()
		r.calls = append(r.calls, append([]string(nil), args...))
		response := r.respond
		r.mu.Unlock()
		var out, errOut string
		var err error
		if response != nil {
			out, errOut, err = response(args)
		}
		_, _ = io.WriteString(stdout, out)
		_, _ = io.WriteString(stderr, errOut)
		return err
	}
	fleetStderr = io.Discard
	t.Cleanup(func() {
		runFleetSSH = old
		fleetStderr = oldErr
	})
	return r
}

// sshHost returns the destination after "--" in fleet ssh arguments.
func sshHost(args []string) string {
	for i, a := range args {
		if a == "--" && i+1 < len(args) {
			return args[i+1]
		}
	}
	return ""
}

// sshRemote returns the remote command tokens after the destination.
func sshRemote(args []string) []string {
	for i, a := range args {
		if a == "--" && i+2 < len(args) {
			return args[i+2:]
		}
	}
	return nil
}

func TestLoadFleetConfigDefaultsAndValidation(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	cfg, gotPath, err := loadFleet()
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != path || cfg.Default != "edge" || len(cfg.Hosts) != 2 {
		t.Fatalf("loaded %+v from %s", cfg, gotPath)
	}
	edge := cfg.Hosts[0]
	if edge.SSH != "ru-vps" || edge.SudoUser != "reflux" || edge.Bin != "/home/reflux/.local/bin/reflux" ||
		edge.Home != "/home/reflux/reflux" || edge.Role != "primary" {
		t.Errorf("edge = %+v", edge)
	}
	aeza := cfg.Hosts[1]
	if aeza.SudoUser != "reflux" || aeza.Bin != "/home/reflux/.local/bin/reflux" || aeza.Home != "/home/reflux/reflux" {
		t.Errorf("defaults not applied: %+v", aeza)
	}

	// The config names where commands go: it must not be readable by others.
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadFleet(); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("0644 config: %v, want a 0600 error", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}

	bad := []struct{ name, body, want string }{
		{"unknown field", `{"token":"x","hosts":[{"name":"edge","ssh":"ru-vps"}]}`, "unknown field"},
		{"duplicate", `{"hosts":[{"name":"edge","ssh":"a"},{"name":"edge","ssh":"b"}]}`, "twice"},
		{"missing ssh", `{"hosts":[{"name":"edge"}]}`, "ssh"},
		{"bad ssh", `{"hosts":[{"name":"edge","ssh":"ru-vps;rm -rf /"}]}`, "ssh"},
		{"bad name", `{"hosts":[{"name":"Bad Name","ssh":"ru-vps"}]}`, "host"},
		{"bad user", `{"hosts":[{"name":"edge","ssh":"ru-vps","sudo_user":"root;id"}]}`, "sudo_user"},
		{"relative bin", `{"hosts":[{"name":"edge","ssh":"ru-vps","bin":"reflux"}]}`, "bin"},
		{"bad home", `{"hosts":[{"name":"edge","ssh":"ru-vps","home":"/home/x;id"}]}`, "home"},
		{"bad default", `{"default":"nope","hosts":[{"name":"edge","ssh":"ru-vps"}]}`, "default"},
		{"empty hosts", `{"hosts":[]}`, "no hosts"},
		{"trailing data", `{"hosts":[{"name":"edge","ssh":"ru-vps"}]} {}`, "trailing"},
	}
	for _, c := range bad {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("REFLUX_FLEET", writeRawFleet(t, c.body))
			if _, _, err := loadFleet(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("loadFleet = %v, want an error with %q", err, c.want)
			}
		})
	}
}

func TestResolveFleetTarget(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)

	tgt, err := resolveFleetTarget(fleetFlags{})
	if err != nil || tgt.mode != targetHost || tgt.name != "edge" || tgt.host.SSH != "ru-vps" {
		t.Fatalf("default: %+v, %v", tgt, err)
	}
	if tgt, err := resolveFleetTarget(fleetFlags{host: "aeza"}); err != nil || tgt.mode != targetHost || tgt.name != "aeza" {
		t.Errorf("--host aeza: %+v, %v", tgt, err)
	}
	if tgt, err := resolveFleetTarget(fleetFlags{all: true}); err != nil || tgt.mode != targetAll || len(tgt.cfg.Hosts) != 2 {
		t.Errorf("--all: %+v, %v", tgt, err)
	}

	t.Setenv("REFLUX_HOST", "aeza")
	if tgt, err := resolveFleetTarget(fleetFlags{}); err != nil || tgt.name != "aeza" {
		t.Errorf("REFLUX_HOST: %+v, %v", tgt, err)
	}
	if tgt, err := resolveFleetTarget(fleetFlags{host: "edge"}); err != nil || tgt.name != "edge" {
		t.Errorf("--host must win over REFLUX_HOST: %+v, %v", tgt, err)
	}
	if tgt, err := resolveFleetTarget(fleetFlags{local: true}); err != nil || tgt.mode != targetLocal || tgt.name != fleetLocalLabel {
		t.Errorf("--local must ignore REFLUX_HOST: %+v, %v", tgt, err)
	}
	if _, err := resolveFleetTarget(fleetFlags{host: "nope"}); err == nil || !strings.Contains(err.Error(), "not in") {
		t.Errorf("unknown --host: %v", err)
	}
	t.Setenv("REFLUX_HOST", "nope")
	if _, err := resolveFleetTarget(fleetFlags{}); err == nil || !strings.Contains(err.Error(), "not in") {
		t.Errorf("unknown REFLUX_HOST: %v", err)
	}
	t.Setenv("REFLUX_HOST", "")

	// Without a config a plain command stays local; an explicit host fails.
	t.Setenv("REFLUX_FLEET", filepath.Join(t.TempDir(), "missing.json"))
	if tgt, err := resolveFleetTarget(fleetFlags{}); err != nil || tgt.mode != targetLocal {
		t.Errorf("missing config, no flags: %+v, %v; want local", tgt, err)
	}
	if _, err := resolveFleetTarget(fleetFlags{host: "edge"}); err == nil || !strings.Contains(err.Error(), "no fleet config") {
		t.Errorf("missing config with --host: %v", err)
	}
	if _, err := resolveFleetTarget(fleetFlags{all: true}); err == nil {
		t.Error("--all without a fleet config succeeded")
	}
}

func TestClassifyRemoteFailure(t *testing.T) {
	const sudoMsg = "sudo: a password is required"
	cases := []struct {
		name      string
		stderr    string
		err       error
		hadOutput bool
		want      string
	}{
		{"sudo needs a password", sudoMsg + "\n", errors.New("exit status 1"), false, sudoMsg},
		{"no permission on home", "mkdir: cannot create directory '/home/reflux/reflux': Permission denied\n", errors.New("exit status 1"), false, "Permission denied"},
		{"no permission on bin", "/bin/sh: 1: /home/reflux/.local/bin/reflux: Permission denied\n", errors.New("exit status 126"), false, "Permission denied"},
		{"ssh failure", "ssh: connect to host mesh: Connection refused\n", errors.New("exit status 255"), false, "Connection refused"},
		{"old binary prints text", "", nil, true, "update reflux on the host"},
		{"old binary unknown command", "reflux: unknown command \"version\"\n", errors.New("exit status 1"), false, "update reflux on the host"},
		{"old binary unknown flag", "flag provided but not defined: -json\n", errors.New("exit status 2"), false, "update reflux on the host"},
		{"silent exit with no stderr", "", errors.New("exit status 1"), false, "update reflux on the host"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := classifyRemoteFailure([]byte(c.stderr), c.err, c.hadOutput)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("classifyRemoteFailure = %v, want %q", err, c.want)
			}
			if c.want != "update reflux on the host" && strings.Contains(err.Error(), "update reflux") {
				t.Errorf("real cause hidden behind the update advice: %v", err)
			}
		})
	}
}

func TestTakeFleetFlags(t *testing.T) {
	eq := func(a, b []string) bool {
		if len(a) == 0 && len(b) == 0 {
			return true
		}
		return reflect.DeepEqual(a, b)
	}
	cases := []struct {
		args []string
		want fleetFlags
		cmd  string
		rest []string
		err  string
	}{
		{[]string{"--host", "edge", "--json", "list", "--json"}, fleetFlags{host: "edge", json: true}, "list", []string{"--json"}, ""},
		{[]string{"--host=edge", "status"}, fleetFlags{host: "edge"}, "status", nil, ""},
		{[]string{"--all", "doctor"}, fleetFlags{all: true}, "doctor", nil, ""},
		{[]string{"--local", "version"}, fleetFlags{local: true}, "version", nil, ""},
		{[]string{"pause", "--local", "phone"}, fleetFlags{}, "pause", []string{"--local", "phone"}, ""},
		{[]string{"--json"}, fleetFlags{json: true}, "", nil, ""},
		{[]string{"--host", "edge", "--all", "list"}, fleetFlags{}, "", nil, "cannot be used together"},
		{[]string{"--local", "--host", "edge", "list"}, fleetFlags{}, "", nil, "--local"},
		{[]string{"--local", "--all", "list"}, fleetFlags{}, "", nil, "--local"},
		{[]string{"--host"}, fleetFlags{}, "", nil, "--host"},
		{[]string{"--host="}, fleetFlags{}, "", nil, "--host"},
	}
	for _, c := range cases {
		f, cmd, rest, err := takeFleetFlags(c.args)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: err = %v, want %q", c.args, err, c.err)
			}
			continue
		}
		if err != nil || !reflect.DeepEqual(f, c.want) || cmd != c.cmd || !eq(rest, c.rest) {
			t.Errorf("%q: flags=%+v cmd=%q rest=%q err=%v, want flags=%+v cmd=%q rest=%q",
				c.args, f, cmd, rest, err, c.want, c.cmd, c.rest)
		}
	}
}

func TestFleetSSHArgsQuotesArguments(t *testing.T) {
	h := fleetHost{Name: "edge", SSH: "ru-vps", SudoUser: "reflux", Bin: "/home/reflux/.local/bin/reflux", Home: "/home/reflux/reflux"}
	args := fleetSSHArgs(h, "pause", []string{"a&?=#;$( )", "it's", `"q"`})
	dashes := 0
	for _, a := range args {
		if a == "--" {
			dashes++
		}
	}
	if dashes != 1 {
		t.Errorf("%d occurrences of --, want one (before the host): %q", dashes, args)
	}
	wantPrefix := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "-o", "StrictHostKeyChecking=yes",
		"--", "ru-vps", "sudo", "-n", "-u", "reflux", "env", "REFLUX_HOME=/home/reflux/reflux",
		"/home/reflux/.local/bin/reflux", "pause"}
	if !reflect.DeepEqual(args[:len(wantPrefix)], wantPrefix) {
		t.Errorf("ssh prefix = %q, want %q", args[:len(wantPrefix)], wantPrefix)
	}
	wantArgs := []string{"'a&?=#;$( )'", `'it'\''s'`, `'"q"'`}
	if !reflect.DeepEqual(args[len(wantPrefix):], wantArgs) {
		t.Errorf("quoted args = %q, want %q", args[len(wantPrefix):], wantArgs)
	}
	if got := shellQuote("plain"); got != "'plain'" {
		t.Errorf("shellQuote(plain) = %s", got)
	}
	if got := shellQuote("it's"); got != `'it'\''s'` {
		t.Errorf("shellQuote(it's) = %s", got)
	}
}

func TestCmdFleetHostsJSONAndOldBinary(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	fakeFleetSSH(t, func(args []string) (string, string, error) {
		switch sshHost(args) {
		case "ru-vps":
			return `{"version":"v1.2.3","commit":"abc1234","json":1}` + "\n", "", nil
		default:
			return "", "reflux: unknown command \"version\"\n", errors.New("exit status 1")
		}
	})
	var out bytes.Buffer
	err := cmdFleetHosts(true, &out)
	if err == nil {
		t.Error("one failed host did not make hosts fail")
	}
	var got jsonHosts
	if jerr := json.Unmarshal(out.Bytes(), &got); jerr != nil {
		t.Fatalf("%v\n%s", jerr, out.String())
	}
	if len(got.Hosts) != 2 {
		t.Fatalf("hosts = %+v", got.Hosts)
	}
	e := got.Hosts[0]
	if e.Host != "edge" || e.SSH != "ru-vps" || e.Role != "primary" || !e.Default || !e.OK || e.Version != "v1.2.3" || e.Commit != "abc1234" {
		t.Errorf("edge = %+v", e)
	}
	a := got.Hosts[1]
	if a.Host != "aeza" || a.OK || !strings.Contains(a.Error, "update reflux on the host") {
		t.Errorf("aeza = %+v, want ok=false with update message", a)
	}

	// Plain text output names both hosts and the update advice.
	fakeFleetSSH(t, func(args []string) (string, string, error) {
		if sshHost(args) == "ru-vps" {
			return `{"version":"v1.2.3","commit":"abc1234","json":1}` + "\n", "", nil
		}
		return "reflux dev\n", "", nil
	})
	out.Reset()
	_ = cmdFleetHosts(false, &out)
	for _, want := range []string{"HOST", "edge*", "ru-vps", "primary", "v1.2.3 (abc1234)", "aeza", "mesh", "update reflux on the host"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("hosts output lacks %q:\n%s", want, out.String())
		}
	}

	// An ssh-level failure keeps its own message.
	fakeFleetSSH(t, func(args []string) (string, string, error) {
		return "", "ssh: connect to host mesh: Connection timed out\n", errors.New("exit status 255")
	})
	out.Reset()
	_ = cmdFleetHosts(true, &out)
	if !strings.Contains(out.String(), "Connection timed out") || strings.Contains(out.String(), "update reflux") {
		t.Errorf("ssh failure reported as:\n%s", out.String())
	}

	// No config at all.
	t.Setenv("REFLUX_FLEET", filepath.Join(t.TempDir(), "missing.json"))
	if err := cmdFleetHosts(true, io.Discard); err == nil || !strings.Contains(err.Error(), "no fleet config") {
		t.Errorf("missing config: %v", err)
	}
}

// Hosts are polled in parallel: both ssh calls must be in flight at once.
func TestCmdFleetHostsPollsInParallel(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	var mu sync.Mutex
	arrived := 0
	all := make(chan struct{})
	fakeFleetSSH(t, func(args []string) (string, string, error) {
		mu.Lock()
		arrived++
		if arrived == 2 {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(3 * time.Second):
			return "", "", errors.New("ssh calls were not parallel")
		}
		return `{"version":"v1.2.3","commit":"abc1234","json":1}` + "\n", "", nil
	})
	var out bytes.Buffer
	if err := cmdFleetHosts(true, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
}
