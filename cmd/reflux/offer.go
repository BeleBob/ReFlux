package main

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Each node tells its client the client's current link (the core's
// ConfigOffer, --config-offer-file): reflux keeps clients/<name>/offer with
// the link and a version that grows whenever the link changes, so an app
// reached over a document that still works picks up the channel's new
// documents on its own. The file holds the key, like the link: 0600.

const offerFile = "offer"

type offer struct {
	Link    string `json:"link"`
	Version int64  `json:"version"`
}

// offerVersion is the client's pair as the one number control.ConfigOffer
// carries: the epoch in the high 32 bits, the seq in the low ones. The
// epoch starts at 1, so the number is above the unix seconds it used to be
// and a client that saw one of those takes the pair as newer.
func (c Client) offerVersion() int64 { return int64(uint64(c.ConfigEpoch)<<32 | c.ConfigSeq) }

func (s Store) offerPath(name string) string { return filepath.Join(s.clientDir(name), offerFile) }

// writeOffer brings c's offer up to date; the version moves only with the
// link. It is the client's (epoch, seq) pair, not the clock: a clock set
// back, and an offer file put back by a restore, must not hand a client a
// version below the one it has (Client.ConfigEpoch, Client.ConfigSeq). The
// clock argument stays for the callers and decides nothing.
func (s Store) writeOffer(c Client, now time.Time) error {
	key, err := s.Key(c.Name)
	if err != nil {
		return err
	}
	link, err := shownLink(c, key)
	if err != nil {
		return err
	}
	var old offer
	b, err := os.ReadFile(s.offerPath(c.Name))
	switch {
	case err == nil:
		json.Unmarshal(b, &old)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}
	// The pair is the client's record, not the caller's copy: a Client
	// read before the last write must not take the offer back to it.
	if stored, err := s.Get(c.Name); err == nil {
		c.ConfigEpoch, c.ConfigSeq = stored.ConfigEpoch, stored.ConfigSeq
	}
	// A client.json from before the pair has no epoch: the first epoch
	// takes the version the offer file already has as its seq, so the
	// number continues from where the client is instead of going back.
	dirty := c.ConfigEpoch == 0
	if dirty {
		c.ConfigEpoch = 1
		c.ConfigSeq = 1
		if old.Version > 0 {
			c.ConfigSeq = uint64(old.Version)
		}
	}
	if c.ConfigSeq == 0 {
		c.ConfigSeq = 1
		dirty = true
	}
	// A link the client has not been given yet steps the seq; the first
	// offer is seq 1, not a change from nothing.
	if old.Link != "" && old.Link != link {
		c.ConfigSeq++
		dirty = true
	}
	if !dirty && c.offerVersion() == old.Version {
		return nil
	}
	// client.json first: when the offer file is lost or put back, the pair
	// it is rebuilt from is still the one this client has.
	if dirty {
		if err := s.Save(c); err != nil {
			return err
		}
	}
	return writeJSON(s.offerPath(c.Name), offer{Link: link, Version: c.offerVersion()})
}
