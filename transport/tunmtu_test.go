package transport

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"math/rand"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

func TestTelemostTunMTU(t *testing.T) {
	cases := []struct {
		name  string
		specs []ContextSource
		want  int
	}{
		{"reflux profile: telemost on top", []ContextSource{
			{Type: "mailru", Priority: 50},
			{Type: "mailru", Priority: 50},
			{Type: "telemost", Priority: 120},
			{Type: "cupsonline", Priority: 100},
			{Type: "mailru", Priority: 50},
		}, TelemostTunMTU},
		{"telemost single classic", []ContextSource{{Type: "telemost", Priority: 100}}, TelemostTunMTU},
		{"telemost not first", []ContextSource{
			{Type: "mailru", Priority: 50},
			{Type: "telemost", Priority: 120},
		}, TelemostTunMTU},
		{"telemost in standby", []ContextSource{
			{Type: "mailru", Priority: 100},
			{Type: "telemost", Priority: 50},
		}, 0},
		{"telemost tied at top", []ContextSource{
			{Type: "cupsonline", Priority: 100},
			{Type: "telemost", Priority: 100},
		}, TelemostTunMTU},
		{"no telemost", []ContextSource{
			{Type: "cupsonline", Priority: 100},
			{Type: "mailru", Priority: 50},
		}, 0},
		{"empty", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := TunMTU(tc.specs); got != tc.want {
				t.Fatalf("TunMTU = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestTelemostTunMTUEnvOverride(t *testing.T) {
	if minTunMTU != 576 || maxTunMTU != 65000 {
		t.Fatalf("rule bounds min/max = %d/%d, want 576/65000 (the IPv4 minimum and TunnelLinkEndpoint.SetMTU's ceiling)", minTunMTU, maxTunMTU)
	}
	specs := []ContextSource{{Type: "telemost", Priority: 120}, {Type: "mailru", Priority: 50}}
	other := []ContextSource{{Type: "mailru", Priority: 100}}
	for _, tc := range []struct {
		value string
		want  int
	}{
		{"1400", 1400}, // a valid override replaces 1150
		{"576", 576},
		{"65000", 65000},
		{"575", TelemostTunMTU}, // below the IPv4 minimum: ignored
		{"65001", TelemostTunMTU},
		{"0", TelemostTunMTU},
		{"-1", TelemostTunMTU},
		{"not-a-number", TelemostTunMTU},
		{"", TelemostTunMTU},
	} {
		t.Setenv("TELEMOST_TUN_MTU", tc.value)
		if got := TunMTU(specs); got != tc.want {
			t.Errorf("TELEMOST_TUN_MTU=%q: TunMTU = %d, want %d", tc.value, got, tc.want)
		}
		// The override only speaks when the rule applies.
		if got := TunMTU(other); got != 0 {
			t.Errorf("TELEMOST_TUN_MTU=%q: non-Telemost profile TunMTU = %d, want 0", tc.value, got)
		}
	}
}

// wireBytesForIPv4 is what one tunnel IPv4 packet of n bytes becomes before
// the stripe layer with the default layers: Session envelope, one batch
// record and the AES-GCM frame (its header, nonce and tag; the content is
// irrelevant here, so zeros stand in for the ciphertext). Random bytes keep
// zstd from shrinking the batch (it only ever does when the result is
// smaller).
func wireBytesForIPv4(t *testing.T, n int) []byte {
	t.Helper()
	raw := make([]byte, control.EnvelopeSize+n)
	rnd := rand.New(rand.NewSource(int64(n)))
	if _, err := rnd.Read(raw); err != nil {
		t.Fatal(err)
	}
	encoded := encodeBatch([][]byte{raw})
	return append(encoded, make([]byte, encryptedHeader+gcmNonceSize+gcmTagSize)...)
}

func wireForIPv4(t *testing.T, n int) int { return len(wireBytesForIPv4(t, n)) }

func piecesFor(wire int) int { return (wire + stripePieceBytes - 1) / stripePieceBytes }

func TestTelemostPieceIPv4Budget(t *testing.T) {
	// The GCM sizes the budget assumes are the real ones.
	block, err := aes.NewCipher(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	if aead.NonceSize() != gcmNonceSize || aead.Overhead() != gcmTagSize {
		t.Fatalf("AES-GCM nonce/tag = %d/%d, the Telemost budget assumes %d/%d",
			aead.NonceSize(), aead.Overhead(), gcmNonceSize, gcmTagSize)
	}

	const wantBudget = 1179
	if got := TelemostPieceIPv4Budget(); got != wantBudget {
		t.Fatalf("TelemostPieceIPv4Budget = %d, want %d", got, wantBudget)
	}
	if TelemostTunMTU > wantBudget {
		t.Fatalf("TelemostTunMTU %d exceeds the single-piece budget %d", TelemostTunMTU, wantBudget)
	}
	if got := wireForIPv4(t, wantBudget); got != stripePieceBytes {
		t.Fatalf("wire(%d) = %d, want exactly one piece %d", wantBudget, got, stripePieceBytes)
	}
	if got := wireForIPv4(t, wantBudget+1); got != stripePieceBytes+1 {
		t.Fatalf("wire(%d) = %d, want %d", wantBudget+1, got, stripePieceBytes+1)
	}
	for _, tc := range []struct{ ipv4, want int }{
		{TelemostTunMTU, 1},
		{wantBudget, 1},
		{wantBudget + 1, 2},
		{1200, 2},
		{1400, 2},
	} {
		if got := piecesFor(wireForIPv4(t, tc.ipv4)); got != tc.want {
			t.Errorf("IPv4 %d -> %d piece(s), want %d", tc.ipv4, got, tc.want)
		}
	}
}

// stripeFramesFor sends wire through a real StripeTransport whose lane clock
// the test drives and returns the data frames it handed the lane (one per
// piece, in send order).
func stripeFramesFor(t *testing.T, wire []byte) [][]byte {
	t.Helper()
	lane := &pullLane{}
	lane.alive.Store(true)
	s := NewStripedTransport([]Transport{lane})
	s.SetOptions(StripeOptions{NoPacing: true, NoDups: true, CodelTarget: time.Minute})
	if err := s.Send(wire); err != nil {
		t.Fatalf("stripe send: %v", err)
	}
	var frames [][]byte
	seen := make(map[uint32]bool)
	total := 0
	for i := 0; i < 100 && total < len(wire); i++ {
		for _, f := range s.pull(0, 8) {
			if len(f) < stripeHeader || f[0] != stripeMagic {
				continue
			}
			seq := binary.BigEndian.Uint32(f[1:5])
			if seen[seq] {
				continue
			}
			seen[seq] = true
			frames = append(frames, f)
			total += len(f) - stripeHeader - 1
		}
	}
	if total != len(wire) {
		t.Fatalf("pieces carry %d of %d wire bytes", total, len(wire))
	}
	return frames
}

func TestTelemostTunMTUCrossesAsOneStripePiece(t *testing.T) {
	// A lane frame is the stripe header, the piece flag and at most
	// stripePieceBytes: one Telemost fragment (fragment.go sizes the fragment
	// to exactly this).
	laneFrameMax := stripeHeader + 1 + stripePieceBytes

	for _, tc := range []struct {
		ipv4   int
		pieces int
	}{
		{TelemostTunMTU, 1},
		{TelemostPieceIPv4Budget(), 1},
		{TelemostPieceIPv4Budget() + 1, 2},
		{1200, 2},
		{1400, 2},
	} {
		frames := stripeFramesFor(t, wireBytesForIPv4(t, tc.ipv4))
		if len(frames) != tc.pieces {
			t.Errorf("IPv4 %d: stripe produced %d piece(s), want %d", tc.ipv4, len(frames), tc.pieces)
		}
		size := 0
		for _, f := range frames {
			if len(f) > laneFrameMax {
				t.Errorf("IPv4 %d: lane frame %d bytes exceeds one Telemost fragment (%d)", tc.ipv4, len(f), laneFrameMax)
			}
			size += len(f) - stripeHeader - 1
		}
		if want := wireForIPv4(t, tc.ipv4); size != want {
			t.Errorf("IPv4 %d: pieces carry %d bytes, want the wire frame %d", tc.ipv4, size, want)
		}
	}
}
