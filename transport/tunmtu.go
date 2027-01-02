package transport

import (
	"os"
	"strconv"
	"strings"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// TelemostTunMTU is the tunnel MTU for a Session whose top carrier is
// Telemost: an IPv4 packet of this size with its Session envelope, batch
// record and AES-GCM framing fits one Telemost stripe piece, that is one
// lane frame, one Telemost fragment and one RTP packet.
//
// The stripe layer sizes a piece to one Telemost fragment (stripePieceBytes,
// striped.go) and the fragment layer keeps a whole piece in one VP8/RTP
// packet (maxVP8Payload, transport/yandex/fragment.go). A full-size IPv4
// packet above the single-piece budget (TelemostPieceIPv4Budget: 1179 bytes
// with the default constants) is cut into two pieces: two RTP packets, the
// second one short, and losing either loses the whole IPv4 packet. 1150
// keeps a margin for the framing headers to grow.
const TelemostTunMTU = 1150

// gcmNonceSize and gcmTagSize are what AES-256-GCM adds to a record besides
// the 5-byte header in encrypted.go. Named here so the Telemost piece budget
// is computed from one place and TestTelemostPieceIPv4Budget proves they
// match crypto/cipher.
const (
	gcmNonceSize = 12
	gcmTagSize   = 16
)

// minTunMTU and maxTunMTU bound a tunnel MTU the rule may return: the IPv4
// minimum (RFC 791) and the largest value TunnelLinkEndpoint.SetMTU accepts
// (tunnel/endpoint.go). A TELEMOST_TUN_MTU outside this range, or not a
// number, is ignored: a client applying min(its own MTU, the rule) must
// never get a value that would break its interface.
const (
	minTunMTU = 576
	maxTunMTU = 65000
)

// telemostFrameOverhead is what one tunnel IPv4 packet gains before it
// reaches a stripe piece: the Session envelope (control.EnvelopeSize), the
// batch header and the record length (framing.go), and the AES-GCM header,
// nonce and tag (encrypted.go). The stripe header, the piece flag and the
// Telemost fragment header are already part of stripePieceBytes.
const telemostFrameOverhead = control.EnvelopeSize + 2 + 2 + encryptedHeader + gcmNonceSize + gcmTagSize

// TelemostPieceIPv4Budget is the largest IPv4 packet that crosses Telemost
// as one stripe piece with the current framing constants: 1179 bytes with
// the default TELEMOST_FRAG_BYTES=1312 (stripePieceBytes follows that
// variable).
func TelemostPieceIPv4Budget() int { return stripePieceBytes - telemostFrameOverhead }

// TunMTU is the one rule clients use to pick a tunnel MTU for a Session
// from its carriers: TelemostTunMTU when the highest-priority carriers
// include Telemost (the Session sends the tunnel's IPv4 packets over them
// first, so a full-size packet above the single-piece budget is cut across
// two Telemost pieces), 0 when the client keeps its usual MTU. A tie at the
// top counts: a Telemost carrier sharing the top priority still carries its
// share of the flows.
//
// specs is the carriers' (type, priority) view (ContextSource is that
// shared view; the URL is not looked at). Every client applies the rule to
// its own MTU: the Android and iOS VPNs take min(their own MTU, the rule),
// the CLI applies it to the gVisor stack of the SOCKS5 client. The TUN
// clients are left alone because Telemost does not run under --inbound=tun.
//
// TELEMOST_TUN_MTU overrides the value when the rule applies: a valid MTU
// (minTunMTU..maxTunMTU, 576..65000) replaces TelemostTunMTU. Unset,
// invalid, out-of-range or garbage keeps TelemostTunMTU.
func TunMTU(specs []ContextSource) int {
	top := 0
	topTelemost := false
	for i, s := range specs {
		switch {
		case i == 0 || s.Priority > top:
			top = s.Priority
			topTelemost = s.Type == "telemost"
		case s.Priority == top && s.Type == "telemost":
			topTelemost = true
		}
	}
	if !topTelemost {
		return 0
	}
	if v, ok := telemostTunMTUOverride(); ok {
		return v
	}
	return TelemostTunMTU
}

// telemostTunMTUOverride reads TELEMOST_TUN_MTU: (value, true) when it is
// set to a valid MTU (minTunMTU..maxTunMTU).
func telemostTunMTUOverride() (int, bool) {
	v, ok := os.LookupEnv("TELEMOST_TUN_MTU")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n < minTunMTU || n > maxTunMTU {
		return 0, false
	}
	return n, true
}
