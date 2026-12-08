package bulletin

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"time"
)

// A board record: a small signed and encrypted note that the server leaves on
// one of our own carriers where the app can read it without a Session - see
// docs/reflux/BULLETIN.md. The carrier only moves bytes; everything a reader
// must trust is here.
//
//	offset  size  field
//	0       4     magic "RFB1"
//	4       1     kind (Config, Invite, Revoked, ClientReport)
//	5       1     flags (reserved, must be 0)
//	6       2     key hint: sha256(key)[0:2], tells a reader which key opened it
//	8       4     epoch: grows when the server's state is restored from a backup
//	12      8     seq: strictly growing within an epoch
//	20      8     issued at (unix seconds)
//	28      4     ttl in seconds (0 = no TTL)
//	32      4     length of the ciphertext+tag
//	36      12    GCM nonce
//	48      N     ciphertext (AES-256-GCM, AAD = header[0:36] + channel id)
//	48+N    64    Ed25519 signature over "ReFlux-Bulletin-v1\0" + channel id + record[0:48+N]
//
// The signature keeps a leaked channel key from forging a config: only the
// server's private key (signing.key next to the data) can make a valid Config,
// Invite or Revoked record. A ClientReport is written by a client and carries
// no server signature; its AEAD key is separate, so a report can never pass
// for a config.

const (
	Magic = "RFB1"

	headerLen = 48
	signLen   = ed25519.SignatureSize
	maxCipher = 1 << 16
)

// Kind tells the readers what a record is.
type Kind byte

const (
	KindConfig       Kind = 0x01 // server -> client: the channel's current config
	KindInvite       Kind = 0x02 // server -> a new device: first config, key from the invite secret
	KindRevoked      Kind = 0x03 // server -> client: the channel is gone
	KindClientReport Kind = 0x10 // client -> server: help, state, acknowledgement
)

func (k Kind) signed() bool {
	switch k {
	case KindConfig, KindInvite, KindRevoked:
		return true
	}
	return false
}

func (k Kind) String() string {
	switch k {
	case KindConfig:
		return "config"
	case KindInvite:
		return "invite"
	case KindRevoked:
		return "revoked"
	case KindClientReport:
		return "report"
	}
	return fmt.Sprintf("kind(%d)", byte(k))
}

// Header is the public part of a record: what a reader checks before it has a
// key, and what makes a rollback visible.
type Header struct {
	Kind     Kind
	Epoch    uint32
	Seq      uint64
	IssuedAt int64
	TTL      time.Duration
}

// Record is an opened board record.
type Record struct {
	Header
	ChannelID [16]byte
	// Payload is the JSON the writer put in (see docs/reflux/BULLETIN.md).
	Payload []byte
}

// SealKeys is what a writer needs: the channel's shared secret, its id (part
// of the AAD and of the signature, so a record cannot be moved to another
// channel's board) and, for server records, the signing key.
type SealKeys struct {
	ChannelID [16]byte
	Secret    string
	// Sign is required for Config, Invite and Revoked; ignored for reports.
	Sign ed25519.PrivateKey
}

// Keys is what a reader has: the channel id, the secrets it may try (the
// current one and, during a key rotation, the previous one) and the server's
// public key.
type Keys struct {
	ChannelID [16]byte
	Secrets   []string
	ServerPub ed25519.PublicKey
}

var (
	ErrFormat  = errors.New("bulletin: malformed record")
	ErrKind    = errors.New("bulletin: unknown record kind")
	ErrBadSig  = errors.New("bulletin: the server signature does not match")
	ErrAuth    = errors.New("bulletin: the record does not open with this channel's key")
	ErrStale   = errors.New("bulletin: the record is not newer than the one already seen")
	ErrExpired = errors.New("bulletin: the record is past its ttl")
)

// Direction-separated and kind-separated keys: an uplink report cannot be
// replayed as a downlink config, and an invite's key is derived from the
// invite secret, never from the channel's.
func deriveKey(secret string, channelID [16]byte, info string) ([]byte, error) {
	key, err := hkdf.Key(sha256.New, []byte(secret), channelID[:], info, 32)
	if err != nil {
		return nil, fmt.Errorf("bulletin: derive key: %w", err)
	}
	return key, nil
}

func keyInfo(k Kind) string {
	switch k {
	case KindConfig, KindInvite, KindRevoked:
		return "reflux-bulletin-e2c-v1"
	default:
		return "reflux-bulletin-c2e-v1"
	}
}

