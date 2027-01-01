package vkteams

import (
	"strings"
	"testing"
)

func TestParseRoomShapes(t *testing.T) {
	const hash = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdEfGhIjKl"
	const canonical = "https://calls.myteam.mail.ru/join/" + hash
	for _, in := range []string{
		canonical,
		canonical + "/",
		"  " + canonical + "\n",
		"https://myteam.mail.ru/webim/vkcalls.html?saas=1&call_id=" + hash,
		"https://myteam.mail.ru/webim/vkcalls.html?call_id=" + hash,
		hash,
	} {
		gotHash, gotLink, err := ParseRoom(in)
		if err != nil || gotHash != hash || gotLink != canonical {
			t.Errorf("ParseRoom(%q) = %q, %q, %v; want %q, %q", in, gotHash, gotLink, err, hash, canonical)
		}
		if norm, err := NormalizeRoom(in); err != nil || norm != canonical {
			t.Errorf("NormalizeRoom(%q) = %q, %v", in, norm, err)
		}
	}
}

func TestParseRoomRefuses(t *testing.T) {
	const secretish = "AbCdEf123456"
	for name, in := range map[string]string{
		"empty":          "",
		"whitespace":     "   ",
		"http":           "http://calls.myteam.mail.ru/join/" + secretish,
		"other host":     "https://evil.example/join/" + secretish,
		"port":           "https://calls.myteam.mail.ru:8443/join/" + secretish,
		"userinfo":       "https://u:p@calls.myteam.mail.ru/join/" + secretish,
		"query on join":  "https://calls.myteam.mail.ru/join/" + secretish + "?x=1",
		"fragment":       "https://calls.myteam.mail.ru/join/" + secretish + "#frag",
		"extra segment":  "https://calls.myteam.mail.ru/join/" + secretish + "/more",
		"wrong path":     "https://calls.myteam.mail.ru/room/" + secretish,
		"short hash":     "https://calls.myteam.mail.ru/join/abc",
		"bad char":       "https://calls.myteam.mail.ru/join/abc.def",
		"web no call_id": "https://myteam.mail.ru/webim/vkcalls.html?saas=1",
		"web wrong path": "https://myteam.mail.ru/other?call_id=" + secretish,
		"web fragment":   "https://myteam.mail.ru/webim/vkcalls.html?call_id=" + secretish + "#x",
	} {
		if _, _, err := ParseRoom(in); err == nil {
			t.Errorf("%s: accepted %q", name, in)
			continue
		} else if strings.Contains(err.Error(), secretish) {
			t.Errorf("%s: error quotes the room: %v", name, err)
		}
	}
	if _, _, err := ParseRoom(""); err != ErrRoomURLRequired {
		t.Errorf("empty error = %v, want ErrRoomURLRequired", err)
	}
	if _, _, err := ParseRoom("https://evil.example/x"); err != ErrRoomRef {
		t.Errorf("bad host error = %v, want ErrRoomRef", err)
	}
}

func TestGuestName(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		n := GuestName()
		if n == "" {
			t.Fatal("empty guest name")
		}
		if !seen[n] {
			seen[n] = true
		}
	}
	if len(seen) < 5 {
		t.Errorf("guest names are not varied: %d distinct in 200 draws", len(seen))
	}
}
