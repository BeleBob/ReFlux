package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// channelDirs lists the subdirectories that hold a node.conf, in name order,
// and says so when there is none.
func TestChannelDirs(t *testing.T) {
	dir := t.TempDir()
	if _, err := channelDirs(dir); err == nil {
		t.Fatal("an empty directory reported a channel")
	}
	for _, name := range []string{"b", "a"} {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name, "node.conf"), []byte("[Interface]\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A directory without a conf and a plain file are not channels.
	os.MkdirAll(filepath.Join(dir, "state"), 0o700)
	os.WriteFile(filepath.Join(dir, "README"), []byte("x"), 0o600)

	got, err := channelDirs(dir)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "a,b" {
		t.Errorf("channels %v, want [a b] in name order", got)
	}
}

// Every line of a channel's output carries its name, also when a write stops
// in the middle of a line.
func TestPrefixWriter(t *testing.T) {
	var out strings.Builder
	w := newPrefixWriter("phone", &out)
	for _, part := range []string{"one\ntw", "o\n", "\nthree"} {
		if n, err := w.Write([]byte(part)); err != nil || n != len(part) {
			t.Fatalf("write %q: %d, %v", part, n, err)
		}
	}
	want := "[phone] one\n[phone] two\n[phone] \n[phone] three"
	if out.String() != want {
		t.Errorf("output %q, want %q", out.String(), want)
	}
}

// lockedBuffer is written by the supervisor's goroutines and read by the
// test.
type lockedBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A channel that keeps exiting is started again, with a pause that grows and
// then stops growing, and the supervisor stops starting it once it is asked
// to shut down.
func TestSupervisorRestartsAChannelThatExits(t *testing.T) {
	oldMin, oldMax := channelRestartMin, channelRestartMax
	channelRestartMin, channelRestartMax = 5*time.Millisecond, 20*time.Millisecond
	defer func() { channelRestartMin, channelRestartMax = oldMin, oldMax }()

	var out lockedBuffer // the supervisor writes from its own goroutines
	done := make(chan struct{})
	s := &supervisor{children: map[string]*exec.Cmd{}}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		// /bin/false exits at once, so the loop must restart it.
		s.serve("/bin/false", "phone", filepath.Join(t.TempDir(), "node.conf"), &out, &out, done)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for strings.Count(out.String(), "starting again") < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the channel was started %d times:\n%s", strings.Count(out.String(), "starting again"), out.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(done)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("the supervisor kept restarting after it was asked to stop")
	}
	// The pause grew and stayed within the bound: three restarts say at
	// least min, 2*min, max (5, 10, 20 ms here).
	if !strings.Contains(out.String(), "starting again in 5ms") || !strings.Contains(out.String(), "starting again in 20ms") {
		t.Errorf("pauses did not grow to the bound:\n%s", out.String())
	}
	s.mu.Lock()
	left := len(s.children)
	s.mu.Unlock()
	if left != 0 {
		t.Errorf("%d children left behind", left)
	}
}
