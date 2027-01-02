package tunnel

import (
	"sync"
	"sync/atomic"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

type TunnelLinkEndpoint struct {
	mu               sync.RWMutex
	dispatcher       stack.NetworkDispatcher
	onOutgoingPacket func([]byte)
	packetIn         atomic.Uint64
	packetOut        atomic.Uint64
	mtu              atomic.Uint32
	// limits, when set and mtu is not, sizes the MTU by the packet limit
	// negotiated with the current peer.
	limits transport.PeerParameterProvider
}

func NewTunnelLinkEndpoint() *TunnelLinkEndpoint {
	return &TunnelLinkEndpoint{}
}

func (e *TunnelLinkEndpoint) InjectInbound(data []byte) {
	e.mu.RLock()
	dispatcher := e.dispatcher
	e.mu.RUnlock()
	if dispatcher == nil {
		return
	}
	e.packetIn.Add(1)
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		Payload: buffer.MakeWithData(append([]byte{}, data...)),
	})
	defer pkt.DecRef()
	dispatcher.DeliverNetworkPacket(ipv4.ProtocolNumber, pkt)
}

func (e *TunnelLinkEndpoint) WritePackets(pkts stack.PacketBufferList) (int, tcpip.Error) {
	n := 0
	for _, pkt := range pkts.AsSlice() {
		view := pkt.ToView()
		data := view.ToSlice()
		e.packetOut.Add(1)
		if e.onOutgoingPacket != nil {
			e.onOutgoingPacket(data)
		}
		view.Release()
		n++
	}
	return n, nil
}

func (e *TunnelLinkEndpoint) MTU() uint32 {
	if m := e.mtu.Load(); m != 0 {
		return m
	}
	if e.limits != nil {
		if p, ready := e.limits.PeerParameters(); ready && p.MaxPacketSize >= 1280 && p.MaxPacketSize < 1500 {
			return uint32(p.MaxPacketSize)
		}
	}
	return 1500
}
func (e *TunnelLinkEndpoint) MaxHeaderLength() uint16        { return 0 }
func (e *TunnelLinkEndpoint) LinkAddress() tcpip.LinkAddress { return "\x02\x00\x00\x00\x00\x01" }
func (e *TunnelLinkEndpoint) Capabilities() stack.LinkEndpointCapabilities {
	return stack.CapabilityNone
}
func (e *TunnelLinkEndpoint) Attach(dispatcher stack.NetworkDispatcher) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.dispatcher = dispatcher
}
func (e *TunnelLinkEndpoint) IsAttached() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.dispatcher != nil
}
func (e *TunnelLinkEndpoint) Wait()                                   {}
func (e *TunnelLinkEndpoint) ARPHardwareType() header.ARPHardwareType { return header.ARPHardwareNone }
func (e *TunnelLinkEndpoint) AddHeader(*stack.PacketBuffer)           {}
func (e *TunnelLinkEndpoint) Close()                                  {}

// minTunnelMTU is the smallest IPv4 MTU the link accepts (RFC 791: every host
// must be able to reassemble a 576-byte datagram). The peer-negotiated
// MaxPacketSize keeps its own 1280 floor (session validParameters); the
// explicit SetMTU also takes smaller values, because a client's tunnel MTU
// may be smaller than that: the Telemost top-carrier rule asks for 1150
// (transport.TelemostTunMTU) so one IPv4 packet fits one Telemost piece.
const minTunnelMTU = 576

// SetMTU sets the stack's MTU outright, winning over the peer-negotiated
// packet limit (TunnelLinkEndpoint.MTU checks it first). Values under
// minTunnelMTU are ignored.
func (e *TunnelLinkEndpoint) SetMTU(m uint32) {
	if m >= minTunnelMTU && m <= 65000 {
		e.mtu.Store(m)
	}
}
func (e *TunnelLinkEndpoint) SetLinkAddress(tcpip.LinkAddress)     {}
func (e *TunnelLinkEndpoint) ParseHeader(*stack.PacketBuffer) bool { return true }
func (e *TunnelLinkEndpoint) SetOnCloseAction(func())              {}
