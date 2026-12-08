package main

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// readOffer is the offer file as the node reads it.
func readOffer(t *testing.T, s Store, name string) offer {
	t.Helper()
	b, err := os.ReadFile(s.offerPath(name))
	if err != nil {
		t.Fatal(err)
	}
	var o offer
	if err := json.Unmarshal(b, &o); err != nil {
		t.Fatal(err)
	}
	return o
}

// The node's offer holds the client's current link; its version moves
// only when the link does, and never backwards.
func TestOfferFollowsTheLink(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c, err := s.Add("phone", "mailru", testURL)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.writeOffer(c, now); err != nil {
		t.Fatal(err)
	}
	first := readOffer(t, s, "phone")
	key, _ := s.Key("phone")
	if want, _ := shownLink(c, key); first.Link != want || !strings.HasPrefix(want, refluxPrefix) || first.Version != int64(1)<<32|1 {
		t.Errorf("first offer %+v", first)
	}
	// The node's core reads the file with the same check it applies on
	// the client: an offer it refuses never leaves the node.
	raw, _ := os.ReadFile(s.offerPath("phone"))
	if _, err := control.DecodeConfigOffer(raw); err != nil {
		t.Errorf("the core refuses the offer file: %v", err)
	}
	if st, _ := os.Stat(s.offerPath("phone")); st.Mode().Perm() != 0o600 {
		t.Errorf("offer mode %v", st.Mode().Perm())
	}
	s.writeOffer(c, now.Add(time.Hour))
	if o := readOffer(t, s, "phone"); o != first {
		t.Errorf("rewritten without a change: %+v", o)
	}
	c, _ = s.AddDoc("phone", Doc{"mailru", docB})
	s.writeOffer(c, now.Add(-time.Hour)) // a clock set back
	if o := readOffer(t, s, "phone"); o.Link == first.Link || o.Version != first.Version+1 {
		t.Errorf("after a new document: %+v (was %+v)", o, first)
	}
	if conf := nodeConf(c); !strings.Contains(conf, "ConfigOfferFile = /config/offer\n") {
		t.Errorf("node.conf has no offer file:\n%s", conf)
	}
}

// The version is the client's (epoch, seq) pair rather than the clock: a
// change steps it by one, no change leaves it alone, and it starts above
// the unix seconds it used to be.
func TestOfferVersionIsAPair(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c, err := s.Add("phone", "mailru", testURL)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if err := s.writeOffer(c, now); err != nil {
		t.Fatal(err)
	}
	first := readOffer(t, s, "phone")
	if want := int64(1)<<32 | 1; first.Version != want {
		t.Errorf("first version %d, want %d", first.Version, want)
	}
	// Above any clock figure an old server could have written.
	if far := time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC).Unix(); first.Version <= far {
		t.Errorf("version %d is not above the clock (%d)", first.Version, far)
	}
	s.writeOffer(c, now.Add(time.Hour))
	if o := readOffer(t, s, "phone"); o.Version != first.Version {
		t.Errorf("version moved without a change: %d -> %d", first.Version, o.Version)
	}
	c, _ = s.AddDoc("phone", Doc{"mailru", docB})
	s.writeOffer(c, now.Add(-24*time.Hour)) // the clock is not what counts
	if o := readOffer(t, s, "phone"); o.Version != first.Version+1 {
		t.Errorf("after a change: %d, want %d", o.Version, first.Version+1)
	}
	if got, _ := s.Get("phone"); got.ConfigEpoch != 1 || got.ConfigSeq != 2 {
		t.Errorf("client.json keeps epoch %d seq %d, want 1 and 2", got.ConfigEpoch, got.ConfigSeq)
	}
}

// A client.json from before the pair keeps its number: the seq starts at
// the version the offer file already has.
func TestOfferContinuesTheOldVersion(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c, err := s.Add("phone", "mailru", testURL)
	if err != nil {
		t.Fatal(err)
	}
	key, _ := s.Key("phone")
	link, _ := shownLink(c, key)
	const oldVersion = int64(1765000000) // a clock figure an old reflux wrote
	if err := writeJSON(s.offerPath("phone"), offer{Link: link, Version: oldVersion}); err != nil {
		t.Fatal(err)
	}
	if err := s.writeOffer(c, time.Now()); err != nil {
		t.Fatal(err)
	}
	want := int64(1)<<32 | oldVersion
	if o := readOffer(t, s, "phone"); o.Version != want {
		t.Errorf("version %d, want %d", o.Version, want)
	}
	if got, _ := s.Get("phone"); got.ConfigEpoch != 1 || got.ConfigSeq != uint64(oldVersion) {
		t.Errorf("client.json keeps epoch %d seq %d, want 1 and %d", got.ConfigEpoch, got.ConfigSeq, oldVersion)
	}
	c, _ = s.AddDoc("phone", Doc{"mailru", docB})
	if err := s.writeOffer(c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if o := readOffer(t, s, "phone"); o.Version != want+1 {
		t.Errorf("after a change: %d, want %d", o.Version, want+1)
	}
}

// A restore hands every client a pair above the one it had: the backup's
// offer files are older, and a client ignores what is not newer.
func TestRestoreRaisesTheOfferEpoch(t *testing.T) {
	s := Store{Root: t.TempDir()}
	c, err := s.Add("phone", "mailru", testURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.writeOffer(c, time.Now()); err != nil {
		t.Fatal(err)
	}
	held := readOffer(t, s, "phone").Version // what the client has
	archive, err := s.makeBackup(t.TempDir(), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// The content moves on after the backup was made.
	c, _ = s.AddDoc("phone", Doc{"mailru", docB})
	if err := s.writeOffer(c, time.Now()); err != nil {
		t.Fatal(err)
	}
	if held = readOffer(t, s, "phone").Version; held <= int64(1)<<32|1 {
		t.Fatalf("the change did not move the version: %d", held)
	}
	if err := s.restoreBackup(archive); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get("phone")
	if err != nil {
		t.Fatal(err)
	}
	if got.ConfigEpoch != 2 || got.ConfigSeq != 1 {
		t.Errorf("after the restore: epoch %d seq %d, want 2 and 1", got.ConfigEpoch, got.ConfigSeq)
	}
	// The offer the backup brought back is rebuilt above the held version.
	if err := s.writeOffer(got, time.Now()); err != nil {
		t.Fatal(err)
	}
	if v := readOffer(t, s, "phone").Version; v <= held {
		t.Errorf("the restore offered %d, not above %d", v, held)
	}
	// Restoring the same archive again goes on, it does not go back.
	if err := s.restoreBackup(archive); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Get("phone"); got.ConfigEpoch != 3 {
		t.Errorf("a second restore: epoch %d, want 3", got.ConfigEpoch)
	}
}
