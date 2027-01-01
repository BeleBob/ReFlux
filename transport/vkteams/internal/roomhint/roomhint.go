// Package roomhint is ReFlux's stand-in for olcRTC's roomhint: olcRTC room
// links can carry a client-side "?ice=tcp" hint, ReFlux's VK Teams links do
// not. Split keeps the shape the ported binding-token code expects: a link
// comes back unchanged with no hint.
package roomhint

// ICE modes; kept so the ported call sites compile unchanged.
const (
	ICEDefault = ""
	ICEUDP     = "udp"
	ICETCP     = "tcp"
	ICEBoth    = "both"
)

// Split returns room unchanged: ReFlux VK Teams links carry no ICE hint.
func Split(room string) (string, string) { return room, ICEDefault }
