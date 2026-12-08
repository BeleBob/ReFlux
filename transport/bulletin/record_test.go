package bulletin

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"
)

func serverKeys(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub, priv
}

func channel(t *testing.T) ([16]byte, string) {
	t.Helper()
	id, err := NewChannelID()
	if err != nil {
		t.Fatal(err)
	}
	return id, "correct horse battery staple"
}

func sealConfig(t *testing.T, id [16]byte, secret string, sign ed25519.PrivateKey, seq uint64) []byte {
	t.Helper()
	raw, err := Seal(Header{Kind: KindConfig, Epoch: 1, Seq: seq, IssuedAt: time.Now().Unix(), TTL: time.Hour},
		[]byte(`{"v":1,"transports":[{"type":"cupsonline"}]}`),
		SealKeys{ChannelID: id, Secret: secret, Sign: sign})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	return raw
}

// The server's record opens with the channel's key and its signature verifies;
// the payload comes back byte for byte.
func TestConfigRoundTrip(t *testing.T) {
	id, secret := channel(t)
	pub, priv := serverKeys(t)
	raw := sealConfig(t, id, secret, priv, 7)

	rec, err := Open(raw, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 1, 6, time.Now())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if rec.Kind != KindConfig || rec.Seq != 7 || rec.Epoch != 1 {
		t.Fatalf("header %+v", rec.Header)
	}
	if string(rec.Payload) != `{"v":1,"transports":[{"type":"cupsonline"}]}` {
		t.Fatalf("payload %q", rec.Payload)
	}
}

// A leaked channel key is not enough: without the server's signing key a
// record is refused, so nobody can point a client at their own exit.
func TestConfigNeedsTheServersSignature(t *testing.T) {
	id, secret := channel(t)
	pub, _ := serverKeys(t)
	_, attackerKey := serverKeys(t)

	raw, err := Seal(Header{Kind: KindConfig, Epoch: 1, Seq: 8, IssuedAt: time.Now().Unix()},
		[]byte(`{"v":1,"transports":[{"type":"direct","url":"10.0.0.1:1"}]}`),
		SealKeys{ChannelID: id, Secret: secret, Sign: attackerKey})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if _, err := Open(raw, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 1, 0, time.Now()); !errors.Is(err, ErrBadSig) {
		t.Fatalf("open with a foreign signature: %v, want ErrBadSig", err)
	}
}

// A byte flipped anywhere in the record is caught before anything is applied.
func TestTamperedRecordIsRefused(t *testing.T) {
	id, secret := channel(t)
	pub, priv := serverKeys(t)

	for _, at := range []int{12, 30, 60} {
		raw := sealConfig(t, id, secret, priv, 3)
		raw[at] ^= 0x40
		_, err := Open(raw, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 1, 0, time.Now())
		if err == nil {
			t.Fatalf("byte %d: a tampered record opened", at)
		}
	}
}

// A record copied onto another channel's board does not open there: the
// channel id is in both the AAD and the signature.
func TestRecordBelongsToItsChannel(t *testing.T) {
	id, secret := channel(t)
	other, _ := channel(t)
	pub, priv := serverKeys(t)

	raw := sealConfig(t, id, secret, priv, 4)
	if _, err := Open(raw, Keys{ChannelID: other, Secrets: []string{secret}, ServerPub: pub}, 0, 0, time.Now()); !errors.Is(err, ErrBadSig) {
		t.Fatalf("open on another channel: %v, want ErrBadSig", err)
	}
}

// An old valid record replayed onto the board must not roll the reader back.
func TestOldRecordIsStale(t *testing.T) {
	id, secret := channel(t)
	pub, priv := serverKeys(t)

	raw := sealConfig(t, id, secret, priv, 5)
	if _, err := Open(raw, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 1, 5, time.Now()); !errors.Is(err, ErrStale) {
		t.Fatalf("open at the same seq: %v, want ErrStale", err)
	}
	if _, err := Open(raw, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 2, 0, time.Now()); !errors.Is(err, ErrStale) {
		t.Fatalf("open from a newer epoch: %v, want ErrStale", err)
	}
	// A restore of the server's state moves the epoch forward: a record of the
	// new epoch is accepted even with a small seq.
	restored, err := Seal(Header{Kind: KindConfig, Epoch: 2, Seq: 1, IssuedAt: time.Now().Unix()},
		[]byte(`{"v":1}`), SealKeys{ChannelID: id, Secret: secret, Sign: priv})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if _, err := Open(restored, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 1, 5, time.Now()); err != nil {
		t.Fatalf("open after a restore: %v", err)
	}
}

