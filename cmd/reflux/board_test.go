package main

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
)

// testChannel makes a client with a key and two documents, the way add does.
func testChannel(t *testing.T) (Store, Client) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	c, err := s.Add("probe", "mailru", "https://cloud.mail.ru/public/main")
	if err != nil {
		t.Fatal(err)
	}
	c.Backups = []Doc{{Transport: "mailru", URL: "https://cloud.mail.ru/public/backup"}}
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	c, err = s.Get("probe")
	if err != nil {
		t.Fatal(err)
	}
	c.ConfigEpoch, c.ConfigSeq = 3, 17
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	return s, c
}

// The record is the channel as the app needs it: every document with its
// priority, the key, the access state, and a version copied from the pair.
func TestBoardRecordCarriesTheChannel(t *testing.T) {
	s, c := testChannel(t)
	c, err := s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}

	var got struct {
		hash string
		raw  []byte
	}
	written, err := publishBoardWith(s, c, time.Now(), func(_ Client, hash string, raw []byte) error {
		got.hash, got.raw = hash, append([]byte(nil), raw...)
		return nil
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	// No board on the client: nothing is written, which is the opt-in rule.
	if written != 0 || got.raw != nil {
		t.Fatalf("a channel with no board published %d record(s)", written)
	}

	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	written, err = publishBoardWith(s, c, time.Now(), func(_ Client, hash string, raw []byte) error {
		got.hash, got.raw = hash, append([]byte(nil), raw...)
		return nil
	})
	if err != nil {
		t.Fatalf("publish: %v", err)
	}
	if written != 1 || got.hash != "b394daa2f1d45b1a26800651fc3c9453" {
		t.Fatalf("published %d to %q", written, got.hash)
	}

	c, err = s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if c.ChannelID == "" {
		t.Fatal("no channel id was made")
	}
	secret, err := s.Key(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := s.SigningPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	rawID, _ := hex.DecodeString(c.ChannelID)
	var id [16]byte
	copy(id[:], rawID)
	rec, err := bulletin.Open(got.raw, bulletin.Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 0, 0, time.Now())
	if err != nil {
		t.Fatalf("open the record: %v", err)
	}
	// The record is one step above the pair the client had: a publish is a
	// new version, and a reader refuses one that is not newer.
	if rec.Kind != bulletin.KindConfig || rec.Epoch != 3 || rec.Seq != 18 {
		t.Fatalf("record %+v", rec.Header)
	}
	var cfg boardConfig
	if err := json.Unmarshal(rec.Payload, &cfg); err != nil {
		t.Fatalf("payload: %v", err)
	}
	if cfg.Key.Secret != secret || cfg.Name != c.Name {
		t.Fatalf("payload %+v", cfg)
	}
	// Documents of one carrier share a priority on purpose (docs.go): both
	// mail.ru documents are equal, so the record must not invent an order.
	if len(cfg.Transports) != 2 || cfg.Transports[0].URL != c.URL ||
		cfg.Transports[1].URL != "https://cloud.mail.ru/public/backup" ||
		cfg.Transports[0].Priority != cfg.Transports[1].Priority {
		t.Fatalf("transports %+v", cfg.Transports)
	}
	if cfg.Access.State != "active" {
		t.Fatalf("access %+v", cfg.Access)
	}

	// Another channel's key must not open it, even with the same secret.
	otherID, _ := bulletin.NewChannelID()
	if _, err := bulletin.Open(got.raw, bulletin.Keys{ChannelID: otherID, Secrets: []string{secret}, ServerPub: pub}, 0, 0, time.Now()); err == nil {
		t.Fatal("the record opened for another channel")
	}
}

// Paused and expired channels say so in the record: the app shows the state
// instead of retrying a node that is not there.
func TestBoardRecordSaysTheAccessState(t *testing.T) {
	s, c := testChannel(t)
	c.Paused = true
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	secret, _ := s.Key(c.Name)
	payload, err := boardPayload(c, secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var cfg boardConfig
	json.Unmarshal(payload, &cfg)
	if cfg.Access.State != "paused" {
		t.Fatalf("paused channel: %+v", cfg.Access)
	}

	c.Paused = false
	c.Expires = time.Now().Add(-time.Hour)
	payload, _ = boardPayload(c, secret, time.Now())
	json.Unmarshal(payload, &cfg)
	if cfg.Access.State != "expired" || cfg.Access.ExpiresAt == 0 {
		t.Fatalf("expired channel: %+v", cfg.Access)
	}
}

// The signing key is made once, kept 0600, and does not change under a
// second call - every channel's record is signed with the same key.
func TestSigningKeyIsMadeOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("REFLUX_HOME", home)
	s := Store{Root: home}
	first, err := s.SigningKey()
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.SigningKey()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, second) {
		t.Fatal("the signing key changed between calls")
	}
	info, err := os.Stat(filepath.Join(home, signingKeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("signing key mode %v", info.Mode().Perm())
	}
	pub, err := s.SigningPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pub, first.Public().(ed25519.PublicKey)) {
		t.Fatal("public key does not match")
	}
}

// The channel id is made once and kept: a record from before a restart must
// still open.
func TestChannelIDIsMadeOnce(t *testing.T) {
	s, c := testChannel(t)
	first, id1, err := ensureChannelID(s, c)
	if err != nil {
		t.Fatal(err)
	}
	again, id2, err := ensureChannelID(s, first)
	if err != nil {
		t.Fatal(err)
	}
	if first.ChannelID == "" || first.ChannelID != again.ChannelID || id1 != id2 {
		t.Fatalf("channel id changed: %q then %q", first.ChannelID, again.ChannelID)
	}
}

// The invite link gives a device the board, the channel and the server's
// key - nothing that a device able to read the board does not already get.
func TestBoardInviteLink(t *testing.T) {
	s, c := testChannel(t)
	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	var out bytes.Buffer
	if err := cmdBoard(s, []string{"invite", c.Name}, &out); err != nil {
		t.Fatalf("invite: %v", err)
	}
	link := strings.TrimSpace(out.String())
	if !share.IsInviteLink(link) {
		t.Fatalf("not an invite link: %q", link)
	}
	inv, err := share.ParseInviteLink(link)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if inv.Board != "b394daa2f1d45b1a26800651fc3c9453" || inv.Name != c.Name {
		t.Fatalf("invite %+v", inv)
	}
	saved, err := s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if inv.Channel != saved.ChannelID || inv.Channel == "" {
		t.Fatalf("invite channel %q, client %q", inv.Channel, saved.ChannelID)
	}
	pub, err := s.SigningPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := share.DecodePublicKey(inv.Public)
	if err != nil || !bytes.Equal(decoded, pub) {
		t.Fatalf("invite key: %v", err)
	}
	if inv.Up != "" {
		t.Fatalf("the invite carries an up board the client has not set: %q", inv.Up)
	}

	// A client without a board cannot make one.
	other, err := s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	other.Boards = nil
	if err := s.Save(other); err != nil {
		t.Fatal(err)
	}
	if err := cmdBoard(s, []string{"invite", c.Name}, &out); err == nil {
		t.Fatal("an invite was made with no board")
	}
}

// The payload tells the app where to write its reports, so a device learns
// the up board with its config, without a second link.
func TestBoardPayloadCarriesTheUpBoard(t *testing.T) {
	s, c := testChannel(t)
	c.BoardUp = "14997450f17b3e7d646b296a0c8e8963"
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Get(c.Name)
	secret, _ := s.Key(c.Name)
	payload, err := boardPayload(c, secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	var cfg boardConfig
	if err := json.Unmarshal(payload, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.BoardUp != c.BoardUp {
		t.Fatalf("board_up %q", cfg.BoardUp)
	}
}

// A person's link from the client bot: the board invite once the channel has
// a board (the app reads its config there), the share link before that.
func TestAccessLinkPrefersTheBoardInvite(t *testing.T) {
	s, c := testChannel(t)
	c, _ = s.Get(c.Name)
	link, err := accessLink(s, c)
	if err != nil {
		t.Fatalf("access link: %v", err)
	}
	if share.IsInviteLink(link) {
		t.Fatalf("a channel with no board got an invite: %q", link)
	}

	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	link, err = accessLink(s, c)
	if err != nil {
		t.Fatalf("access link with a board: %v", err)
	}
	if !share.IsInviteLink(link) {
		t.Fatalf("a channel with a board got %q, want the board invite", link)
	}
	inv, err := share.ParseInviteLink(link)
	if err != nil || inv.Board != "b394daa2f1d45b1a26800651fc3c9453" {
		t.Fatalf("invite %+v, %v", inv, err)
	}
	if inv.Secret != func() string { k, _ := s.Key(c.Name); return k }() {
		t.Fatal("the invite does not carry the channel's key")
	}
}

// A channel published for the first time has no channel id yet, and the
// record is sealed with the one the publish makes: the writer must get the
// client that has it, not the copy from before.
func TestFirstPublishMakesTheChannelID(t *testing.T) {
	s, c := testChannel(t)
	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	c.ChannelID = ""
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	var seen string
	written, err := publishBoardWith(s, c, time.Now(), func(got Client, hash string, raw []byte) error {
		seen = got.ChannelID
		return nil
	})
	if err != nil {
		t.Fatalf("first publish: %v", err)
	}
	if written != 1 || len(seen) != 32 {
		t.Fatalf("published %d record(s), the writer got channel id %q", written, seen)
	}
	if c, err = s.Get(c.Name); err != nil || c.ChannelID != seen {
		t.Fatalf("stored channel id %q, %v", c.ChannelID, err)
	}
}

func TestBoardHashIsValidated(t *testing.T) {
	good := "b394daa2f1d45b1a26800651fc3c9453"
	if !validBoardHash(good) {
		t.Fatal("a real hash is refused")
	}
	for _, bad := range []string{"", "abc", good + "0", "zz" + good[2:], "https://boards.yandex.ru/whiteboard/?hash=" + good} {
		if validBoardHash(bad) {
			t.Fatalf("%q is accepted", bad)
		}
	}
}

// addBoard attaches a board the way `reflux board add` does.
func addBoard(t *testing.T, s Store, name, hash string) Client {
	t.Helper()
	c, err := s.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	c.Boards = append(c.Boards, hash)
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	c, err = s.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
