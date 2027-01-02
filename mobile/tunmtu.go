package mobile

import (
	"strings"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// TunMTU returns the tunnel MTU rule for a Session profile (specsJSON as
// StartSession takes): transport.TelemostTunMTU (1150) when the
// highest-priority carriers include Telemost, 0 when the app keeps its own
// MTU. The VPN interface uses min(its own MTU, the value) when it is
// non-zero. It only reads the specs, so the app can ask before the tunnel
// starts.
//
// One Telemost stripe piece carries one IPv4 packet of at most
// transport.TelemostPieceIPv4Budget() bytes (1179 today): a larger packet
// is cut into two pieces, two RTP packets, and losing either loses the
// packet. See transport.TunMTU for the rule and the TELEMOST_TUN_MTU
// override.
func TunMTU(specsJSON string) int {
	specs, _, _, err := parseSessionSpecs(specsJSON)
	if err != nil {
		return 0
	}
	return transport.TunMTU(contextSources(specs))
}

// ClassicTunMTU is TunMTU for a classic profile (Start/StartWithParams):
// every document of a classic profile has the same transport type, so the
// type alone decides. An empty type is yandex, as Start treats it.
func ClassicTunMTU(transportType string) int {
	typ := strings.ToLower(strings.TrimSpace(transportType))
	if typ == "" {
		typ = "yandex"
	}
	return transport.TunMTU([]transport.ContextSource{{Type: typ, Priority: 100}})
}