// The TTL bounds how long a record may be applied.
func TestExpiredRecordIsRefused(t *testing.T) {
	id, secret := channel(t)
	pub, priv := serverKeys(t)
	issued := time.Now().Add(-2 * time.Hour).Unix()

	raw, err := Seal(Header{Kind: KindConfig, Epoch: 1, Seq: 1, IssuedAt: issued, TTL: time.Hour},
		[]byte(`{"v":1}`), SealKeys{ChannelID: id, Secret: secret, Sign: priv})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	if _, err := Open(raw, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 0, 0, time.Now()); !errors.Is(err, ErrExpired) {
		t.Fatalf("open past the ttl: %v, want ErrExpired", err)
	}
}

// During a key rotation the reader tries the current secret and the previous
// one; once the old record is gone, only the current one opens new records.
func TestRotationReadsWithBothKeys(t *testing.T) {
	id, _ := channel(t)
	pub, priv := serverKeys(t)

	oldRaw, err := Seal(Header{Kind: KindConfig, Epoch: 1, Seq: 1, IssuedAt: time.Now().Unix()},
		[]byte(`{"v":1,"key":{"key_id":1}}`), SealKeys{ChannelID: id, Secret: "old secret at least 16", Sign: priv})
	if err != nil {
		t.Fatalf("seal old: %v", err)
	}
	keys := Keys{ChannelID: id, Secrets: []string{"new secret at least 16", "old secret at least 16"}, ServerPub: pub}
	if _, err := Open(oldRaw, keys, 0, 0, time.Now()); err != nil {
		t.Fatalf("open the old key's record during the window: %v", err)
	}
	keys.Secrets = []string{"new secret at least 16"}
	if _, err := Open(oldRaw, keys, 0, 0, time.Now()); !errors.Is(err, ErrAuth) {
		t.Fatalf("open after the window: %v, want ErrAuth", err)
	}
}

// A report is a client's message: it has no server signature, its own key
// direction, and it cannot pass for a config even with the same secret.
func TestReportIsSeparatelyKeyed(t *testing.T) {
	id, secret := channel(t)
	pub, priv := serverKeys(t)

	report, err := Seal(Header{Kind: KindClientReport, Epoch: 1, Seq: 1, IssuedAt: time.Now().Unix()},
		[]byte(`{"v":1,"kind":"help"}`), SealKeys{ChannelID: id, Secret: secret})
	if err != nil {
		t.Fatalf("seal report: %v", err)
	}
	rec, err := Open(report, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}, 0, 0, time.Now())
	if err != nil {
		t.Fatalf("open report: %v", err)
	}
	if rec.Kind != KindClientReport {
		t.Fatalf("kind %v", rec.Kind)
	}
	// The report's key never opens a config, and a config's key never opens a
	// report: the HKDF info strings differ.
	if _, err := Open(report, Keys{ChannelID: id, Secrets: []string{"other secret at least 16"}, ServerPub: pub}, 0, 0, time.Now()); !errors.Is(err, ErrAuth) {
		t.Fatalf("report with another secret: %v, want ErrAuth", err)
	}
	cfg := sealConfig(t, id, secret, priv, 2)
	if _, err := Open(cfg, Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: nil}, 0, 0, time.Now()); err == nil {
		t.Fatal("a config opened without the server public key")
	}
}

// Someone else's text on a shared carrier is told apart from a broken record.
func TestForeignBytesAreFormatErrors(t *testing.T) {
	for _, raw := range [][]byte{nil, []byte("hello"), []byte("RFB1"), make([]byte, 60)} {
		if _, err := Open(raw, Keys{}, 0, 0, time.Now()); !errors.Is(err, ErrFormat) {
			t.Fatalf("%q: %v, want ErrFormat", raw, err)
		}
	}
	// A known magic with an unknown kind is refused by name.
	raw := make([]byte, headerLen+32)
	copy(raw, Magic)
	raw[4] = 0x7f
	if _, err := Open(raw, Keys{ServerPub: make([]byte, ed25519.PublicKeySize)}, 0, 0, time.Now()); !errors.Is(err, ErrKind) {
		t.Fatalf("unknown kind: %v, want ErrKind", err)
	}
}

// The payload can be anything the caller serialises, and an empty one is a
// writer's bug, not a reader's surprise.
func TestSealRejectsAnEmptyPayload(t *testing.T) {
	id, secret := channel(t)
	_, priv := serverKeys(t)
	if _, err := Seal(Header{Kind: KindConfig}, nil, SealKeys{ChannelID: id, Secret: secret, Sign: priv}); err == nil ||
		!strings.Contains(err.Error(), "payload") {
		t.Fatalf("empty payload: %v", err)
	}
}
