package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
