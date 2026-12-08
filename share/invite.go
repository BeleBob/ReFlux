package share

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// An invite: a one-time link that gives a new device its channel without a
// messenger and without asking the owner for a document link. It carries only
// what a reader needs to find the channel's record on a board - the board's
// hash, the channel's id and the server's public key. The record itself holds
// the transport list and the encryption secret, encrypted with that secret, so
// a link that leaks to someone who cannot read the board gives nothing.
//
// The link is `reflux://inv1/<base64url(json)>`; the JSON is short enough for
// a QR code (about 140 characters).
const inviteScheme = "reflux://inv1/"

// Invite is the payload of an invite link.
type Invite struct {
	V       int    `json:"v"`
	Board   string `json:"h"`           // the whiteboard hash
	Channel string `json:"c"`           // the channel id, 32 hex characters
	Public  string `json:"p"`           // the server's ed25519 public key, base64
	Name    string `json:"n,omitempty"` // a suggested profile name
	// Secret is the channel's encryption secret: the link is the access, as
	// the share link is today, and the board is what lets the server move the
	// documents or rotate the key afterwards. Without it a new device could
	// not read the channel's record at all.
	Secret string `json:"s"`
	// Up is the board the device writes its reports to (a second whiteboard):
	// help and state reach the server without the tunnel.
	Up string `json:"u,omitempty"`
}

var (
	ErrInviteFormat  = errors.New("invite: not a reflux://inv1/ link")
	ErrInviteVersion = errors.New("invite: made by a newer ReFlux")
)

// MakeInviteLink turns an invite into the link a QR code carries.
func MakeInviteLink(inv Invite) (string, error) {
	if err := inv.check(); err != nil {
		return "", err
	}
	raw, err := json.Marshal(inv)
	if err != nil {
		return "", err
	}
	return inviteScheme + base64.RawURLEncoding.EncodeToString(raw), nil
}

// ParseInviteLink reads an invite link; it accepts the reflux:// and the
// openflux:// scheme, since a scanner may hand over either.
func ParseInviteLink(link string) (Invite, error) {
	link = strings.TrimSpace(link)
	var rest string
	switch {
	case strings.HasPrefix(link, inviteScheme):
		rest = strings.TrimPrefix(link, inviteScheme)
	case strings.HasPrefix(link, "openflux://inv1/"):
		rest = strings.TrimPrefix(link, "openflux://inv1/")
	default:
		return Invite{}, ErrInviteFormat
	}
	raw, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		raw, err = base64.URLEncoding.DecodeString(rest)
		if err != nil {
			return Invite{}, fmt.Errorf("%w: %v", ErrInviteFormat, err)
		}
	}
	var inv Invite
	if err := json.Unmarshal(raw, &inv); err != nil {
		return Invite{}, fmt.Errorf("%w: %v", ErrInviteFormat, err)
	}
	if inv.V > 1 {
		return Invite{}, fmt.Errorf("%w: version %d", ErrInviteVersion, inv.V)
	}
	if err := inv.check(); err != nil {
		return Invite{}, err
	}
	return inv, nil
}

// IsInviteLink tells an invite from a share link without parsing it.
func IsInviteLink(link string) bool {
	link = strings.TrimSpace(link)
	return strings.HasPrefix(link, inviteScheme) || strings.HasPrefix(link, "openflux://inv1/")
}

func (inv Invite) check() error {
	if len(inv.Board) != 32 || !isHex(inv.Board) {
		return fmt.Errorf("%w: board hash is not 32 hex characters", ErrInviteFormat)
	}
	if len(inv.Channel) != 32 || !isHex(inv.Channel) {
		return fmt.Errorf("%w: channel id is not 32 hex characters", ErrInviteFormat)
	}
	if raw, err := base64.StdEncoding.DecodeString(inv.Public); err != nil || len(raw) != 32 {
		return fmt.Errorf("%w: server key is not 32 base64 bytes", ErrInviteFormat)
	}
	if len(inv.Secret) < 16 {
		return fmt.Errorf("%w: the channel secret is missing", ErrInviteFormat)
	}
	if inv.Up != "" && (len(inv.Up) != 32 || !isHex(inv.Up)) {
		return fmt.Errorf("%w: the up board hash is not 32 hex characters", ErrInviteFormat)
	}
	return nil
}

// DecodePublicKey reads the server's ed25519 public key from an invite.
func DecodePublicKey(b64 string) (ed25519.PublicKey, error) {
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return nil, fmt.Errorf("%w: server key: %v", ErrInviteFormat, err)
	}
	if len(raw) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("%w: server key is %d bytes", ErrInviteFormat, len(raw))
	}
	return ed25519.PublicKey(raw), nil
}

func isHex(s string) bool {
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9', r >= 'a' && r <= 'f', r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return s != ""
}
