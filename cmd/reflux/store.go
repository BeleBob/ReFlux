package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Store is the reflux data directory:
//
//	clients/<name>/client.json  what the channel is (transport, document URL)
//	clients/<name>/key          the channel's encryption secret (0600)
//	clients/<name>/node.conf    the exit node's config, rendered from client.json
//	state/<name>/               the node's writable state (cookie store)
//	egress/                     the egress tunnels' configs (see the egress image)
//	mailru/                     the mail.ru account the nodes sign in with (mailrulogin.go)
//	revoked/<name>-<time>/      client.json of revoked channels, without the key
//	compose.yml                 rendered from all of the above
type Store struct {
	Root string
}

// Client is one channel: one client, one document, one key, one exit node.
type Client struct {
	Name      string    `json:"name"`
	Transport string    `json:"transport"`
	URL       string    `json:"url"`
	Created   time.Time `json:"created"`
	// Paused and Expires switch access off without revoking it: the node
	// is not run, while the key, the document and the state are kept.
	Paused  bool      `json:"paused,omitempty"`
	Expires time.Time `json:"expires,omitzero"`
	// Telegram is the account the client belongs to, when linked.
	Telegram *TGAccount `json:"telegram,omitempty"`
	// Backups are further documents of the channel, after Transport and
	// URL; Context is the encryption context once it is no longer URL
	// (docs.go).
	Backups []Doc  `json:"backups,omitempty"`
	Context string `json:"context,omitempty"`
	// Note says who or what the client is, for the owner.
	Note string `json:"note,omitempty"`
	// NoCups: the owner took the client's cups.online rooms away, and it
	// gets none until given them again (cups.go).
	NoCups bool `json:"no_cups,omitempty"`
	// Debug is the node's log level (`reflux debug`): 0 off, 1 the
	// carriers' per-lane figures, 2 every session and crypto step, 3 with
	// hexdumps. It belongs to the client so that it survives apply and
	// update, which rewrite node.conf.
	Debug int `json:"debug,omitempty"`
	// TelemostVP8Mode is the node Telemost publisher's framing
	// (`reflux telemost vp8`): "" (role default: exit sends keyframes),
	// "kf" or "frame". It is rendered into the node's environment
	// (TELEMOST_VP8_MODE) so it survives apply and update.
	TelemostVP8Mode string `json:"telemost_vp8_mode,omitempty"`
	// ConfigEpoch and ConfigSeq are the version of the client's config
	// offer (offer.go): seq grows with the content and epoch with a restore
	// of the data directory, so neither a clock set back nor an older
	// backup can leave a client with a version it will not go above.
	// Clients added before the pair have both zero.
	ConfigEpoch uint32 `json:"config_epoch"`
	ConfigSeq   uint64 `json:"config_seq"`
	// ChannelID names the channel in its board records (board.go): part of
	// the AEAD and of the server's signature, so a record cannot be moved to
	// another client's board, and made once for the client.
	ChannelID string `json:"channel_id,omitempty"`
	// Boards are the whiteboards (their hashes) the channel's record is left
	// on: places the app can read without a Session.
	Boards []string `json:"boards,omitempty"`
	// BoardUp is the board the device writes its reports to (a second
	// whiteboard): the app's help reaches the server without a Session.
	BoardUp string `json:"board_up,omitempty"`
	// ConfigDigest, ConfigPublished and ConfigChecked follow the record on
	// the boards (boardsync.go): what the record says, when it was left
	// there, and when the boards were last seen carrying it. The bot leaves
	// a new record only when the digest moves (documents, key, access state)
	// or the boards lost the one they had.
	ConfigDigest    string    `json:"config_digest,omitempty"`
	ConfigPublished time.Time `json:"config_published,omitzero"`
	ConfigChecked   time.Time `json:"config_checked,omitzero"`
	// ReportHash, ReportAt and ReportChecked follow the newest report on the
	// device's up board (boardup.go): what it said, when it was left, and when
	// the board was last read. The bot tells the owner once per new report.
	ReportHash    string    `json:"report_hash,omitempty"`
	ReportAt      time.Time `json:"report_at,omitzero"`
	ReportChecked time.Time `json:"report_checked,omitzero"`
}

