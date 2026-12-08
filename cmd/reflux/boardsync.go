package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
)

// The boards keep up with the channels by themselves (board.go): the app only
// learns a channel's documents, key and access state from the record there,
// so a record that stays at the first publish would leave a disconnected
// device in the dark for good. The bot leaves a new one when the record's
// content moved (a document changed, cups.online made new rooms, the channel
// was paused, its key rotated) and checks now and then that the boards still
// carry what it left, so a board emptied by hand heals.

const (
	// boardRefresh publishes again even when nothing changed, well inside the
	// record's 30-day TTL (boardRecordTTL).
	boardRefresh = 7 * 24 * time.Hour
	// boardVerifyEvery is how often the boards are read back to see that the
	// record is still there.
	boardVerifyEvery = 6 * time.Hour
)

// boardDigest is what the channel's record would say right now. It covers
// the documents with their priorities, the key, the context, the access state
// and the report board - everything the app acts on - so any change of them
// is a new record, while a restart of the server is not.
func boardDigest(c Client, secret string, now time.Time) (string, error) {
	payload, err := boardPayload(c, secret, now)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(payload)
	return hex.EncodeToString(sum[:]), nil
}

// boardRead reads one board's newest record of a channel, of at least the
// given version: the shape of bulletin.Whiteboard.Read, replaceable in tests.
type boardRead func(keys bulletin.Keys, hash string, minEpoch uint32, minSeq uint64) (*bulletin.Record, bool, error)

// whiteboardRead is the real board.
func whiteboardRead(keys bulletin.Keys, hash string, minEpoch uint32, minSeq uint64) (*bulletin.Record, bool, error) {
	rec, ok, err := (bulletin.Whiteboard{Hash: hash, Timeout: 30 * time.Second}).Read(keys, minEpoch, minSeq)
	return &rec, ok, err
}

// boardHasRecord reads the boards and says whether every one of them carries
// the channel's record.
func boardHasRecord(s Store, c Client) (bool, error) {
	return boardHasRecordWith(s, c, whiteboardRead)
}

// boardHasRecordWith is boardHasRecord over the given reader.
func boardHasRecordWith(s Store, c Client, read boardRead) (bool, error) {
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
		return false, fmt.Errorf("%s: no channel id", c.Name)
	}
	var id [16]byte
	copy(id[:], rawID)
	keys := bulletin.Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}
	for _, hash := range c.Boards {
		// Any record of this epoch counts: the version moves on its own too
		// (a new ConfigOffer for the node, offer.go), and a record one step
		// behind says the same thing - what the check is for is a board that
		// lost the record altogether.
		rec, ok, err := read(keys, hash, c.ConfigEpoch, 0)
		if err != nil {
			return false, err
		}
		if !ok || rec.Kind != bulletin.KindConfig || rec.Epoch != c.ConfigEpoch {
			return false, nil
		}
	}
	return true, nil
}

// syncBoards brings every channel's record in line with the store: it
// publishes when the content moved, when the record is old, or when a board
// no longer carries it. write and read are the network, and both are
// replaceable in tests. The names of the channels it published come back.
func syncBoards(s Store, now time.Time, write func(c Client, hash string, raw []byte) error, has func(c Client) (bool, error)) ([]string, error) {
	clients, err := s.List()
	if err != nil {
		return nil, err
	}
	return syncBoardsOf(s, clients, now, write, has)
}

// syncBoardsOf is syncBoards over the given clients.
func syncBoardsOf(s Store, clients []Client, now time.Time, write func(c Client, hash string, raw []byte) error, has func(c Client) (bool, error)) ([]string, error) {
	var published []string
	var firstErr error
	for _, c := range clients {
		if len(c.Boards) == 0 {
			continue
		}
		secret, err := s.Key(c.Name)
		if err != nil {
			log.Printf("boards: %s: %v", c.Name, err)
			continue
		}
		digest, err := boardDigest(c, secret, now)
		if err != nil {
			log.Printf("boards: %s: %v", c.Name, err)
			continue
		}
		old := now.Sub(c.ConfigPublished) >= boardRefresh
		if digest == c.ConfigDigest && !old {
			if now.Sub(c.ConfigChecked) < boardVerifyEvery {
				continue
			}
			ok, err := has(c)
			// Either way the check happened: a board that answered
			// nothing is not asked again before its turn.
			c.ConfigChecked = now
			if serr := s.Save(c); serr != nil {
				log.Printf("boards: %s: %v", c.Name, serr)
			}
			if err != nil {
				log.Printf("boards: %s: %v", c.Name, err)
				continue
			}
			if ok {
				continue
			}
			log.Printf("boards: %s: the boards lost the record, publishing again", c.Name)
		}
		if _, err := publishBoardWith(s, c, now, write); err != nil {
			// The record is as it was; the next round tries again.
			log.Printf("boards: %s: %v", c.Name, err)
			if firstErr == nil {
				firstErr = fmt.Errorf("%s: %w", c.Name, err)
			}
			continue
		}
		// The publish saved a bumped version; the digest belongs with it.
		if c, err = s.Get(c.Name); err != nil {
			log.Printf("boards: %s: %v", c.Name, err)
			continue
		}
		c.ConfigDigest, c.ConfigPublished, c.ConfigChecked = digest, now, now
		if err := s.Save(c); err != nil {
			log.Printf("boards: %s: %v", c.Name, err)
			continue
		}
		published = append(published, c.Name)
	}
	return published, firstErr
}

// boardsTick is the bot's minute side of the boards: it takes the store lock
// (skipping a busy minute) and brings the records up to date.
func (b *bot) boardsTick(now time.Time) {
	unlock, err := b.s.Lock(0)
	if err != nil {
		return
	}
	published, err := syncBoards(b.s, now,
		func(c Client, hash string, raw []byte) error { return writeBoardRecord(b.s, c, hash, raw) },
		func(c Client) (bool, error) { return boardHasRecord(b.s, c) })
	unlock()
	if err != nil && len(published) == 0 {
		log.Printf("bot: boards: %v", err)
	}
	if len(published) > 0 {
		log.Printf("bot: boards: published %s", strings.Join(published, ", "))
	}
}
