package mobile

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport/bulletin"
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
