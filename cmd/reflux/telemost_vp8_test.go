package main

import (
	"io"
	"strings"
	"testing"
)

// reflux telemost vp8 writes the mode into client.json and renders it into
// the node's environment; apply keeps it, auto clears it.
func TestTelemostVP8ModeCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	calls := fakeDocker(t, "")
	if err := run([]string{"add", "phone", "--url", testURL, "--no-apply"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	s := Store{Root: home}
	if err := run([]string{"apply"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(readCompose(t, s), "TELEMOST_VP8_MODE") {
		t.Error("a node has TELEMOST_VP8_MODE before anyone set it")
	}
	var out strings.Builder
	if err := run([]string{"telemost", "vp8", "phone"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "auto") {
		t.Errorf("default mode said %q", out.String())
	}

	out.Reset()
	if err := run([]string{"telemost", "vp8", "phone", "frame"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "2.1.7") {
		t.Errorf("frame warning missing: %q", out.String())
	}
	if !strings.Contains(strings.Join(*calls, "\n"), "--force-recreate node-phone") {
		t.Errorf("the node was not recreated: %q", *calls)
	}
	if c, _ := s.Get("phone"); c.TelemostVP8Mode != "frame" {
		t.Errorf("client.json keeps %q", c.TelemostVP8Mode)
	}
	if got := readCompose(t, s); !strings.Contains(got, `"TELEMOST_VP8_MODE": "frame"`) {
		t.Errorf("compose has no TELEMOST_VP8_MODE=frame:\n%s", got)
	}

	// apply and update rewrite compose.yml: the mode must stay.
	if err := run([]string{"apply"}, nil, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got := readCompose(t, s); !strings.Contains(got, `"TELEMOST_VP8_MODE": "frame"`) {
		t.Error("apply dropped TELEMOST_VP8_MODE")
	}

	out.Reset()
	if err := run([]string{"telemost", "vp8", "phone", "kf"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Get("phone"); c.TelemostVP8Mode != "kf" {
		t.Errorf("kf: client.json keeps %q", c.TelemostVP8Mode)
	}
	if got := readCompose(t, s); !strings.Contains(got, `"TELEMOST_VP8_MODE": "kf"`) {
		t.Errorf("compose has no TELEMOST_VP8_MODE=kf:\n%s", got)
	}

	out.Reset()
	if err := run([]string{"telemost", "vp8", "phone", "auto"}, nil, &out); err != nil {
		t.Fatal(err)
	}
	if c, _ := s.Get("phone"); c.TelemostVP8Mode != "" {
		t.Errorf("auto: client.json keeps %q", c.TelemostVP8Mode)
	}
	if strings.Contains(readCompose(t, s), "TELEMOST_VP8_MODE") {
		t.Error("auto left TELEMOST_VP8_MODE in compose")
	}

	for _, bad := range [][]string{
		{"telemost", "vp8"},
		{"telemost", "vp8", "phone", "maybe"},
		{"telemost", "vp8", "phone", "frame", "extra"},
		{"telemost", "vp8", "nobody", "frame"},
	} {
		if err := run(bad, nil, io.Discard); err == nil {
			t.Errorf("accepted %v", bad)
		}
	}
}
