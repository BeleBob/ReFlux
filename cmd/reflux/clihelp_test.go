package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// `reflux update --help` used to pull images and recreate containers: help
// must print usage and never run the command. The same holds for every
// command, whatever arguments precede -h/--help.
func TestHelpNeverRunsTheCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	t.Setenv("REFLUX_FLEET", filepath.Join(t.TempDir(), "missing.json"))
	calls := fakeDocker(t, "")

	var out strings.Builder
	if err := run([]string{"update", "--help"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("update --help: %v", err)
	}
	if len(*calls) != 0 {
		t.Errorf("update --help ran docker: %q", *calls)
	}
	if !strings.Contains(out.String(), "usage: reflux update") {
		t.Errorf("update --help output = %q, want the update usage", out.String())
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("update --help touched REFLUX_HOME: %v (%v)", entries, err)
	}

	// A short -h works the same way.
	out.Reset()
	if err := run([]string{"update", "-h"}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("update -h: %v", err)
	}
	if len(*calls) != 0 || !strings.Contains(out.String(), "usage: reflux update") {
		t.Errorf("update -h: calls=%q out=%q", *calls, out.String())
	}
}

func TestHelpForEveryCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	t.Setenv("REFLUX_FLEET", filepath.Join(t.TempDir(), "missing.json"))
	calls := fakeDocker(t, "")

	commands := [][]string{
		{"add", "phone", "--url", testURL},
		{"list"},
		{"show", "phone"},
		{"pause", "phone"},
		{"resume", "phone"},
		{"expire", "phone", "30d"},
		{"rename", "a", "b"},
		{"docs", "phone", "remove", "2"},
		{"requests", "approve", "1"},
		{"invite", "list"},
		{"pool", "check"},
		{"cups", "add", "phone"},
		{"mailru", "login"},
		{"telemost", "create"},
		{"vkteams", "create"},
		{"jitsi", "create"},
		{"revoke", "phone"},
		{"apply", "--dry-run"},
		{"update"},
		{"restart", "phone"},
		{"heal"},
		{"status"},
		{"doctor"},
		{"speedtest"},
		{"gateway", "russia", "direct"},
		{"bot", "run"},
		{"web", "run"},
		{"logs", "phone"},
		{"client-logs", "phone"},
		{"debug", "phone", "2"},
		{"backup", "install"},
		{"restore", "backup.tar.gz"},
		{"setup"},
		{"board", "show", "phone"},
		{"version"},
		{"hosts"},
		{"menu"},
	}
	for _, base := range commands {
		for _, flag := range []string{"--help", "-h", "--h"} {
			args := append(append([]string(nil), base...), flag)
			var out strings.Builder
			if err := run(args, strings.NewReader(""), &out); err != nil {
				t.Errorf("%q: %v", args, err)
				continue
			}
			text := out.String()
			if !strings.Contains(strings.ToLower(text), "usage") {
				t.Errorf("%q: output %q has no usage", args, text)
			}
			if !strings.Contains(text, "reflux "+base[0]) {
				t.Errorf("%q: output %q does not name reflux %s", args, text, base[0])
			}
		}
	}
	if len(*calls) != 0 {
		t.Errorf("help ran docker: %q", *calls)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("help touched REFLUX_HOME: %v (%v)", entries, err)
	}

	// An unknown command stays an unknown command even with --help.
	var out strings.Builder
	if err := run([]string{"bogus", "--help"}, strings.NewReader(""), &out); err == nil ||
		!strings.Contains(err.Error(), "unknown command") {
		t.Errorf("bogus --help: %v", err)
	}
}

// Extra arguments to update/speedtest (and the other no-argument commands)
// are refused with a hint instead of silently starting the action.
func TestNoArgCommandsRejectExtraArguments(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	t.Setenv("REFLUX_FLEET", filepath.Join(t.TempDir(), "missing.json"))
	calls := fakeDocker(t, "")
	for _, args := range [][]string{
		{"update", "--dry-run"},
		{"update", "--force"},
		{"speedtest", "--dry-run"},
		{"speedtest", "extra"},
		{"heal", "--dry-run"},
		{"list", "--host", "edge"},
	} {
		var out strings.Builder
		err := run(args, strings.NewReader(""), &out)
		if err == nil {
			t.Errorf("%q: accepted, the command ran", args)
			continue
		}
		if !strings.Contains(err.Error(), "global flags go before the command") ||
			!strings.Contains(err.Error(), "--help") {
			t.Errorf("%q: error lacks the hint: %v", args, err)
		}
		if out.Len() != 0 {
			t.Errorf("%q: wrote output: %q", args, out.String())
		}
	}
	if len(*calls) != 0 {
		t.Errorf("refused arguments still ran docker: %q", *calls)
	}
	if entries, err := os.ReadDir(home); err != nil || len(entries) != 0 {
		t.Errorf("refused arguments touched REFLUX_HOME: %v (%v)", entries, err)
	}
}
