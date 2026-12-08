package mobile

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
	"github.com/p1neappleXpress/OpenFlux/transport/yandex"
)

// The channel's board record, read from the app without a Session: when the
// tunnel is down, this is how the app learns that its documents moved, that
// the access ended, or that the server rotated the key
// (docs/reflux/BULLETIN.md).
//
// The app calls CheckBoard while it cannot connect; a record newer than the
// one it holds is applied like a ConfigOffer and the connection is tried
// again.

// CheckBoard reads the newest record on board that opens with one of the
// secrets and is above (minEpoch, minSeq). The result is JSON:
//
//	{"payload":{...},"epoch":1,"seq":7}
//
// or "" when the board holds nothing for this channel. The payload is the
// channel's config (transports, context, key, access).
func CheckBoard(board, channelIDHex, publicKeyB64, secretsJSON string, minEpoch int, minSeq int64, timeoutSeconds int) (string, error) {
	id, err := hex.DecodeString(channelIDHex)
	if err != nil || len(id) != 16 {
		return "", fmt.Errorf("boards: the channel id is not 16 bytes of hex")
	}
	var keys [16]byte
	copy(keys[:], id)
	pub, err := share.DecodePublicKey(publicKeyB64)
	if err != nil {
		return "", err
	}
	var secrets []string
	if err := json.Unmarshal([]byte(secretsJSON), &secrets); err != nil {
		return "", fmt.Errorf("boards: secrets: %w", err)
	}
	if minEpoch < 0 || minSeq < 0 {
		return "", fmt.Errorf("boards: a version cannot be negative")
	}
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	rec, ok, err := bulletin.Whiteboard{Hash: board, Timeout: timeout}.Read(
		bulletin.Keys{ChannelID: keys, Secrets: secrets, ServerPub: pub},
		uint32(minEpoch), uint64(minSeq))
	if err != nil {
		return "", err
	}
	if !ok {
		return "", nil
	}
	out, err := json.Marshal(map[string]any{
		"payload": json.RawMessage(rec.Payload),
		"epoch":   rec.Epoch,
		"seq":     rec.Seq,
	})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// SendBoardReport leaves a report on the channel's up board: the app's way
// to reach the server when the tunnel cannot carry its log. The report is a
// record of its own kind (no server signature), encrypted with a key derived
// for the client-to-server direction, so it can never pass for a config.
func SendBoardReport(board, channelIDHex, secretsJSON, kind, note string, epoch int, seq int64, timeoutSeconds int) (string, error) {
	id, err := channelID(channelIDHex)
	if err != nil {
		return "", err
	}
	secrets, err := parseSecrets(secretsJSON)
	if err != nil {
		return "", err
	}
	if kind == "" || note == "" {
		return "", fmt.Errorf("boards: a report needs a kind and a note")
	}
	if epoch < 0 || seq < 0 {
		return "", fmt.Errorf("boards: a version cannot be negative")
	}
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	raw, err := bulletin.Seal(bulletin.Header{
		Kind:     bulletin.KindClientReport,
		Epoch:    uint32(epoch),
		Seq:      uint64(seq),
		IssuedAt: time.Now().Unix(),
		TTL:      7 * 24 * time.Hour,
	}, []byte(note), bulletin.SealKeys{ChannelID: id, Secret: secrets[0]})
	if err != nil {
		return "", err
	}
	w, err := yandex.OpenBoardWriter(board, timeout)
	if err != nil {
		return "", err
	}
	defer w.Close()
	// Old reports of this channel go: the board keeps one, and the reader
	// always finds the newest.
	if _, err := w.Prune(func(value []byte) bool {
		rec, err := bulletin.Open(value, bulletin.Keys{ChannelID: id, Secrets: secrets}, 0, 0, time.Now())
		return err == nil && rec.Kind == bulletin.KindClientReport
	}); err != nil {
		return "", err
	}
	return w.Write(raw, timeout)
}

// ReadBoardReport returns the newest report on the board as JSON:
// {"kind":...,"at":...,"epoch":N,"seq":M,"note":...}, or "" when there is
// none. The server side uses it (reflux board report).
func ReadBoardReport(board, channelIDHex, secretsJSON string, timeoutSeconds int) (string, error) {
	id, err := channelID(channelIDHex)
	if err != nil {
		return "", err
	}
	secrets, err := parseSecrets(secretsJSON)
	if err != nil {
		return "", err
	}
	timeout := time.Duration(timeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	objects, err := yandex.ReadBoardObjects(board, timeout)
	if err != nil {
		return "", err
	}
	keys := bulletin.Keys{ChannelID: id, Secrets: secrets}
	var newest *bulletin.Record
	for _, object := range objects {
		rec, err := bulletin.Open(object, keys, 0, 0, time.Now())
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
		return "", nil
	}
	out, err := json.Marshal(map[string]any{
		"kind":  "report",
		"at":    newest.IssuedAt,
		"epoch": newest.Epoch,
		"seq":   newest.Seq,
		"note":  string(newest.Payload),
	})
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// channelID and parseSecrets are shared by the calls above.
func channelID(hexID string) ([16]byte, error) {
	var id [16]byte
	raw, err := hex.DecodeString(hexID)
	if err != nil || len(raw) != 16 {
		return id, fmt.Errorf("boards: the channel id is not 16 bytes of hex")
	}
	copy(id[:], raw)
	return id, nil
}

func parseSecrets(secretsJSON string) ([]string, error) {
	var secrets []string
	if err := json.Unmarshal([]byte(secretsJSON), &secrets); err != nil {
		return nil, fmt.Errorf("boards: secrets: %w", err)
	}
	if len(secrets) == 0 {
		return nil, fmt.Errorf("boards: no secret")
	}
	return secrets, nil
}

// MakeInviteLink builds the link that gives a new device its channel: the
// board's hash, the channel's id and the server's public key (share.Invite).
func MakeInviteLink(board, channelIDHex, publicKeyB64, name string) (string, error) {
	return share.MakeInviteLink(share.Invite{V: 1, Board: board, Channel: channelIDHex, Public: publicKeyB64, Name: name})
}

// ParseInviteLink reads a reflux://inv1/ link and returns share.Invite as
// JSON for the app to keep in a profile.
func ParseInviteLink(link string) (string, error) {
	inv, err := share.ParseInviteLink(link)
	if err != nil {
		return "", err
	}
	out, err := json.Marshal(inv)
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// IsInviteLink tells an invite from a share link, for the scanner.
func IsInviteLink(link string) bool { return share.IsInviteLink(link) }
