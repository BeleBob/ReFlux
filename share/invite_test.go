package share

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"strings"
	"testing"
)

func sampleInvite(t *testing.T) Invite {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id := make([]byte, 16)
	rand.Read(id)
	board := make([]byte, 16)
	rand.Read(board)
	return Invite{V: 1, Board: hex.EncodeToString(board), Channel: hex.EncodeToString(id),
		Public: base64.StdEncoding.EncodeToString(pub), Name: "belebob",
		Secret: "a channel secret at least 16"}
}

func TestInviteRoundTrip(t *testing.T) {
	inv := sampleInvite(t)
	link, err := MakeInviteLink(inv)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	if !strings.HasPrefix(link, "reflux://inv1/") {
		t.Fatalf("link %q", link)
	}
	// A QR code holds this comfortably; keep it from growing unnoticed.
	if len(link) > 300 {
		t.Fatalf("link is %d characters", len(link))
	}
	got, err := ParseInviteLink(link)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if got != inv {
		t.Fatalf("parsed %+v, want %+v", got, inv)
	}
	if !IsInviteLink(link) {
		t.Fatal("IsInviteLink says no")
	}
	// The apps may hand either scheme to the scanner.
	other := strings.Replace(link, "reflux://", "openflux://", 1)
	if again, err := ParseInviteLink(other); err != nil || again != inv {
		t.Fatalf("openflux scheme: %+v, %v", again, err)
	}
}

func TestInviteRejectsBrokenPayloads(t *testing.T) {
	inv := sampleInvite(t)

	broken := func(fields string) string {
		return "reflux://inv1/" + base64.RawURLEncoding.EncodeToString([]byte(fields))
	}
	cases := map[string]string{
		"not an invite": "openflux://v1/abc",
		"junk base64":   "reflux://inv1/!!!!",
		"short board":   broken(`{"v":1,"h":"abc","c":"` + inv.Channel + `","p":"` + inv.Public + `"}`),
		"bad channel":   broken(`{"v":1,"h":"` + inv.Board + `","c":"zz` + inv.Channel[2:] + `","p":"` + inv.Public + `"}`),
		"short key":     broken(`{"v":1,"h":"` + inv.Board + `","c":"` + inv.Channel + `","p":"` + base64.StdEncoding.EncodeToString([]byte("short")) + `"}`),
	}
	for name, link := range cases {
		if _, err := ParseInviteLink(link); err == nil {
			t.Fatalf("%s: parsed", name)
		}
	}
	// A newer version is told apart from a damaged link.
	newer := "reflux://inv1/" + base64.RawURLEncoding.EncodeToString([]byte(`{"v":2,"h":"`+inv.Board+`","c":"`+inv.Channel+`","p":"`+inv.Public+`"}`))
	if _, err := ParseInviteLink(newer); err == nil || !strings.Contains(err.Error(), "newer") {
		t.Fatalf("newer version: %v", err)
	}
}

// The up board travels in the invite when the channel has one; without it
// the device has nowhere to leave a report.
func TestInviteCarriesTheUpBoard(t *testing.T) {
	inv := sampleInvite(t)
	inv.Up = "14997450f17b3e7d646b296a0c8e8963"
	link, err := MakeInviteLink(inv)
	if err != nil {
		t.Fatalf("make: %v", err)
	}
	got, err := ParseInviteLink(link)
	if err != nil || got.Up != inv.Up {
		t.Fatalf("up board %q, %v", got.Up, err)
	}
	inv.Up = "not-a-hash"
	if _, err := MakeInviteLink(inv); err == nil {
		t.Fatal("a broken up board hash was accepted")
	}
}

func TestMakeInviteLinkChecksTheFields(t *testing.T) {
	inv := sampleInvite(t)
	inv.Channel = "abc"
	if _, err := MakeInviteLink(inv); err == nil {
		t.Fatal("a short channel id was accepted")
	}
	inv = sampleInvite(t)
	inv.Public = base64.StdEncoding.EncodeToString([]byte("short"))
	if _, err := MakeInviteLink(inv); err == nil {
		t.Fatal("a short public key was accepted")
	}
}

func TestIsInviteLink(t *testing.T) {
	inv := sampleInvite(t)
	link, _ := MakeInviteLink(inv)
	for _, yes := range []string{link, " " + link + "\n", strings.Replace(link, "reflux://", "openflux://", 1)} {
		if !IsInviteLink(yes) {
			t.Fatalf("%q is not seen as an invite", yes)
		}
	}
	for _, no := range []string{"", "openflux://v1/abc", "https://example.com", "reflux://inv2/abc"} {
		if IsInviteLink(no) {
			t.Fatalf("%q is seen as an invite", no)
		}
	}
}
