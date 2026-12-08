package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
	"github.com/p1neappleXpress/OpenFlux/transport/yandex"
)

// The board: a place outside the Session where the app can read its channel
// without connecting - documents change, a node restarts, and the app has no
// way to learn it (docs/reflux/BULLETIN.md).
//
// One record per channel is kept: the exit's config encrypted with the
// channel's secret and signed with the server's key. The app opens it with
// the secret it already has, so a leaked channel key cannot forge a config,
// and a record from an older version is refused by its (epoch, seq) pair.

const boardRecordTTL = 30 * 24 * time.Hour

// boardConfig is what a record carries: the same fields the app's profile
// needs, in the shape share.Config already uses.
type boardConfig struct {
	V          int              `json:"v"`
	Name       string           `json:"name"`
	Context    string           `json:"context"`
	Transports []boardTransport `json:"transports"`
	Key        boardKey         `json:"key"`
	Access     boardAccess      `json:"access"`
	// BoardUp is the board this device writes its reports to.
	BoardUp string `json:"board_up,omitempty"`
}

type boardTransport struct {
	Type     string `json:"type"`
	URL      string `json:"url"`
	Priority int    `json:"priority"`
}

type boardKey struct {
	Secret string `json:"secret"`
}

type boardAccess struct {
	State     string `json:"state"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
}

// payload is the channel as the app needs it.
func boardPayload(c Client, secret string, now time.Time) ([]byte, error) {
	docs := c.Docs()
	cfg := boardConfig{
		V:       1,
		Name:    c.Name,
		Context: c.context(),
		Key:     boardKey{Secret: secret},
		BoardUp: c.BoardUp,
	}
	for i, doc := range docs {
		cfg.Transports = append(cfg.Transports, boardTransport{Type: doc.Transport, URL: doc.URL, Priority: docPriority(docs, i)})
	}
	switch {
	case c.Paused:
		cfg.Access.State = "paused"
	case !c.Active(now):
		cfg.Access.State = "expired"
	default:
		cfg.Access.State = "active"
	}
	if !c.Expires.IsZero() {
		cfg.Access.ExpiresAt = c.Expires.Unix()
	}
	return json.Marshal(cfg)
}

// ensureChannelID gives the client its channel id once and saves it.
func ensureChannelID(s Store, c Client) (Client, [16]byte, error) {
	var id [16]byte
	if c.ChannelID != "" {
		raw, err := hex.DecodeString(c.ChannelID)
		if err != nil || len(raw) != len(id) {
			return c, id, fmt.Errorf("%s: channel_id %q is not 16 bytes of hex", c.Name, c.ChannelID)
		}
		copy(id[:], raw)
		return c, id, nil
	}
	if _, err := rand.Read(id[:]); err != nil {
		return c, id, err
	}
	c.ChannelID = hex.EncodeToString(id[:])
	if err := s.Save(c); err != nil {
		return c, id, err
	}
	return c, id, nil
}

// publishBoard leaves the channel's record on every board it has. A client
// with no board is left alone: the board is opt-in, and the Session's
// ConfigOffer keeps working without it.
func publishBoard(s Store, c Client, now time.Time) (int, error) {
	return publishBoardWith(s, c, now, func(c Client, hash string, raw []byte) error {
		return writeBoardRecord(s, c, hash, raw)
	})
}

// writeBoardRecord puts one sealed record on one board, after dropping the
// channel's older config record there: one record per channel keeps the board
// small and the reader unambiguous. The client must have a channel id.
func writeBoardRecord(s Store, c Client, hash string, raw []byte) error {
	secret, err := s.Key(c.Name)
	if err != nil {
		return err
	}
	pub, err := s.SigningPublicKey()
	if err != nil {
		return err
	}
	rawID, err := hex.DecodeString(c.ChannelID)
	if err != nil || len(rawID) != 16 {
		return fmt.Errorf("%s: no channel id", c.Name)
	}
	var id [16]byte
	copy(id[:], rawID)
	w, err := yandex.OpenBoardWriter(hash, 30*time.Second)
	if err != nil {
		return err
	}
	defer w.Close()
	if _, err := w.Prune(func(value []byte) bool {
		if !bytes.HasPrefix(value, []byte(bulletin.Magic)) {
			return false
		}
		rec, err := bulletin.Open(value, bulletin.Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 0, 0, time.Now())
		if err != nil || rec.Kind != bulletin.KindConfig {
			return false
		}
		return rec.Epoch < c.ConfigEpoch || (rec.Epoch == c.ConfigEpoch && rec.Seq < c.ConfigSeq)
	}); err != nil {
		return err
	}
	_, err = w.Write(raw, 30*time.Second)
	return err
}

func publishBoardWith(s Store, c Client, now time.Time, write func(c Client, hash string, raw []byte) error) (int, error) {
	if len(c.Boards) == 0 {
		return 0, nil
	}
	secret, err := s.Key(c.Name)
	if err != nil {
		return 0, err
	}
	sign, err := s.SigningKey()
	if err != nil {
		return 0, err
	}
	c, id, err := ensureChannelID(s, c)
	if err != nil {
		return 0, err
	}
	// Every publish is a new version: a reader keeps the highest (epoch, seq)
	// it saw, and a record with the same number as before would be refused as
	// stale. A client made before the pair existed starts at (1, 1).
	if c.ConfigEpoch == 0 {
		c.ConfigEpoch, c.ConfigSeq = 1, 1
	} else {
		c.ConfigSeq++
	}
	if err := s.Save(c); err != nil {
		return 0, err
	}
	payload, err := boardPayload(c, secret, now)
	if err != nil {
		return 0, err
	}
	raw, err := bulletin.Seal(bulletin.Header{
		Kind:     bulletin.KindConfig,
		Epoch:    c.ConfigEpoch,
		Seq:      c.ConfigSeq,
		IssuedAt: now.Unix(),
		TTL:      boardRecordTTL,
	}, payload, bulletin.SealKeys{ChannelID: id, Secret: secret, Sign: sign})
	if err != nil {
		return 0, err
	}
	done := 0
	for _, hash := range c.Boards {
		if err := write(c, hash, raw); err != nil {
			return done, fmt.Errorf("board %s: %w", shortHash(hash), err)
		}
		done++
	}
	return done, nil
}

// printBoardReport shows the newest report the device left on its up board:
// what the app says when the tunnel cannot carry its log.
func printBoardReport(s Store, c Client, stdout io.Writer) error {
	secret, err := s.Key(c.Name)
	if err != nil {
		return err
	}
	rawID, err := hex.DecodeString(c.ChannelID)
	if err != nil || len(rawID) != 16 {
		return fmt.Errorf("%s: no channel id", c.Name)
	}
	var id [16]byte
	copy(id[:], rawID)
	objects, err := bulletin.Whiteboard{Hash: c.BoardUp, Timeout: 30 * time.Second}.ReadObjects()
	if err != nil {
		return err
	}
	var newest *bulletin.Record
	for _, object := range objects {
		rec, err := bulletin.Open(object, bulletin.Keys{ChannelID: id, Secrets: []string{secret}}, 0, 0, time.Now())
		if err != nil || rec.Kind != bulletin.KindClientReport {
			continue
		}
		if newest == nil || rec.Epoch > newest.Epoch ||
			(rec.Epoch == newest.Epoch && rec.Seq > newest.Seq) {
			r := rec
			newest = &r
		}
	}
	if newest == nil {
		fmt.Fprintf(stdout, "%s: no report on board %s\n", c.Name, shortHash(c.BoardUp))
		return nil
	}
	fmt.Fprintf(stdout, "%s: report of %s, version (epoch %d, seq %d)\n",
		c.Name, time.Unix(newest.IssuedAt, 0).Format("2006-01-02 15:04:05"), newest.Epoch, newest.Seq)
	fmt.Fprintln(stdout, string(newest.Payload))
	return nil
}

// inviteLink is the channel's invite: the CLI prints it, the bot sends it.
// It carries the board, the channel, the server's key and the channel secret,
// which is what makes a new device able to read the record at all.
func inviteLink(s Store, c Client) (string, error) {
	if len(c.Boards) == 0 {
		return "", fmt.Errorf("%s has no board: add one with reflux board add %s <hash>", c.Name, c.Name)
	}
	pub, err := s.SigningPublicKey()
	if err != nil {
		return "", err
	}
	c, _, err = ensureChannelID(s, c)
	if err != nil {
		return "", err
	}
	secret, err := s.Key(c.Name)
	if err != nil {
		return "", err
	}
	return share.MakeInviteLink(share.Invite{
		V:       1,
		Board:   c.Boards[0],
		Channel: c.ChannelID,
		Public:  base64.StdEncoding.EncodeToString(pub),
		Name:    c.Name,
		Secret:  secret,
		Up:      c.BoardUp,
	})
}

func shortHash(hash string) string {
	if len(hash) <= 8 {
		return hash
	}
	return hash[:8]
}

// cmdBoard is `reflux board`: which boards a channel has, attach one, detach
// it, and publish the record now.
func cmdBoard(s Store, args []string, stdout io.Writer) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: reflux board show <name> | add <name> <hash> | remove <name> <hash> | up <name> <hash> | check <name> | report <name> | invite <name> | publish <name> | sync [<name>]")
	}
	switch args[0] {
	case "show":
		if len(args) < 2 {
			return fmt.Errorf("usage: reflux board show <name>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		if c.ChannelID == "" {
			fmt.Fprintf(stdout, "%s: no channel id yet (reflux board publish %s makes one)\n", c.Name, c.Name)
		} else {
			fmt.Fprintf(stdout, "%s: channel %s, version (epoch %d, seq %d)\n", c.Name, c.ChannelID, c.ConfigEpoch, c.ConfigSeq)
		}
		if len(c.Boards) == 0 {
			fmt.Fprintln(stdout, "  boards: none")
			return nil
		}
		for _, hash := range c.Boards {
			fmt.Fprintf(stdout, "  board %s\n", hash)
		}
		return nil
	case "add":
		if len(args) < 3 {
			return fmt.Errorf("usage: reflux board add <name> <hash>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		hash := strings.TrimSpace(args[2])
		if !validBoardHash(hash) {
			return fmt.Errorf("%q is not a board hash (32 hex characters, the ?hash= of a board's link)", hash)
		}
		for _, have := range c.Boards {
			if have == hash {
				fmt.Fprintf(stdout, "%s already has board %s\n", c.Name, hash)
				return nil
			}
		}
		c.Boards = append(c.Boards, hash)
		if err := s.Save(c); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: board %s added; reflux board publish %s leaves the record there now\n", c.Name, hash, c.Name)
		return nil
	case "remove":
		if len(args) < 3 {
			return fmt.Errorf("usage: reflux board remove <name> <hash>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		var kept []string
		for _, have := range c.Boards {
			if have != strings.TrimSpace(args[2]) {
				kept = append(kept, have)
			}
		}
		if len(kept) == len(c.Boards) {
			return fmt.Errorf("%s has no board %s", c.Name, args[2])
		}
		c.Boards = kept
		if err := s.Save(c); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: board removed\n", c.Name)
		return nil
	case "up":
		if len(args) < 3 {
			return fmt.Errorf("usage: reflux board up <name> <hash>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		hash := strings.TrimSpace(args[2])
		if hash == "" {
			c.BoardUp = ""
			if err := s.Save(c); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "%s: the report board is off\n", c.Name)
			return nil
		}
		if !validBoardHash(hash) {
			return fmt.Errorf("%q is not a board hash (32 hex characters, the ?hash= of a board's link)", hash)
		}
		c.BoardUp = hash
		if err := s.Save(c); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: reports go to board %s\n", c.Name, hash)
		return nil
	case "check":
		if len(args) < 2 {
			return fmt.Errorf("usage: reflux board check <name>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		if len(c.Boards) == 0 {
			return fmt.Errorf("%s has no board", c.Name)
		}
		secret, err := s.Key(c.Name)
		if err != nil {
			return err
		}
		pub, err := s.SigningPublicKey()
		if err != nil {
			return err
		}
		rawID, err := hex.DecodeString(c.ChannelID)
		if err != nil || len(rawID) != 16 {
			return fmt.Errorf("%s: no channel id", c.Name)
		}
		var id [16]byte
		copy(id[:], rawID)
		for _, hash := range c.Boards {
			rec, ok, err := (bulletin.Whiteboard{Hash: hash, Timeout: 30 * time.Second}).Read(
				bulletin.Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 0, 0)
			if err != nil {
				fmt.Fprintf(stdout, "%s: board %s: %v\n", c.Name, shortHash(hash), err)
				continue
			}
			if !ok {
				fmt.Fprintf(stdout, "%s: board %s: no record for this channel\n", c.Name, shortHash(hash))
				continue
			}
			var cfg boardConfig
			if err := json.Unmarshal(rec.Payload, &cfg); err != nil {
				fmt.Fprintf(stdout, "%s: board %s: record of %s, payload unreadable: %v\n", c.Name, shortHash(hash), rec.Kind, err)
				continue
			}
			fmt.Fprintf(stdout, "%s: board %s: record of %s, version (epoch %d, seq %d), %d transport(s), access %s, up board %s\n",
				c.Name, shortHash(hash), rec.Kind, rec.Epoch, rec.Seq, len(cfg.Transports), cfg.Access.State, shortHash(cfg.BoardUp))
		}
		return nil
	case "report":
		if len(args) < 2 {
			return fmt.Errorf("usage: reflux board report <name>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		if c.BoardUp == "" {
			return fmt.Errorf("%s has no report board: reflux board up %s <hash>", c.Name, c.Name)
		}
		return printBoardReport(s, c, stdout)
	case "invite":
		if len(args) < 2 {
			return fmt.Errorf("usage: reflux board invite <name>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		if len(c.Boards) == 0 {
			return fmt.Errorf("%s has no board: add one with reflux board add %s <hash>", c.Name, c.Name)
		}
		link, err := inviteLink(s, c)
		if err != nil {
			return err
		}
		if len(args) > 3 && args[2] == "--png" {
			png, err := share.PNG(link, 640)
			if err != nil {
				return err
			}
			if err := os.WriteFile(args[3], png, 0o600); err != nil {
				return err
			}
			fmt.Fprintf(stdout, "%s: the invite is in %s (scan it or pick it as a photo)\n", c.Name, args[3])
			return nil
		}
		fmt.Fprintln(stdout, link)
		return nil
	case "publish":
		if len(args) < 2 {
			return fmt.Errorf("usage: reflux board publish <name>")
		}
		c, err := s.Get(args[1])
		if err != nil {
			return err
		}
		if len(c.Boards) == 0 {
			return fmt.Errorf("%s has no board: add one with reflux board add %s <hash>", c.Name, c.Name)
		}
		n, err := publishBoard(s, c, time.Now())
		if err != nil {
			return err
		}
		published, err := s.Get(c.Name)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "%s: the record is on %d board(s), version (epoch %d, seq %d)\n",
			published.Name, n, published.ConfigEpoch, published.ConfigSeq)
		return nil
	case "sync":
		// The bot does this every minute (boardsync.go); one name is handy
		// for a first publish or after an edit by hand.
		now := time.Now()
		write := func(c Client, hash string, raw []byte) error { return writeBoardRecord(s, c, hash, raw) }
		has := func(c Client) (bool, error) { return boardHasRecord(s, c) }
		if len(args) > 1 {
			c, err := s.Get(args[1])
			if err != nil {
				return err
			}
			if len(c.Boards) == 0 {
				return fmt.Errorf("%s has no board: add one with reflux board add %s <hash>", c.Name, c.Name)
			}
			published, err := syncBoardsOf(s, []Client{c}, now, write, has)
			if err != nil {
				return err
			}
			if len(published) == 0 {
				fmt.Fprintf(stdout, "%s: the boards carry the record as it is\n", c.Name)
				return nil
			}
			c, err = s.Get(c.Name)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "%s: the record is updated on the boards, version (epoch %d, seq %d)\n", c.Name, c.ConfigEpoch, c.ConfigSeq)
			return nil
		}
		published, err := syncBoards(s, now, write, has)
		if err != nil {
			return err
		}
		if len(published) == 0 {
			fmt.Fprintln(stdout, "every board carries its channel's record as it is")
			return nil
		}
		for _, name := range published {
			if c, err := s.Get(name); err == nil {
				fmt.Fprintf(stdout, "%s: updated, version (epoch %d, seq %d)\n", name, c.ConfigEpoch, c.ConfigSeq)
			}
		}
		return nil
	default:
		return fmt.Errorf("unknown board command %q: show, add, remove, up, check, report, invite, publish or sync", args[0])
	}
}

func validBoardHash(hash string) bool {
	if len(hash) != 32 {
		return false
	}
	_, err := hex.DecodeString(hash)
	return err == nil
}
