package jitsi

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func TestJFilterDropsRoomLinesOnly(t *testing.T) {
	var out bytes.Buffer
	f := &jFilter{next: &out}
	in := strings.Join([]string{
		"2027/01/02 15:00:00 j: rejoin joining room room-0123456789abcdef as Иван",
		"2027/01/02 15:00:00 j: leave-muc handshake ok for room room-0123456789abcdef",
		"2027/01/02 15:00:00 j: rejoin leave-muc failed: boom",
		"2027/01/02 15:00:00 [jitsi] something else",
		"2027/01/02 15:00:00 regular line",
		"",
	}, "\n")
	if _, err := f.Write([]byte(in)); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	if strings.Contains(got, "room-0123456789abcdef") {
		t.Errorf("the room name reached the log:\n%s", got)
	}
	for _, want := range []string{"[jitsi] something else", "regular line"} {
		if !strings.Contains(got, want) {
			t.Errorf("filter dropped %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "j: rejoin") || strings.Contains(got, "j: leave-muc") {
		t.Errorf("j library line survived:\n%s", got)
	}
}

func TestQuietJInstallsOnceAndWrapsTheCurrentWriter(t *testing.T) {
	oldWriter, oldFlags := log.Writer(), log.Flags()
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	var buf bytes.Buffer
	log.SetOutput(&buf)
	quietJ()
	first, ok := log.Writer().(*jFilter)
	if !ok {
		t.Fatalf("log writer = %T, want *jFilter", log.Writer())
	}
	quietJ()
	if log.Writer() != first {
		t.Error("quietJ wrapped the filter again")
	}
	log.Print("j: rejoin joining room secretroom")
	log.Print("kept line")
	if strings.Contains(buf.String(), "secretroom") {
		t.Errorf("room leaked: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "kept line") {
		t.Errorf("other log lines lost: %q", buf.String())
	}
}