// Seal builds a record. payload is the caller's JSON; nothing here parses it.
func Seal(h Header, payload []byte, keys SealKeys) ([]byte, error) {
	if keys.Secret == "" {
		return nil, errors.New("bulletin: no secret")
	}
	if h.Kind.signed() && len(keys.Sign) != ed25519.PrivateKeySize {
		return nil, errors.New("bulletin: a server record needs a signing key")
	}
	if len(payload) == 0 || len(payload) > maxCipher {
		return nil, fmt.Errorf("bulletin: payload of %d bytes", len(payload))
	}

	raw, err := deriveKey(keys.Secret, keys.ChannelID, keyInfo(h.Kind))
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(raw)
	if err != nil {
		return nil, err
	}

	out := make([]byte, headerLen, headerLen+len(payload)+aead.Overhead()+signLen)
	copy(out[0:4], Magic)
	out[4] = byte(h.Kind)
	out[5] = 0 // flags
	binary.BigEndian.PutUint16(out[6:8], keyHint(raw))
	binary.BigEndian.PutUint32(out[8:12], h.Epoch)
	binary.BigEndian.PutUint64(out[12:20], h.Seq)
	binary.BigEndian.PutUint64(out[20:28], uint64(h.IssuedAt))
	binary.BigEndian.PutUint32(out[28:32], uint32(h.TTL/time.Second))
	binary.BigEndian.PutUint32(out[32:36], uint32(len(payload)+aead.Overhead()))
	nonce := out[36:48]
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("bulletin: nonce: %w", err)
	}

	// AAD: the header up to the length field and the channel id - a record
	// copied to another channel's board stops opening.
	aad := make([]byte, 0, 36+len(keys.ChannelID))
	aad = append(aad, out[0:36]...)
	aad = append(aad, keys.ChannelID[:]...)

	// out already ends at the nonce; Seal appends the ciphertext after it.
	dst := aead.Seal(out, nonce, payload, aad)
	if len(dst)-headerLen > maxCipher {
		return nil, fmt.Errorf("bulletin: sealed payload of %d bytes", len(dst)-headerLen)
	}
	if h.Kind.signed() {
		sig := ed25519.Sign(keys.Sign, signedBytes(keys.ChannelID, dst))
		dst = append(dst, sig...)
	}
	return dst, nil
}

// Open checks the signature first (so junk and forgeries are told from a key
// that simply does not fit), then opens the payload, then applies the
// (epoch, seq) and ttl rules.
func Open(raw []byte, keys Keys, minEpoch uint32, minSeq uint64, now time.Time) (Record, error) {
	if len(raw) < headerLen+16 {
		return Record{}, ErrFormat
	}
	if string(raw[0:4]) != Magic {
		// Not one of ours: someone else's message in a shared carrier.
		return Record{}, ErrFormat
	}
	h := Header{
		Kind:     Kind(raw[4]),
		Epoch:    binary.BigEndian.Uint32(raw[8:12]),
		Seq:      binary.BigEndian.Uint64(raw[12:20]),
		IssuedAt: int64(binary.BigEndian.Uint64(raw[20:28])),
		TTL:      time.Duration(binary.BigEndian.Uint32(raw[28:32])) * time.Second,
	}
	if raw[5] != 0 {
		return Record{}, ErrFormat
	}
	if h.Kind.signed() && (h.Kind == KindConfig || h.Kind == KindInvite || h.Kind == KindRevoked) {
		if len(keys.ServerPub) != ed25519.PublicKeySize {
			return Record{}, errors.New("bulletin: a signed record needs the server public key")
		}
		if len(raw) < headerLen+16+signLen {
			return Record{}, ErrFormat
		}
		body := raw[:len(raw)-signLen]
		sig := raw[len(raw)-signLen:]
		if !ed25519.Verify(keys.ServerPub, signedBytes(keys.ChannelID, body), sig) {
			return Record{}, ErrBadSig
		}
	} else if !h.Kind.signed() && h.Kind != KindClientReport {
		return Record{}, ErrKind
	}

	cipherLen := binary.BigEndian.Uint32(raw[32:36])
	offset := headerLen
	if cipherLen < 16 || int(cipherLen) > len(raw)-offset {
		return Record{}, ErrFormat
	}
	sealed := raw[offset : offset+int(cipherLen)]
	nonce := raw[36:48]

	aad := make([]byte, 0, 36+len(keys.ChannelID))
	aad = append(aad, raw[0:36]...)
	aad = append(aad, keys.ChannelID[:]...)

	var payload []byte
	var lastErr error = ErrAuth
	for _, secret := range keys.Secrets {
		if secret == "" {
			continue
		}
		rawKey, err := deriveKey(secret, keys.ChannelID, keyInfo(h.Kind))
		if err != nil {
			return Record{}, err
		}
		aead, err := newAEAD(rawKey)
		if err != nil {
			return Record{}, err
		}
		if plain, err := aead.Open(nil, nonce, sealed, aad); err == nil {
			payload = plain
			lastErr = nil
			break
		}
	}
	if lastErr != nil {
		return Record{}, lastErr
	}

	if h.TTL > 0 && now.Unix() > h.IssuedAt+int64(h.TTL/time.Second) {
		return Record{}, ErrExpired
	}
	// A record equal to or behind what the reader has is a replay: carriers
	// are shared, and an old valid record must not roll a channel back.
	if h.Epoch < minEpoch || (h.Epoch == minEpoch && h.Seq <= minSeq) {
		return Record{}, ErrStale
	}

	rec := Record{Header: h, ChannelID: keys.ChannelID, Payload: payload}
	return rec, nil
}

// signedBytes is what the server signs: a domain tag, the channel id and the
// record without its signature.
func signedBytes(channelID [16]byte, body []byte) []byte {
	out := make([]byte, 0, len("ReFlux-Bulletin-v1\x00")+len(channelID)+len(body))
	out = append(out, "ReFlux-Bulletin-v1\x00"...)
	out = append(out, channelID[:]...)
	out = append(out, body...)
	return out
}

// keyHint is the two bytes a reader uses to say which of its keys opened a
// record; it is only a hint, the AEAD decides.
func keyHint(key []byte) uint16 {
	sum := sha256.Sum256(key)
	return binary.BigEndian.Uint16(sum[0:2])
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("bulletin: cipher: %w", err)
	}
	return cipher.NewGCM(block)
}

// NewChannelID makes the id of a new channel; the server keeps it in
// client.json and the app in its profile.
func NewChannelID() ([16]byte, error) {
	var id [16]byte
	_, err := rand.Read(id[:])
	return id, err
}
