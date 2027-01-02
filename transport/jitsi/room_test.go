package jitsi

import (
	"strings"
	"testing"
)

func TestParseRoomCanonicalAndLooseForms(t *testing.T) {
	const room = "room-0123456789abcdef"
	const canonical = "https://meet.example.org/" + room
	for _, in := range []string{
		canonical,
		canonical + "/",
		"  " + canonical + "\n",
		"https://MEET.Example.ORG/" + strings.ToUpper(room),
	} {
		host, gotRoom, got, err := ParseRoom(in)
		if err != nil || host != "meet.example.org" || gotRoom != room || got != canonical {
			t.Errorf("ParseRoom(%q) = %q, %q, %q, %v; want meet.example.org, %q, %q", in, host, gotRoom, got, err, room, canonical)
		}
		if norm, err := NormalizeRoom(in); err != nil || norm != canonical {
			t.Errorf("NormalizeRoom(%q) = %q, %v", in, norm, err)
		}
	}
}

func TestParseRoomRefuses(t *testing.T) {
	const room = "room-0123456789abcdef"
	bad := map[string]string{
		"empty":            "",
		"spaces":           "   ",
		"http":             "http://meet.example.org/" + room,
		"no scheme":        "meet.example.org/" + room,
		"no room":          "https://meet.example.org/",
		"no room no slash": "https://meet.example.org",
		"userinfo":         "https://u:p@meet.example.org/" + room,
		"port":             "https://meet.example.org:8443/" + room,
		"query":            "https://meet.example.org/" + room + "?x=1",
		"fragment":         "https://meet.example.org/" + room + "#frag",
		"extra segment":    "https://meet.example.org/" + room + "/more",
		"short room":       "https://meet.example.org/abc",
		"long room":        "https://meet.example.org/" + strings.Repeat("a", 129),
		"bad room char":    "https://meet.example.org/room.0123456789",
		"leading dash":     "https://meet.example.org/-room0123456789",
		"space in room":    "https://meet.example.org/room 0123456789",
		"single label":     "https://meet/" + room,
		"ipv4 host":        "https://192.168.1.10/" + room,
		"bad host label":   "https://meet..example.org/" + room,
		"host dash":        "https://-meet.example.org/" + room,
		"empty host":       "https:///" + room,
	}
	for name, in := range bad {
		if _, _, _, err := ParseRoom(in); err == nil {
			t.Errorf("%s: accepted %q", name, in)
		} else if strings.Contains(err.Error(), room) || strings.Contains(err.Error(), "example") {
			t.Errorf("%s: error quotes the link: %v", name, err)
		}
	}
}

func TestCanonicalRoomFitsTheProvisionRule(t *testing.T) {
	// provision/transports.go validates a jitsi link by NormalizeRoom; the
	// canonical form is lower case and one path segment.
	canon, err := NormalizeRoom("https://Meet.Example.ORG/Room-ABCDEF123456/")
	if err != nil {
		t.Fatal(err)
	}
	if canon != "https://meet.example.org/room-abcdef123456" {
		t.Fatalf("canonical = %q", canon)
	}
}
