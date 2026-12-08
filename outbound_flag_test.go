package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReadPEMFiles(t *testing.T) {
	dir := t.TempDir()
	a := filepath.Join(dir, "a.pem")
	b := filepath.Join(dir, "b.crt")
	if err := os.WriteFile(a, []byte("CERT A\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, []byte("CERT B"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := readPEMFiles(" " + a + " , " + b + " ")
	if err != nil {
		t.Fatalf("readPEMFiles: %v", err)
	}
	if string(got) != "CERT A\n\nCERT B\n" {
		t.Fatalf("bundle %q", got)
	}

	if got, err := readPEMFiles(""); err != nil || got != nil {
		t.Fatalf("empty list: %q, %v", got, err)
	}
	if _, err := readPEMFiles(filepath.Join(dir, "missing.pem")); err == nil {
		t.Fatal("a missing file was accepted")
	}
	empty := filepath.Join(dir, "empty.pem")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readPEMFiles(empty); err == nil {
		t.Fatal("an empty file was accepted")
	}
}
