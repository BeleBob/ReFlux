package main

import (
	"bytes"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/ipc"
)

// secretClient gives the fake host's client every sensitive field a client
// can carry, so the golden checks below prove none of it reaches JSON.
func secretClient(t *testing.T, s Store) Client {
	t.Helper()
	c, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	c.Note = "owner phone"
	c.Backups = []Doc{
		{Transport: "mailru", URL: "https://secret.invalid/backup-doc"},
		{Transport: cupsType, URL: "https://secret.invalid/cups-rooms"},
	}
	c.Context = "secret-context-value"
	c.Telegram = &TGAccount{ID: 987654321, Username: "secretuser", Name: "Secret Name"}
	c.Boards = []string{"secretboardhash"}
	c.ChannelID = "secretchannelid"
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	return c
}

func withDockerPS(t *testing.T) {
	t.Helper()
	old := runDocker
	runDocker = func(stdout io.Writer, args ...string) error {
		if len(args) > 0 && args[0] == "ps" {
			_, _ = io.WriteString(stdout, "reflux-egress\trunning (healthy)\nreflux-node-phone\trunning\n")
			return nil
		}
		return old(stdout, args...)
	}
	t.Cleanup(func() { runDocker = old })
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestJSONListShapeAndNoSecrets(t *testing.T) {
	s := fakeHost(t, hostState{
		module: true, worldUp: true, nodeStart: "2026-09-29T17:00:05Z", cron: "x", dfUsed: "20",
		nodeStatus: &ipc.StatusPayload{Running: true, Connected: true, UptimeMs: 3600_000, BytesOut: 1234, BytesIn: 567},
	})
	withDockerPS(t)
	c := secretClient(t, s)
	key, err := s.Key("phone")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := cmdListJSON(s, "edge", &out); err != nil {
		t.Fatal(err)
	}
	raw := out.String()
	var top map[string]any
	if err := json.Unmarshal(out.Bytes(), &top); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if got := keysOf(top); strings.Join(got, ",") != "clients,error,host,ok" {
		t.Errorf("list keys = %v", got)
	}
	if top["host"] != "edge" || top["ok"] != true || top["error"] != "" {
		t.Errorf("top = %v", top)
	}
	clients := top["clients"].([]any)
	if len(clients) != 1 {
		t.Fatalf("clients = %v", clients)
	}
	item := clients[0].(map[string]any)
	if got := keysOf(item); strings.Join(got, ",") != "access,client,docs,down_bytes,name,node,note,transport,up_bytes" {
		t.Errorf("client keys = %v", got)
	}
	if item["name"] != "phone" || item["transport"] != "mailru" || item["docs"] != float64(3) ||
		item["access"] != "active" || item["node"] != "running" || item["client"] != "online" ||
		item["down_bytes"] != float64(1234) || item["up_bytes"] != float64(567) || item["note"] != "owner phone" {
		t.Errorf("client = %v", item)
	}
	for _, secret := range []string{
		testURL, key, c.Context, c.ChannelID, "secret.invalid", "secretuser", "Secret Name",
		"secretboardhash", "secretchannelid", "secret-context-value",
		`"url"`, `"key"`, `"context"`, `"backups"`, `"telegram"`, `"boards"`, `"channel_id"`,
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("list JSON leaks %q:\n%s", secret, raw)
		}
	}
}

func TestJSONStatusHasHostMetricsAndEgress(t *testing.T) {
	s := fakeHost(t, hostState{
		module: true, worldUp: true, nodeStart: "2026-09-29T17:00:05Z", cron: "x", dfUsed: "20",
		nodeStatus: &ipc.StatusPayload{Running: true, Connected: true, UptimeMs: 3600_000, BytesOut: 10, BytesIn: 20},
	})
	withDockerPS(t)
	c := secretClient(t, s)
	key, _ := s.Key("phone")
	oldWindow := measureWindow
	measureWindow = 10 * time.Millisecond
	t.Cleanup(func() { measureWindow = oldWindow })

	var out bytes.Buffer
	if err := cmdStatusJSON(s, "edge", &out); err != nil {
		t.Fatal(err)
	}
	raw := out.String()
	var got jsonStatus
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatalf("%v\n%s", err, raw)
	}
	if got.Host != "edge" || !got.OK || got.Error != "" {
		t.Errorf("status = %+v", got)
	}
	if got.HostMetrics == nil {
		t.Fatal("no host_metrics")
	}
	if got.HostMetrics.CPUs < 1 || len(got.HostMetrics.Disks) == 0 {
		t.Errorf("host_metrics = %+v", got.HostMetrics)
	}
	if got.Egress == nil || got.Egress.Container != "running (healthy)" {
		t.Fatalf("egress = %+v", got.Egress)
	}
	if got.Egress.Status == nil || got.Egress.Status.World != "world-1.conf" || !got.Egress.Status.WorldOK {
		t.Errorf("egress status = %+v", got.Egress.Status)
	}
	if len(got.Clients) != 1 || got.Clients[0].Name != "phone" {
		t.Errorf("clients = %+v", got.Clients)
	}
	for _, secret := range []string{
		testURL, key, c.Context, c.ChannelID, "secret.invalid", "secretuser", "Secret Name",
		"secretboardhash", "secretchannelid", `"url"`, `"key"`, `"context"`, `"backups"`, `"telegram"`, `"boards"`, `"channel_id"`,
	} {
		if strings.Contains(raw, secret) {
			t.Errorf("status JSON leaks %q:\n%s", secret, raw)
		}
	}
}

