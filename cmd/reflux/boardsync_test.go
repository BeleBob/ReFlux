package main

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
)

// fakeBoard is the boards as the network sees them: the last record a publish
// left, per board hash, plus the failures the next write should hit.
type fakeBoard struct {
	records map[string][]byte
	writes  int
	fail    error
}

func (f *fakeBoard) write(_ Client, hash string, raw []byte) error {
	if f.fail != nil {
		return f.fail
	}
	if f.records == nil {
		f.records = map[string][]byte{}
	}
	f.records[hash] = append([]byte(nil), raw...)
	f.writes++
	return nil
}

// has opens the record left on the board the way a reader would.
func (f *fakeBoard) has(s Store, c Client) (bool, error) {
	raw := f.records[c.Boards[0]]
	if raw == nil {
		return false, nil
	}
	secret, err := s.Key(c.Name)
	if err != nil {
		return false, err
	}
	pub, err := s.SigningPublicKey()
	if err != nil {
		return false, err
	}
	rawID, err := hex.DecodeString(c.ChannelID)
	if err != nil || len(rawID) != 16 {
		return false, err
	}
	var id [16]byte
	copy(id[:], rawID)
	rec, err := bulletin.Open(raw, bulletin.Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, c.ConfigEpoch, 0, time.Now())
	if err != nil {
		return false, nil
	}
	return rec.Kind == bulletin.KindConfig && rec.Epoch == c.ConfigEpoch, nil
}

// The record follows the channel: one is left on the first tick, a tick
// without changes writes nothing, and a changed document or access state is a
// new version. A channel without a board is never touched.
func TestBoardsSyncFollowsTheChannel(t *testing.T) {
	s, c := testChannel(t)
	now := time.Now()
	board := &fakeBoard{}
	read := func(c Client) (bool, error) { return board.has(s, c) }
	if published, err := syncBoards(s, now, board.write, read); err != nil || len(published) != 0 || board.writes != 0 {
		t.Fatalf("a channel with no board: %v %v, %d write(s)", published, err, board.writes)
	}

	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	published, err := syncBoards(s, now, board.write, read)
	if err != nil || len(published) != 1 || board.writes != 1 {
		t.Fatalf("first sync: %v %v, %d write(s)", published, err, board.writes)
	}
	if c, err = s.Get(c.Name); err != nil || c.ConfigDigest == "" || c.ConfigPublished.IsZero() || c.ConfigChecked.IsZero() {
		t.Fatalf("the sync did not record what it left: %v %v", c.ConfigDigest, err)
	}
	seq := c.ConfigSeq

	published, err = syncBoards(s, now.Add(time.Minute), board.write, read)
	if err != nil || len(published) != 0 || board.writes != 1 {
		t.Fatalf("quiet sync: %v %v, %d write(s)", published, err, board.writes)
	}
	if c, _ = s.Get(c.Name); c.ConfigSeq != seq {
		t.Fatalf("a quiet sync moved the version to %d", c.ConfigSeq)
	}

	// A new document and a pause are both changes the app must see.
	for i, change := range []func(c *Client){
		func(c *Client) { c.Backups = append(c.Backups, Doc{Transport: "cupsonline", URL: "cups://new"}) },
		func(c *Client) { c.Paused = true },
	} {
		c, err := s.Get(c.Name)
		if err != nil {
			t.Fatal(err)
		}
		change(&c)
		if err := s.Save(c); err != nil {
			t.Fatal(err)
		}
		published, err := syncBoards(s, now.Add(time.Duration(i+2)*time.Minute), board.write, read)
		if err != nil || len(published) != 1 || board.writes != 2+i {
			t.Fatalf("change %d: %v %v, %d write(s)", i, published, err, board.writes)
		}
	}
}

