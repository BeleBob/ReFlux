package main

import (
	"encoding/hex"
	"errors"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
)

var errFakeBoard = errors.New("fake board: the write failed")

// fakeBoard is the boards as the network would see them: the last record a
// publish left, per board.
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

// has goes through the real record, opened the way a reader would.
func (f *fakeBoard) has(s Store, c Client) (bool, error) {
	if f.records == nil {
		return false, nil
	}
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
	rec, err := bulletin.Open(raw, bulletin.Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, c.ConfigEpoch, c.ConfigSeq, time.Now())
	if err != nil {
		return false, nil
	}
	return rec.Kind == bulletin.KindConfig && rec.Epoch == c.ConfigEpoch && rec.Seq == c.ConfigSeq, nil
}

// The record follows the channel: the first tick leaves one, the next leaves
// nothing, and a changed document brings a new version.
func TestBoardsSyncFollowsTheChannel(t *testing.T) {
	s, c := testChannel(t)
	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	board := &fakeBoard{}
	now := time.Now()
	read := func(c Client) (bool, error) { return board.has(s, c) }

	published, err := syncBoards(s, now, board.write, read)
	if err != nil {
		t.Fatalf("first sync: %v", err)
	}
	if len(published) != 1 || published[0] != c.Name || board.writes != 1 {
		t.Fatalf("first sync published %v after %d write(s)", published, board.writes)
	}
	c, err = s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if c.ConfigDigest == "" || c.ConfigPublished.IsZero() || c.ConfigChecked.IsZero() {
		t.Fatalf("the sync did not record what it left: %+v", c)
	}
	version := [2]uint64{uint64(c.ConfigEpoch), c.ConfigSeq}

	// Nothing changed: no second record, and the pair stays where it is.
	published, err = syncBoards(s, now.Add(time.Minute), board.write, read)
	if err != nil || len(published) != 0 || board.writes != 1 {
		t.Fatalf("quiet sync: %v %v, %d write(s)", published, err, board.writes)
	}
	if c, _ = s.Get(c.Name); c.ConfigSeq != version[1] {
		t.Fatalf("a quiet sync moved the version to %d", c.ConfigSeq)
	}

	// A new document is a new record: that is how a device learns the rooms.
	c, err = s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	c.Backups = append(c.Backups, Doc{Transport: "cupsonline", URL: "cups://new"})
	if err := s.Save(c); err != nil {
		t.Fatal(err)
	}
	published, err = syncBoards(s, now.Add(2*time.Minute), board.write, read)
	if err != nil || len(published) != 1 || board.writes != 2 {
		t.Fatalf("changed sync: %v %v, %d write(s)", published, err, board.writes)
	}
}

// Pausing a channel, expiring it and rotating its key are all changes the app
// must see, so each is a new record.
func TestBoardsSyncSeesTheAccessState(t *testing.T) {
	s, c := testChannel(t)
	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	board := &fakeBoard{}
	now := time.Now()
	read := func(c Client) (bool, error) { return board.has(s, c) }
	if _, err := syncBoards(s, now, board.write, read); err != nil {
		t.Fatal(err)
	}
	for i, change := range []func(c *Client){
		func(c *Client) { c.Paused = true },
		func(c *Client) { c.Paused = false; c.Expires = now.Add(time.Hour) },
	} {
		c, err := s.Get(c.Name)
		if err != nil {
			t.Fatal(err)
		}
		change(&c)
		if err := s.Save(c); err != nil {
			t.Fatal(err)
		}
		published, err := syncBoards(s, now.Add(time.Duration(i+1)*time.Minute), board.write, read)
		if err != nil || len(published) != 1 {
			t.Fatalf("change %d: %v %v", i, published, err)
		}
	}
}

// A board that lost its record (emptied by hand, replaced by a guest) gets a
// new one at the next check, without waiting for a content change.
func TestBoardsSyncHealsALostRecord(t *testing.T) {
	s, c := testChannel(t)
	c = addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	board := &fakeBoard{}
	now := time.Now()
	read := func(c Client) (bool, error) { return board.has(s, c) }
	if _, err := syncBoards(s, now, board.write, read); err != nil {
		t.Fatal(err)
	}
	board.records = map[string][]byte{}

	// The check is not every minute: inside its window the boards are left
	// alone, so an ordinary tick costs nothing.
	published, err := syncBoards(s, now.Add(time.Minute), board.write, read)
	if err != nil || len(published) != 0 || board.writes != 1 {
		t.Fatalf("early check: %v %v, %d write(s)", published, err, board.writes)
	}
	published, err = syncBoards(s, now.Add(boardVerifyEvery+time.Minute), board.write, read)
	if err != nil || len(published) != 1 || board.writes != 2 {
		t.Fatalf("healing sync: %v %v, %d write(s)", published, err, board.writes)
	}
}

// A board that cannot be written now is tried again, and the stored version
// does not pretend otherwise.
func TestBoardsSyncRetriesAFailedWrite(t *testing.T) {
	s, c := testChannel(t)
	addBoard(t, s, c.Name, "b394daa2f1d45b1a26800651fc3c9453")
	board := &fakeBoard{fail: errFakeBoard}
	now := time.Now()
	read := func(c Client) (bool, error) { return board.has(s, c) }

	published, err := syncBoards(s, now, board.write, read)
	if err == nil || len(published) != 0 {
		t.Fatalf("a failed write reported %v, %v", published, err)
	}
	c, err = s.Get(c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if c.ConfigDigest != "" || !c.ConfigPublished.IsZero() {
		t.Fatalf("a failed write was recorded as done: %+v", c)
	}

	board.fail = nil
	published, err = syncBoards(s, now.Add(time.Minute), board.write, read)
	if err != nil || len(published) != 1 {
		t.Fatalf("retry: %v %v", published, err)
	}
}

// A channel without a board is never touched: the board is opt-in.
func TestBoardsSyncLeavesChannelsWithoutABoard(t *testing.T) {
	s, c := testChannel(t)
	board := &fakeBoard{}
	published, err := syncBoards(s, time.Now(), board.write, func(Client) (bool, error) { return false, nil })
	if err != nil || len(published) != 0 || board.writes != 0 {
		t.Fatalf("%q: %v %v, %d write(s)", c.Name, published, err, board.writes)
	}
}
