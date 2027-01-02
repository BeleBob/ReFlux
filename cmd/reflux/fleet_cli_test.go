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

	"github.com/p1neappleXpress/OpenFlux/transport/ipc"
)

func sshRemoteCommand(args []string) (string, []string) {
	remote := sshRemote(args)
	for i, a := range remote {
		if strings.HasPrefix(a, "/") && strings.HasSuffix(a, "/reflux") && i+1 < len(remote) {
			return remote[i+1], remote[i+2:]
		}
	}
	return "", nil
}

func TestFleetDelegationValidationAndWhitelist(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	t.Setenv("REFLUX_HOST", "")
	rec := fakeFleetSSH(t, func([]string) (string, string, error) { return "", "", nil })

	valid := [][]string{
		{"pause", "phone"}, {"resume", "phone"}, {"expire", "phone", "30d"}, {"rename", "a", "b"},
		{"restart"}, {"restart", "phone"}, {"heal"}, {"apply"}, {"apply", "--dry-run"}, {"update"},
		{"gateway"}, {"gateway", "auto"}, {"gateway", "world-2.conf"},
		{"gateway", "russia", "fallback"}, {"gateway", "russia", "tunnel"}, {"gateway", "russia", "direct"},
		{"gateway", "carrier", "direct"}, {"gateway", "carrier", "tunnel"},
		{"debug"}, {"debug", "phone"}, {"debug", "phone", "2"},
		{"cups", "on"}, {"cups", "off"}, {"cups", "add", "phone"}, {"cups", "remove", "phone"},
		{"telemost", "vp8", "phone", "kf"}, {"telemost", "vp8", "phone", "frame"}, {"telemost", "vp8", "phone", "auto"},
		{"docs", "phone", "remove", "2"}, {"docs", "remove", "phone", "2"},
	}
	for _, args := range valid {
		before := rec.count()
		var out bytes.Buffer
		call := append([]string{"--host", "edge"}, args...)
		if err := run(call, nil, &out); err != nil {
			t.Errorf("%q: %v", args, err)
			continue
		}
		if rec.count() != before+1 {
			t.Errorf("%q: ssh calls %d, want %d", args, rec.count(), before+1)
			continue
		}
		last := rec.snapshot()[rec.count()-1]
		if sshHost(last) != "ru-vps" {
			t.Errorf("%q: ssh host %q", args, sshHost(last))
		}
		remote := sshRemote(last)
		if len(remote) == 0 || remote[len(remote)-1] == "" {
			t.Errorf("%q: remote args %q", args, remote)
		}
	}
	// docs remove <name> <n> goes over the wire in the remote CLI's order.
	calls := rec.snapshot()
	last := calls[len(calls)-1]
	if got := sshRemote(last); !reflect.DeepEqual(got[len(got)-3:], []string{"'phone'", "'remove'", "'2'"}) {
		t.Errorf("docs remove args = %q, want 'phone' 'remove' '2'", got)
	}

	// Bad arguments never reach ssh.
	bad := [][]string{
		{"pause"}, {"pause", "Phone"}, {"pause", "a;b"}, {"pause", "$(id)"}, {"pause", "a&?=#;$( )"},
		{"expire", "phone", "tomorrow"}, {"expire", "phone", "0d"}, {"rename", "a", "bad name"},
		{"restart", "a", "b"}, {"apply", "--force"}, {"gateway", "world-x.conf"}, {"gateway", "russia", "sideways"},
		{"gateway", "carrier", "sideways"}, {"debug", "phone", "9"}, {"debug", "phone", "$(id)"},
		{"cups", "add", "Bad"}, {"cups", "bogus"}, {"telemost", "vp8", "phone", "raw"}, {"telemost", "vp8", "Bad", "kf"},
		{"docs", "phone", "remove", "0"}, {"docs", "phone", "remove", "x"}, {"docs", "remove", "a;b", "2"},
		{"list", "extra"}, {"version", "extra"},
	}
	for _, args := range bad {
		before := rec.count()
		call := append([]string{"--host", "edge"}, args...)
		if err := run(call, nil, io.Discard); err == nil {
			t.Errorf("%q: accepted, want an argument error", args)
		}
		if rec.count() != before {
			t.Errorf("%q: reached ssh", args)
		}
	}

	// Commands that only exist locally are refused with an ssh hint, never
	// launched, and their URLs/secrets are not echoed in the error.
	secrets := []string{"https://secret.invalid/doc", "topsecret", "Mpop=secret"}
	localOnly := [][]string{
		{"setup"}, {"restore", "backup.tar.gz"}, {"revoke", "phone"}, {"bot", "run"}, {"web", "run"},
		{"add", "phone", "--url", secrets[0], "--transport", "mailru"},
		{"docs", "add", "phone", secrets[0]}, {"docs", "phone", "add", secrets[0]}, {"docs", "phone"}, {"docs"},
		{"pool", "add", secrets[0]}, {"mailru", "login", secrets[0]}, {"telemost", "login"},
		{"telemost", "create", "phone"}, {"invite"}, {"requests"}, {"board", "show", "phone"},
		{"client-logs"}, {"logs", "phone"}, {"speedtest"}, {"vkteams", "status"}, {"backup"},
		{"show", "phone"}, {"cups"},
	}
	for _, args := range localOnly {
		before := rec.count()
		err := run(append([]string{"--host", "edge"}, args...), nil, io.Discard)
		if err == nil {
			t.Errorf("%q: accepted remotely", args)
			continue
		}
		if !strings.Contains(err.Error(), "ssh ") || !strings.Contains(err.Error(), "ru-vps") {
			t.Errorf("%q: refusal lacks the ssh hint: %v", args, err)
		}
		for _, s := range secrets {
			if strings.Contains(err.Error(), s) {
				t.Errorf("%q: refusal leaks %q: %v", args, s, err)
			}
		}
		if rec.count() != before {
			t.Errorf("%q: reached ssh", args)
		}
	}
	if len(rec.snapshot()) == 0 {
		t.Error("the fake runner never saw a call")
	}
}