// A board that holds the record one version behind (the version moved for the
// node's own ConfigOffer, offer.go) still has it: the check asks for any record
// of the channel's epoch, and only a board without one is republished.
func TestBoardsCheckTakesARecordOneVersionBehind(t *testing.T) {
	s, c := testChannel(t)
	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	c.ChannelID = testChannelID
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	c, err := s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	// The record on the board was left at the version the store had, then the
	// version moved on its own.
	board := sealedConfig(t, s, c, c.ConfigSeq)
	c.ConfigSeq++
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	c, err = s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}

	read := func(_ bulletin.Keys, _ string, minEpoch uint32, minSeq uint64) (*bulletin.Record, bool, error) {
		// What a board does: a record below the asked version is not given.
		if board.Epoch < minEpoch || (board.Epoch == minEpoch && board.Seq < minSeq) {
			return nil, false, nil
		}
		return board, true, nil
	}
	ok, err := boardHasRecordWith(s, c, read)
	if err != nil || !ok {
		t.Fatalf("a record one version behind was counted as lost: %v, %v", ok, err)
	}
}

// A write that failed is not marked as done and is tried again; a board that
// lost its record is noticed by the check and gets a new one, while an
// ordinary tick inside the check window costs nothing.
func TestBoardsSyncHealsAndRetries(t *testing.T) {
	s, c := testChannel(t)
	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	now := time.Now()
	board := &fakeBoard{fail: errors.New("the write failed")}
	read := func(c Client) (bool, error) { return board.has(s, c) }

	published, err := syncBoards(s, now, board.write, read)
	if err == nil || len(published) != 0 {
		t.Fatalf("a failed write reported %v, %v", published, err)
	}
	if c, err = s.Get(c.Name); err != nil || c.ConfigDigest != "" || !c.ConfigPublished.IsZero() {
		t.Fatalf("a failed write was recorded as done: %+v", c)
	}

	board.fail = nil
	published, err = syncBoards(s, now.Add(time.Minute), board.write, read)
	if err != nil || len(published) != 1 || board.writes != 1 {
		t.Fatalf("retry: %v %v, %d write(s)", published, err, board.writes)
	}

	board.records = map[string][]byte{}
	published, err = syncBoards(s, now.Add(2*time.Minute), board.write, read)
	if err != nil || len(published) != 0 || board.writes != 1 {
		t.Fatalf("early check: %v %v, %d write(s)", published, err, board.writes)
	}
	published, err = syncBoards(s, now.Add(boardVerifyEvery+2*time.Minute), board.write, read)
	if err != nil || len(published) != 1 || board.writes != 2 {
		t.Fatalf("healing sync: %v %v, %d write(s)", published, err, board.writes)
	}

	// The version moves for the node's own ConfigOffer as well: a record that
	// is one step behind still says what the channel says, so nothing is
	// published for it.
	c, err = s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	c.ConfigSeq++
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	published, err = syncBoards(s, now.Add(2*boardVerifyEvery+2*time.Minute), board.write, read)
	if err != nil || len(published) != 0 || board.writes != 2 {
		t.Fatalf("an offer bump published: %v %v, %d write(s)", published, err, board.writes)
	}
}

// sealedConfig is a config record of the channel at the given version, the way
// a publish leaves it on the board.
func sealedConfig(t *testing.T, s Store, c Client, seq uint64) *bulletin.Record {
	t.Helper()
	secret, err := s.Key(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	sign, err := s.SigningKey()
	if err != nil {
		t.Fatal(err)
	}
	rawID, err := hex.DecodeString(c.ChannelID)
	if err != nil || len(rawID) != 16 {
		t.Fatalf("channel id %q", c.ChannelID)
	}
	var id [16]byte
	copy(id[:], rawID)
	payload, err := boardPayload(c, secret, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := bulletin.Seal(bulletin.Header{
		Kind:     bulletin.KindConfig,
		Epoch:    c.ConfigEpoch,
		Seq:      seq,
		IssuedAt: time.Now().Unix(),
		TTL:      boardRecordTTL,
	}, payload, bulletin.SealKeys{ChannelID: id, Secret: secret, Sign: sign})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	rec, err := bulletin.Open(raw, bulletin.Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: func() []byte { p, _ := s.SigningPublicKey(); return p }()}, 0, 0, time.Now())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return &rec
}