// TGAccount is a Telegram account a client is linked to.
type TGAccount struct {
	ID       int64  `json:"id"`
	Username string `json:"username,omitempty"`
	Name     string `json:"name,omitempty"`
}

// String is how the account reads: its name and @username.
func (a TGAccount) String() string {
	switch {
	case a.Name != "" && a.Username != "":
		return a.Name + " (@" + a.Username + ")"
	case a.Username != "":
		return "@" + a.Username
	case a.Name != "":
		return a.Name
	}
	return fmt.Sprint(a.ID)
}

// Transports a channel can use. vyandex needs a Yandex login (a cookies
// file) and cupsonline creates its rooms at start: both need more than a
// URL, so they are left out for now. telemost meetings, vkteams and jitsi
// rooms join anonymously once created (`reflux telemost create`, `reflux
// vkteams create`, `reflux jitsi create`). vkteams and jitsi are listed for
// the room commands and links, but their carriers may be absent from a
// build: checkDoc refuses such a room for a client until the carrier is in
// the build (vkteamsCarrierReady, jitsiCarrierReady).
var transports = map[string]bool{"mailru": true, "yandex": true, "boards": true, "telemost": true, "vkteams": true, "jitsi": true}

var nameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$`)

func validName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("bad client name %q: use 1-32 lowercase letters, digits and dashes", name)
	}
	return nil
}

// validURL rejects what the core's .conf parser would cut or misread: it
// treats '#' and ';' as the start of a comment and a line break as the end
// of the value, so such a URL would silently change (or add a key).
func validURL(u string) error {
	if u == "" {
		return errors.New("empty document URL")
	}
	if strings.ContainsAny(u, "#; \t\r\n") {
		return fmt.Errorf("document URL must not contain '#', ';' or whitespace: %q", u)
	}
	for _, r := range u {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("document URL contains a control character: %q", u)
		}
	}
	return nil
}

func (s Store) clientDir(name string) string { return filepath.Join(s.Root, "clients", name) }
func (s Store) stateDir(name string) string  { return filepath.Join(s.Root, "state", name) }
func (s Store) keyPath(name string) string   { return filepath.Join(s.clientDir(name), "key") }

// Init creates the data directory layout. It is safe to run again.
func (s Store) Init() error {
	dirs := []string{s.Root}
	for _, d := range []string{"clients", "state", "egress", "revoked", mailruDirName} {
		dirs = append(dirs, filepath.Join(s.Root, d))
	}
	for _, p := range dirs {
		if err := os.MkdirAll(p, 0o700); err != nil {
			return err
		}
		if err := os.Chmod(p, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// Add creates a channel with a fresh key and returns it.
func (s Store) Add(name, transport, url string) (Client, error) {
	if err := validName(name); err != nil {
		return Client{}, err
	}
	if !transports[transport] {
		return Client{}, fmt.Errorf("unsupported transport %q (supported: %s)", transport, strings.Join(supportedTransports(), ", "))
	}
	if d, err := normalizeDoc(Doc{Transport: transport, URL: url}); err != nil {
		return Client{}, err
	} else {
		url = d.URL
	}
	if err := s.checkDoc(Doc{Transport: transport, URL: url}); err != nil {
		return Client{}, err
	}
	if err := s.Init(); err != nil {
		return Client{}, err
	}
	dir := s.clientDir(name)
	// Mkdir, not MkdirAll: an existing channel must never be overwritten.
	if err := os.Mkdir(dir, 0o700); err != nil {
		if errors.Is(err, os.ErrExist) {
			return Client{}, fmt.Errorf("client %q already exists", name)
		}
		return Client{}, err
	}
	c := Client{Name: name, Transport: transport, URL: url, Created: time.Now().UTC().Truncate(time.Second)}
	key, err := newKey()
	if err != nil {
		os.RemoveAll(dir)
		return Client{}, err
	}
	if err := s.write(c, key); err != nil {
		os.RemoveAll(dir)
		return Client{}, err
	}
	if err := os.MkdirAll(s.stateDir(name), 0o700); err != nil {
		return Client{}, err
	}
	return c, nil
}

// newKey returns a channel secret: 32 random bytes as 64 hex characters,
// the same form the node wizard's node-install.sh expects.
func newKey() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (s Store) write(c Client, key string) error {
	meta, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	dir := s.clientDir(c.Name)
	files := map[string][]byte{
		"client.json": append(meta, '\n'),
		"key":         []byte(key),
		"node.conf":   []byte(nodeConf(c)),
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

// SyncConf rewrites c's node.conf when it differs from what this reflux
// renders, as after an update that adds a setting. A running node read its
// config at start: apply recreates the nodes whose config is newer.
func (s Store) SyncConf(c Client) error {
	if len(usableDocs(c)) == 0 {
		return errNoUsableDocs(c)
	}
	path := filepath.Join(s.clientDir(c.Name), "node.conf")
	want := []byte(nodeConf(c))
	have, err := os.ReadFile(path)
	if err == nil && bytes.Equal(have, want) {
		return nil
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, want, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// Save rewrites an existing channel's client.json; the key stays.
func (s Store) Save(c Client) error {
	if _, err := s.Get(c.Name); err != nil {
		return err
	}
	meta, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.clientDir(c.Name), "client.json")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(meta, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// errBusy: another reflux command holds the data directory.
var errBusy = errors.New("another reflux command is changing the clients; try again in a moment")

// Lock serializes the commands that change the data directory or the
// containers: the CLI, heal from cron and the bot may run at once.
func (s Store) Lock(wait time.Duration) (func(), error) {
	if err := os.MkdirAll(s.Root, 0o700); err != nil {
		return nil, err
	}
	return lockFile(filepath.Join(s.Root, ".lock"), wait)
}

// Get reads one channel.
func (s Store) Get(name string) (Client, error) {
	if err := validName(name); err != nil {
		return Client{}, err
	}
	b, err := os.ReadFile(filepath.Join(s.clientDir(name), "client.json"))
	if errors.Is(err, os.ErrNotExist) {
		return Client{}, fmt.Errorf("no client %q", name)
	}
	if err != nil {
		return Client{}, err
	}
	var c Client
	if err := json.Unmarshal(b, &c); err != nil {
		return Client{}, fmt.Errorf("client %q: %w", name, err)
	}
	return c, nil
}

// Key reads a channel's secret.
func (s Store) Key(name string) (string, error) {
	b, err := os.ReadFile(s.keyPath(name))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

// List returns every channel, sorted by name.
func (s Store) List() ([]Client, error) {
	entries, err := os.ReadDir(filepath.Join(s.Root, "clients"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Client
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c, err := s.Get(e.Name())
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// Rename gives a channel a new name: its directories move, and its key,
// document and state stay. The caller stops the old node first.
func (s Store) Rename(old, name string) (Client, error) {
	c, err := s.Get(old)
	if err != nil {
		return Client{}, err
	}
	if err := validName(name); err != nil {
		return Client{}, err
	}
	if _, err := os.Stat(s.clientDir(name)); err == nil {
		return Client{}, fmt.Errorf("client %q already exists", name)
	}
	if err := os.Rename(s.clientDir(old), s.clientDir(name)); err != nil {
		return Client{}, err
	}
	if err := os.Rename(s.stateDir(old), s.stateDir(name)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return Client{}, err
	}
	c.Name = name
	return c, s.Save(c)
}

// Revoke deletes a channel's key, config and state and keeps its
// client.json under revoked/ as a record; its documents go back to the
// pool after a quarantine (docstate.go). The caller stops the node first.
func (s Store) Revoke(name string, now time.Time) (string, error) {
	c, err := s.Get(name)
	if err != nil {
		return "", err
	}
	dir := s.clientDir(name)
	for _, f := range []string{"key", "node.conf"} {
		if err := os.Remove(filepath.Join(dir, f)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	}
	if err := os.RemoveAll(s.stateDir(name)); err != nil {
		return "", err
	}
	dst := filepath.Join(s.Root, "revoked", name+"-"+now.UTC().Format("20060102-150405"))
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return "", err
	}
	if err := os.Rename(dir, dst); err != nil {
		return "", err
	}
	if err := s.quarantine(c.Docs(), name, now); err != nil {
		return dst, fmt.Errorf("revoked, but its documents did not go back to the pool: %w", err)
	}
	return dst, nil
}

func supportedTransports() []string {
	var out []string
	for t := range transports {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}