func TestFleetCLISelectionAndConflicts(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	t.Setenv("REFLUX_HOST", "")
	rec := fakeFleetSSH(t, func([]string) (string, string, error) { return "", "", nil })

	// --host and --all conflict; --local conflicts with both.
	for _, args := range [][]string{
		{"--host", "edge", "--all", "list"},
		{"--local", "--host", "edge", "list"},
		{"--local", "--all", "list"},
	} {
		before := rec.count()
		if err := run(args, nil, io.Discard); err == nil {
			t.Errorf("%q: accepted conflicting flags", args)
		}
		if rec.count() != before {
			t.Errorf("%q: reached ssh", args)
		}
	}

	// Default host, REFLUX_HOST, --host and --local precedence.
	var out bytes.Buffer
	if err := run([]string{"list"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if got := rec.snapshot()[rec.count()-1]; sshHost(got) != "ru-vps" {
		t.Errorf("default host routed to %q", sshHost(got))
	}
	t.Setenv("REFLUX_HOST", "aeza")
	if err := run([]string{"list"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := rec.snapshot()[rec.count()-1]; sshHost(got) != "mesh" {
		t.Errorf("REFLUX_HOST routed to %q", sshHost(got))
	}
	if err := run([]string{"--host", "edge", "list"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := rec.snapshot()[rec.count()-1]; sshHost(got) != "ru-vps" {
		t.Errorf("--host did not override REFLUX_HOST: %q", sshHost(got))
	}
	callsBefore := rec.count()
	out.Reset()
	if err := run([]string{"--local", "version"}, nil, &out); err != nil {
		t.Fatalf("--local version: %v", err)
	}
	if rec.count() != callsBefore {
		t.Error("--local reached ssh")
	}
	if !strings.Contains(out.String(), "node image") {
		t.Errorf("--local version printed %q", out.String())
	}

	// Global flags after the command are not global.
	callsBefore = rec.count()
	err := run([]string{"list", "--local"}, nil, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "global flags go before the command") {
		t.Errorf("list --local: err = %v, want the global-flags hint", err)
	}
	if rec.count() != callsBefore {
		t.Error("list --local reached ssh")
	}

	// hosts does not take a host selection.
	for _, args := range [][]string{{"--host", "edge", "hosts"}, {"--all", "hosts"}} {
		if err := run(args, nil, io.Discard); err == nil {
			t.Errorf("%q: accepted", args)
		}
	}
}

func TestFleetJSONFlagsLocal(t *testing.T) {
	// Local store; no fleet config so plain commands stay local.
	t.Setenv("REFLUX_FLEET", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("REFLUX_HOST", "")
	s := fakeHost(t, hostState{
		module: true, worldUp: true, nodeStart: "2026-09-29T17:00:05Z",
		cron: "* * * * * $HOME/.local/bin/reflux heal >> $HOME/reflux/heal.log 2>&1\n", dfUsed: "20",
		nodeStatus: &ipc.StatusPayload{Running: true, Connected: true, UptimeMs: 16 * 3600 * 1000},
		backupAge:  3 * time.Hour,
	})
	_ = s
	secretClient(t, s)
	oldWindow := measureWindow
	measureWindow = 10 * time.Millisecond
	t.Cleanup(func() { measureWindow = oldWindow })

	for _, cmd := range []string{"list", "status", "doctor", "version"} {
		var tail bytes.Buffer
		if err := run([]string{cmd, "--json"}, nil, &tail); err != nil {
			t.Errorf("%s --json: %v", cmd, err)
			continue
		}
		if !json.Valid(tail.Bytes()) {
			t.Errorf("%s --json is not JSON:\n%s", cmd, tail.String())
		}
		var lead bytes.Buffer
		if err := run([]string{"--json", cmd}, nil, &lead); err != nil {
			t.Errorf("--json %s: %v", cmd, err)
			continue
		}
		if !json.Valid(lead.Bytes()) {
			t.Errorf("--json %s is not JSON:\n%s", cmd, lead.String())
		}
	}
	// --json is not for other commands.
	if err := run([]string{"--json", "pause", "phone"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "--json") {
		t.Errorf("--json pause: %v", err)
	}
	// Both positions at once are fine too.
	var both bytes.Buffer
	if err := run([]string{"--json", "list", "--json"}, nil, &both); err != nil || !json.Valid(both.Bytes()) {
		t.Errorf("--json list --json: %v\n%s", err, both.String())
	}
	// Extra arguments are refused for JSON commands.
	if err := run([]string{"list", "extra", "--json"}, nil, io.Discard); err == nil {
		t.Error("list extra --json accepted")
	}
}

func TestFleetSingleHostJSON(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	t.Setenv("REFLUX_HOST", "")

	listJSON := `{"host":"local","ok":true,"error":"","clients":[{"name":"phone","transport":"mailru","docs":1,"access":"active","node":"running","client":"online","down_bytes":1,"up_bytes":2,"note":""}]}`
	statusJSON := `{"host":"local","ok":true,"error":"","host_metrics":{"cpus":2},"egress":{"container":"running"},"clients":[]}`
	doctorJSON := `{"host":"local","ok":false,"warnings":0,"problems":1,"findings":[{"key":"disk:/","level":"FAIL","text":"disk full","sig":"FAIL"}]}`
	versionJSON := `{"version":"v1.2.3","commit":"abc1234","json":1}`

	fakeFleetSSH(t, func(args []string) (string, string, error) {
		cmd, rest := sshRemoteCommand(args)
		isJSON := len(rest) > 0 && rest[len(rest)-1] == "'--json'"
		if isJSON {
			switch cmd {
			case "list":
				return listJSON, "", nil
			case "status":
				return statusJSON, "", nil
			case "doctor":
				return doctorJSON, "", errors.New("exit status 1")
			case "version":
				return versionJSON, "", nil
			}
		}
		switch cmd {
		case "list":
			return "NAME TRANSPORT ACCESS NODE CLIENT DOWN UP NOTE\n", "", nil
		case "version":
			return "", "reflux: unknown command \"version\"\n", errors.New("exit status 1")
		}
		return "", "ssh: connect to host ru-vps: Connection refused\n", errors.New("exit status 255")
	})

	// Local JSON becomes the fleet host's answer.
	var out bytes.Buffer
	if err := run([]string{"--host", "edge", "--json", "list"}, nil, &out); err != nil {
		t.Fatalf("list: %v\n%s", err, out.String())
	}
	var list jsonList
	if err := json.Unmarshal(out.Bytes(), &list); err != nil {
		t.Fatal(err)
	}
	if list.Host != "edge" || !list.OK || len(list.Clients) != 1 || list.Clients[0].Name != "phone" {
		t.Errorf("list = %+v", list)
	}
	// Trailing --json is accepted for the JSON commands on a fleet host too.
	out.Reset()
	if err := run([]string{"--host", "edge", "list", "--json"}, nil, &out); err != nil {
		t.Fatalf("list --json: %v", err)
	}
	var tailList jsonList
	if err := json.Unmarshal(out.Bytes(), &tailList); err != nil || tailList.Host != "edge" || len(tailList.Clients) != 1 {
		t.Errorf("trailing json list = %+v, %v", tailList, err)
	}

	out.Reset()
	if err := run([]string{"--host", "edge", "--json", "status"}, nil, &out); err != nil {
		t.Fatalf("status: %v", err)
	}
	var st jsonStatus
	if err := json.Unmarshal(out.Bytes(), &st); err != nil || st.Host != "edge" || st.HostMetrics == nil || st.Egress == nil {
		t.Errorf("status = %+v, %v\n%s", st, err, out.String())
	}

	out.Reset()
	err := run([]string{"--host", "edge", "--json", "doctor"}, nil, &out)
	if err == nil {
		t.Error("doctor with a FAIL on the host returned nil error")
	}
	var doc jsonDoctor
	if jerr := json.Unmarshal(out.Bytes(), &doc); jerr != nil || doc.Host != "edge" || doc.Problems != 1 || len(doc.Findings) != 1 {
		t.Errorf("doctor = %+v, %v\n%s", doc, jerr, out.String())
	}

	out.Reset()
	if err := run([]string{"--host", "edge", "--json", "version"}, nil, &out); err != nil {
		t.Fatalf("version: %v", err)
	}
	var ver map[string]any
	if err := json.Unmarshal(out.Bytes(), &ver); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(ver); strings.Join(got, ",") != "commit,json,version" {
		t.Errorf("version keys = %v", got)
	}
	if ver["version"] != "v1.2.3" || ver["commit"] != "abc1234" || ver["json"] != float64(1) {
		t.Errorf("version = %v", ver)
	}

	// An old binary prints text where JSON was asked, or rejects version --json.
	fakeFleetSSH(t, func(args []string) (string, string, error) {
		cmd, _ := sshRemoteCommand(args)
		if cmd == "version" {
			return "", "reflux: unknown command \"version\"\n", errors.New("exit status 1")
		}
		return "NAME TRANSPORT ACCESS NODE CLIENT DOWN UP NOTE\n", "", nil
	})
	out.Reset()
	err = run([]string{"--host", "edge", "--json", "list"}, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "update reflux on the host") {
		t.Errorf("old binary list: err = %v", err)
	}
	var hostErr jsonHostError
	if jerr := json.Unmarshal(out.Bytes(), &hostErr); jerr != nil || hostErr.Host != "edge" || hostErr.OK || !strings.Contains(hostErr.Error, "update reflux on the host") {
		t.Errorf("old binary list JSON = %+v, %v\n%s", hostErr, jerr, out.String())
	}
	out.Reset()
	err = run([]string{"--host", "edge", "--json", "version"}, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "update reflux on the host") {
		t.Errorf("old binary version: err = %v", err)
	}

	// An ssh failure keeps its own message and does not pretend to be an old binary.
	fakeFleetSSH(t, func([]string) (string, string, error) {
		return "", "ssh: connect to host ru-vps: Connection refused\n", errors.New("exit status 255")
	})
	out.Reset()
	err = run([]string{"--host", "edge", "--json", "status"}, nil, &out)
	if err == nil || !strings.Contains(err.Error(), "Connection refused") {
		t.Errorf("unreachable host: err = %v", err)
	}
	var unreachable jsonHostError
	if jerr := json.Unmarshal(out.Bytes(), &unreachable); jerr != nil || unreachable.OK || !strings.Contains(unreachable.Error, "Connection refused") {
		t.Errorf("unreachable JSON = %+v, %v", unreachable, jerr)
	}

	// A command that failed on the host for a real reason keeps that reason:
	// sudo without NOPASSWD or missing permissions must not read as an old
	// binary asking for an update.
	for _, remoteErr := range []string{
		"sudo: a password is required",
		"mkdir: cannot create directory '/home/reflux/reflux': Permission denied",
		"/bin/sh: 1: /home/reflux/.local/bin/reflux: Permission denied",
	} {
		fakeFleetSSH(t, func([]string) (string, string, error) {
			return "", remoteErr + "\n", errors.New("exit status 1")
		})
		out.Reset()
		err = run([]string{"--host", "edge", "--json", "list"}, nil, &out)
		if err == nil || !strings.Contains(err.Error(), "host edge: "+remoteErr) {
			t.Errorf("%q: err = %v, want host edge: %s", remoteErr, err, remoteErr)
		}
		if err != nil && strings.Contains(err.Error(), "update reflux") {
			t.Errorf("%q: real cause hidden: %v", remoteErr, err)
		}
		var reported jsonHostError
		if jerr := json.Unmarshal(out.Bytes(), &reported); jerr != nil || reported.OK || reported.Error != remoteErr {
			t.Errorf("%q: JSON = %+v, %v\n%s", remoteErr, reported, jerr, out.String())
		}
	}
}

func TestLocalNoArgsCommandsRejectTrailingFlags(t *testing.T) {
	// No fleet config and no REFLUX_HOST: a trailing flag must still be
	// refused instead of being ignored and running the command locally.
	t.Setenv("REFLUX_FLEET", filepath.Join(t.TempDir(), "missing.json"))
	t.Setenv("REFLUX_HOST", "")
	rec := fakeFleetSSH(t, func([]string) (string, string, error) { return "", "", nil })
	cases := [][]string{
		{"list", "--host", "aeza"},
		{"status", "--host", "aeza"},
		{"doctor", "--host", "edge"},
		{"heal", "--local"},
		{"heal", "--host", "edge"},
		{"version", "--host", "edge"},
		{"list", "--json", "--local"},
		{"status", "--json", "--all"},
	}
	for _, args := range cases {
		var out bytes.Buffer
		err := run(args, nil, &out)
		if err == nil {
			t.Errorf("%q: accepted, trailing flag ignored", args)
			continue
		}
		if !strings.Contains(err.Error(), "global flags go before the command") {
			t.Errorf("%q: error lacks the hint: %v", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("%q: wrote output before failing: %q", args, out.String())
		}
	}
	if rec.count() != 0 {
		t.Errorf("trailing flags reached ssh: %d call(s)", rec.count())
	}
}

func TestFleetAllJSONAndText(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	t.Setenv("REFLUX_HOST", "")

	listJSON := `{"host":"local","ok":true,"error":"","clients":[{"name":"phone","transport":"mailru","docs":1,"access":"active","node":"running","client":"online","down_bytes":1,"up_bytes":2,"note":""}]}`
	statusJSON := `{"host":"local","ok":true,"error":"","host_metrics":{"cpus":2},"egress":{"container":"running"},"clients":[]}`
	doctorJSON := `{"host":"local","ok":false,"warnings":0,"problems":1,"findings":[{"key":"disk:/","level":"FAIL","text":"disk full","sig":"FAIL"}]}`
	versionJSON := `{"version":"v1.2.3","commit":"abc1234","json":1}`

	fakeFleetSSH(t, func(args []string) (string, string, error) {
		host := sshHost(args)
		cmd, rest := sshRemoteCommand(args)
		isJSON := len(rest) > 0 && rest[len(rest)-1] == "'--json'"
		if host != "ru-vps" {
			if isJSON && cmd == "version" {
				return "", "reflux: unknown command \"version\"\n", errors.New("exit status 1")
			}
			if isJSON {
				return "", "ssh: connect to host mesh: Connection refused\n", errors.New("exit status 255")
			}
			return "", "ssh: connect to host mesh: Connection refused\n", errors.New("exit status 255")
		}
		if isJSON {
			switch cmd {
			case "list":
				return listJSON, "", nil
			case "status":
				return statusJSON, "", nil
			case "doctor":
				return doctorJSON, "", errors.New("exit status 1")
			case "version":
				return versionJSON, "", nil
			}
		}
		return "out-" + cmd + "\n", "", nil
	})

	var out bytes.Buffer
	if err := run([]string{"--all", "--json", "list"}, nil, &out); err == nil {
		t.Error("--all list with a failed host returned nil error")
	}
	var all struct {
		Hosts []map[string]any `json:"hosts"`
	}
	if err := json.Unmarshal(out.Bytes(), &all); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if len(all.Hosts) != 2 {
		t.Fatalf("hosts = %v", all.Hosts)
	}
	if all.Hosts[0]["host"] != "edge" || all.Hosts[0]["ok"] != true {
		t.Errorf("edge list = %v", all.Hosts[0])
	}
	if got := all.Hosts[1]; all.Hosts[1]["host"] != "aeza" || got["ok"] != false || !strings.Contains(got["error"].(string), "Connection refused") {
		t.Errorf("aeza failure = %v", all.Hosts[1])
	}
	if got := keysOf(all.Hosts[1]); strings.Join(got, ",") != "error,host,ok" {
		t.Errorf("error host keys = %v", got)
	}

	// The trailing --json form works with --all too.
	out.Reset()
	if err := run([]string{"--all", "status", "--json"}, nil, &out); err == nil {
		t.Error("--all status with a failed host returned nil error")
	}
	all.Hosts = nil
	if err := json.Unmarshal(out.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Hosts) != 2 || all.Hosts[0]["host"] != "edge" || all.Hosts[0]["ok"] != true || all.Hosts[1]["ok"] != false {
		t.Errorf("status hosts = %v", all.Hosts)
	}

	out.Reset()
	if err := run([]string{"--all", "--json", "doctor"}, nil, &out); err == nil {
		t.Error("--all doctor with a FAIL returned nil error")
	}
	all.Hosts = nil
	if err := json.Unmarshal(out.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Hosts) != 2 || all.Hosts[0]["host"] != "edge" || all.Hosts[0]["ok"] != false || all.Hosts[0]["problems"] != float64(1) {
		t.Errorf("doctor hosts = %v", all.Hosts)
	}
	if _, ok := all.Hosts[0]["findings"]; !ok {
		t.Errorf("doctor host lacks findings: %v", all.Hosts[0])
	}
	if all.Hosts[1]["ok"] != false || !strings.Contains(all.Hosts[1]["error"].(string), "Connection refused") {
		t.Errorf("doctor failure host = %v", all.Hosts[1])
	}

	out.Reset()
	if err := run([]string{"--all", "--json", "version"}, nil, &out); err == nil {
		t.Error("--all version with an old binary returned nil error")
	}
	all.Hosts = nil
	if err := json.Unmarshal(out.Bytes(), &all); err != nil {
		t.Fatal(err)
	}
	if len(all.Hosts) != 2 || all.Hosts[0]["host"] != "edge" || all.Hosts[0]["ok"] != true ||
		all.Hosts[0]["version"] != "v1.2.3" || all.Hosts[0]["commit"] != "abc1234" {
		t.Errorf("version hosts = %v", all.Hosts)
	}
	if all.Hosts[1]["ok"] != false || !strings.Contains(all.Hosts[1]["error"].(string), "update reflux on the host") {
		t.Errorf("version old host = %v", all.Hosts[1])
	}

	// Text --all groups output per host and reports the failure.
	out.Reset()
	err := run([]string{"--all", "list"}, nil, &out)
	if err == nil {
		t.Error("--all text list with a failed host returned nil error")
	}
	for _, want := range []string{"== edge ==", "out-list", "== aeza ==", "Connection refused"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("--all text lacks %q:\n%s", want, out.String())
		}
	}
}

func TestFleetAllPollsInParallel(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	t.Setenv("REFLUX_HOST", "")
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
			return "", "ssh: not parallel\n", errors.New("not parallel")
		}
		return `{"host":"local","ok":true,"error":"","clients":[]}`, "", nil
	})
	var out bytes.Buffer
	if err := run([]string{"--all", "--json", "list"}, nil, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	var allWrap jsonAll
	if err := json.Unmarshal(out.Bytes(), &allWrap); err != nil || len(allWrap.Hosts) != 2 {
		t.Errorf("all = %+v, %v\n%s", allWrap, err, out.String())
	}
}

func TestFleetHostsCommand(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o600)
	t.Setenv("REFLUX_FLEET", path)
	t.Setenv("REFLUX_HOST", "")
	fakeFleetSSH(t, func(args []string) (string, string, error) {
		cmd, rest := sshRemoteCommand(args)
		if cmd != "version" || len(rest) != 1 || rest[0] != "'--json'" {
			return "", "", errors.New("unexpected remote command")
		}
		if sshHost(args) == "ru-vps" {
			return `{"version":"v1.2.3","commit":"abc1234","json":1}` + "\n", "", nil
		}
		return "", "reflux: unknown command \"version\"\n", errors.New("exit status 1")
	})
	var tail bytes.Buffer
	if err := run([]string{"hosts", "--json"}, nil, &tail); err == nil {
		t.Error("hosts --json with an old host returned nil error")
	}
	var got jsonHosts
	if err := json.Unmarshal(tail.Bytes(), &got); err != nil {
		t.Fatalf("%v\n%s", err, tail.String())
	}
	if len(got.Hosts) != 2 || got.Hosts[0].Host != "edge" || !got.Hosts[0].OK ||
		!strings.Contains(got.Hosts[1].Error, "update reflux on the host") {
		t.Errorf("hosts = %+v", got.Hosts)
	}
	var lead bytes.Buffer
	if err := run([]string{"--json", "hosts"}, nil, &lead); err == nil {
		t.Error("--json hosts with an old host returned nil error")
	}
	if !json.Valid(lead.Bytes()) {
		t.Errorf("--json hosts printed non-JSON:\n%s", lead.String())
	}
	var text bytes.Buffer
	if err := run([]string{"--local", "hosts"}, nil, &text); err == nil {
		t.Error("hosts text with an old host returned nil error")
	}
	for _, want := range []string{"edge*", "v1.2.3 (abc1234)", "update reflux on the host"} {
		if !strings.Contains(text.String(), want) {
			t.Errorf("hosts text lacks %q:\n%s", want, text.String())
		}
	}
	if err := run([]string{"hosts", "extra"}, nil, io.Discard); err == nil {
		t.Error("hosts extra accepted")
	}

	// A real remote failure (sudo without NOPASSWD) is shown, not hidden
	// behind the update advice.
	fakeFleetSSH(t, func(args []string) (string, string, error) {
		if sshHost(args) == "ru-vps" {
			return `{"version":"v1.2.3","commit":"abc1234","json":1}` + "\n", "", nil
		}
		return "", "sudo: a password is required\n", errors.New("exit status 1")
	})
	text.Reset()
	if err := run([]string{"hosts", "--json"}, nil, &text); err == nil {
		t.Error("hosts with a sudo failure returned nil error")
	}
	var failed jsonHosts
	if err := json.Unmarshal(text.Bytes(), &failed); err != nil {
		t.Fatalf("%v\n%s", err, text.String())
	}
	if len(failed.Hosts) != 2 || failed.Hosts[1].OK || failed.Hosts[1].Error != "sudo: a password is required" {
		t.Errorf("sudo failure host = %+v", failed.Hosts)
	}
	if strings.Contains(failed.Hosts[1].Error, "update reflux") {
		t.Errorf("sudo failure hidden behind update advice: %+v", failed.Hosts[1])
	}
}

// The live ssh check runs only when asked for: CI has neither the ssh
// aliases nor the hosts of the fleet. Set REFLUX_LIVE_FLEET=1 and have a
// fleet.json (or REFLUX_FLEET pointing at one) to probe the real hosts.
func TestLiveFleetHosts(t *testing.T) {
	if os.Getenv("REFLUX_LIVE_FLEET") != "1" {
		t.Skip("live ssh check: set REFLUX_LIVE_FLEET=1 with a real fleet.json")
	}
	var out bytes.Buffer
	err := run([]string{"hosts", "--json"}, nil, &out)
	if !json.Valid(out.Bytes()) {
		t.Fatalf("hosts --json is not JSON: %v\n%s", err, out.String())
	}
	if err != nil {
		t.Logf("hosts: %v\n%s", err, out.String())
	}
}

func TestFleetConfigErrorsCLI(t *testing.T) {
	path := writeFleetFile(t, testFleetConfig(), 0o644)
	t.Setenv("REFLUX_FLEET", path)
	t.Setenv("REFLUX_HOST", "")
	rec := fakeFleetSSH(t, func([]string) (string, string, error) { return "", "", nil })
	if err := run([]string{"--host", "edge", "version"}, nil, io.Discard); err == nil || !strings.Contains(err.Error(), "0600") {
		t.Errorf("0644 fleet config: %v", err)
	}
	if rec.count() != 0 {
		t.Error("loose config still reached ssh")
	}
	var out bytes.Buffer
	if err := run([]string{"--local", "version"}, nil, &out); err != nil || !strings.Contains(out.String(), "node image") {
		t.Errorf("--local must ignore the bad fleet config: %v\n%s", err, out.String())
	}

	bad := filepath.Join(t.TempDir(), "fleet.json")
	if err := os.WriteFile(bad, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REFLUX_FLEET", bad)
	if err := run([]string{"list"}, nil, io.Discard); err == nil {
		t.Error("malformed fleet config was ignored by a plain command")
	}
}