func TestJSONDoctorShapeAndExitCode(t *testing.T) {
	t.Run("healthy", func(t *testing.T) {
		s := fakeHost(t, hostState{
			module: true, worldUp: true, nodeStart: "2026-09-29T17:00:05Z",
			cron: "* * * * * $HOME/.local/bin/reflux heal >> $HOME/reflux/heal.log 2>&1\n", dfUsed: "20",
			nodeStatus: &ipc.StatusPayload{Running: true, Connected: true, UptimeMs: 16 * 3600 * 1000},
			backupAge:  3 * time.Hour,
		})
		c := secretClient(t, s)
		key, _ := s.Key("phone")
		var out bytes.Buffer
		if err := cmdDoctorJSON(s, "edge", &out); err != nil {
			t.Fatalf("%v\n%s", err, out.String())
		}
		raw := out.String()
		var got jsonDoctor
		if err := json.Unmarshal(out.Bytes(), &got); err != nil {
			t.Fatalf("%v\n%s", err, raw)
		}
		if got.Host != "edge" || !got.OK || got.Problems != 0 || got.Warnings != 0 || len(got.Findings) == 0 {
			t.Errorf("doctor = %+v", got)
		}
		for i, f := range got.Findings {
			if f.Key == "" || f.Level == "" || f.Text == "" || f.Sig == "" {
				t.Errorf("finding %d = %+v, want key, level, text and sig", i, f)
			}
		}
		var rawTop map[string]any
		if err := json.Unmarshal(out.Bytes(), &rawTop); err != nil {
			t.Fatal(err)
		}
		if got := keysOf(rawTop); strings.Join(got, ",") != "findings,host,ok,problems,warnings" {
			t.Errorf("doctor keys = %v", got)
		}
		first := rawTop["findings"].([]any)[0].(map[string]any)
		if got := keysOf(first); strings.Join(got, ",") != "key,level,sig,text" {
			t.Errorf("finding keys = %v", got)
		}
		for _, secret := range []string{
			testURL, key, c.Context, c.ChannelID, "secret.invalid", "secretuser", "Secret Name",
			"secretboardhash", "secretchannelid", `"url"`, `"context"`, `"backups"`, `"telegram"`, `"boards"`, `"channel_id"`,
		} {
			if strings.Contains(raw, secret) {
				t.Errorf("doctor JSON leaks %q:\n%s", secret, raw)
			}
		}
		if strings.Contains(raw, key) {
			t.Errorf("doctor JSON leaks the channel key:\n%s", raw)
		}
	})
	t.Run("failing", func(t *testing.T) {
		s := fakeHost(t, hostState{module: false, worldUp: false, nodeStart: "2026-09-29T16:59:00Z", cron: "", dfUsed: "98"})
		var out bytes.Buffer
		err := cmdDoctorJSON(s, "edge", &out)
		if err == nil {
			t.Fatal("doctor JSON with FAIL returned nil error")
		}
		var got jsonDoctor
		if jerr := json.Unmarshal(out.Bytes(), &got); jerr != nil {
			t.Fatalf("%v\n%s", jerr, out.String())
		}
		if got.OK || got.Problems == 0 {
			t.Errorf("doctor = %+v, want ok=false and problems > 0", got)
		}
		seenFail := false
		for _, f := range got.Findings {
			if f.Level == "FAIL" {
				seenFail = true
			}
		}
		if !seenFail {
			t.Errorf("no FAIL finding in %+v", got.Findings)
		}
	})
}

func TestJSONVersionShape(t *testing.T) {
	old := releaseVersion
	releaseVersion = "1.2.3"
	t.Cleanup(func() { releaseVersion = old })
	var out bytes.Buffer
	if err := cmdVersionJSON(&out); err != nil {
		t.Fatal(err)
	}
	var top map[string]any
	if err := json.Unmarshal(out.Bytes(), &top); err != nil {
		t.Fatal(err)
	}
	if got := keysOf(top); strings.Join(got, ",") != "commit,json,version" {
		t.Errorf("version keys = %v", got)
	}
	if top["version"] != "v1.2.3" || top["json"] != float64(1) || top["commit"] == "" {
		t.Errorf("version = %v", top)
	}
}
