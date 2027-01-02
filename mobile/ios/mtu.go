//go:build ios

package main

/*
#include <stdlib.h>
*/
import "C"

import (
	mobile "openflux-mobile"
)

// OpenFluxTunMTU returns the tunnel MTU rule for a classic profile with
// this transport type (what OpenFluxStartPacketTunnel / OpenFluxStartClient
// take): 0 keeps the app's own MTU, otherwise the packet tunnel's MTU is
// min(its own, the value). It is 1150 when Telemost is the top carrier, so
// one IPv4 packet crosses Telemost as one fragment (RTP packet) instead of
// two. See transport.TunMTU.
//
//export OpenFluxTunMTU
func OpenFluxTunMTU(transportType *C.char) C.int {
	return C.int(mobile.ClassicTunMTU(C.GoString(transportType)))
}

// OpenFluxSessionTunMTU is OpenFluxTunMTU for a Session profile (specsJSON
// as OpenFluxStartSessionPacketTunnel takes).
//
//export OpenFluxSessionTunMTU
func OpenFluxSessionTunMTU(specsJSON *C.char) C.int {
	return C.int(mobile.TunMTU(C.GoString(specsJSON)))
}
