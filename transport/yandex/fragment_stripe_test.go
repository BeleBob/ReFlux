package yandex

import "testing"

// One Telemost piece is one lane frame: the stripe sizes a piece to the
// default TELEMOST_FRAG_BYTES (1312) minus the fragment header (8), the
// stripe header (9) and the piece flag (1), i.e. 1294 bytes of data and a
// 1304-byte frame (transport/striped.go). FragmentFrame must carry exactly
// that frame in one fragment; one byte more takes two.
//
// This pins the coupling the Telemost tunnel MTU rule (transport.TunMTU,
// TelemostPieceIPv4Budget) relies on: a tunnel IPv4 packet that fits one
// stripe piece crosses Telemost as one RTP packet.
func TestStripePieceFitsOneFragment(t *testing.T) {
	const stripePieceFrame = 1294 + 9 + 1
	if got := maxFragmentBytes - fragHeaderLen; got != stripePieceFrame {
		t.Fatalf("maxFragmentBytes-fragHeaderLen = %d, the stripe piece frame is %d: the stripe and the fragment layer disagree", got, stripePieceFrame)
	}
	if maxVP8Payload != 1312 {
		t.Fatalf("maxVP8Payload = %d, the stripe piece budget is built for 1312", maxVP8Payload)
	}
	frags, err := FragmentFrame(make([]byte, stripePieceFrame))
	if err != nil {
		t.Fatalf("FragmentFrame(%d): %v", stripePieceFrame, err)
	}
	if len(frags) != 1 || len(frags[0]) != maxFragmentBytes {
		t.Fatalf("FragmentFrame(%d) = %d fragment(s), want 1 fragment of %d bytes", stripePieceFrame, len(frags), maxFragmentBytes)
	}
	frags, err = FragmentFrame(make([]byte, stripePieceFrame+1))
	if err != nil {
		t.Fatalf("FragmentFrame(%d): %v", stripePieceFrame+1, err)
	}
	if len(frags) != 2 {
		t.Fatalf("FragmentFrame(%d) = %d fragment(s), want 2", stripePieceFrame+1, len(frags))
	}
}
