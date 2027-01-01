// Package transport holds the media-layer contracts the ported vp8 channel
// and the vkcalls engine were written against in olcRTC (see NOTICE.md).
// ReFlux's carrier itself sits above: transport/vkteams implements
// openflux's transport.Transport over this layer, so the interface here is
// the media pipe's own (bytes, options, shaper), not OpenFlux's.
//
// Only the parts the ported code uses are kept: the transport interfaces,
// Features, the traffic shaper and the per-transport Options mechanism.
package transport

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrOptionsTypeMismatch is returned when a transport receives options of the wrong type.
var ErrOptionsTypeMismatch = errors.New("transport options type mismatch")

// ErrInvalidPeerID is returned when an authenticated routing peer ID is malformed.
var ErrInvalidPeerID = errors.New("invalid peer id")

// ErrDatagramUnsupported is returned when a transport cannot send lossy datagrams.
var ErrDatagramUnsupported = errors.New("transport does not support datagrams")

// Features describes the delivery semantics of a transport.
type Features struct {
	MaxPayloadSize int
	// Datagram reports whether the transport carries unordered, lossy
	// datagrams next to the byte stream (see DatagramTransport).
	Datagram bool
	// WriteInterval asks the layer that seals frames into messages to leave
	// at least this long between two small messages. Zero sends every frame
	// as its own message.
	WriteInterval time.Duration
}

// Transport defines a byte transport independent of the underlying provider.
type Transport interface {
	Connect(ctx context.Context) error
	Send(data []byte) error
	Close() error
	SetReconnectCallback(cb func())
	SetShouldReconnect(fn func() bool)
	SetEndedCallback(cb func(string))
	WatchConnection(ctx context.Context)
	CanSend() bool
	Features() Features
	// Reconnect asks the underlying provider (engine) to tear down and
	// re-establish the connection, for a liveness probe that declares the
	// link dead before the engine has noticed.
	Reconnect(reason string)
}

// ControlPlane is implemented by transports that can route control-plane
// traffic independently of the bulk data plane.
type ControlPlane interface {
	ControlSend(data []byte) error
	SetControlOnData(cb func([]byte))
	ControlCanSend() bool
}

// PeerControlPlane is implemented by transports that support per-peer
// isolated control planes.
type PeerControlPlane interface {
	ControlSendTo(peerID string, data []byte) error
	SetControlOnPeerData(cb func(peerID string, data []byte))
	ControlPeerCanSend(peerID string) bool
}

// DatagramTransport is implemented by transports that can send unordered,
// lossy datagrams independently of the reliable byte stream.
type DatagramTransport interface {
	Transport
	SendDatagram(data []byte) error
	DatagramCanSend() bool
}

// PeerDatagramTransport is implemented by datagram transports that can
// address individual remote endpoints.
type PeerDatagramTransport interface {
	DatagramTransport
	SendDatagramTo(peerID string, data []byte) error
}

// PeerTransport is implemented by transports whose provider can identify and
// address individual remote endpoints.
type PeerTransport interface {
	Transport
	SendTo(peerID string, data []byte) error
	SupportsPeerRouting() bool
}

// PeerReadyTransport is implemented by transports whose provider can signal
// when a remote peer has appeared.
type PeerReadyTransport interface {
	WaitForPeer(ctx context.Context) error
}

// PeerObserver is implemented by transports that can say whether any remote
// participant has sent a well-formed frame yet, authenticated or not.
type PeerObserver interface {
	PeerSeen() bool
}

// PeerIdentity is implemented by transports that authenticate a routing peer
// before accepting its data-plane frames.
type PeerIdentity interface {
	LocalPeerID() string
	ConfirmPeer(peerID string) error
}

// LinkHealthObserver is implemented by transports whose peer-restart
// heuristics want corroborating evidence from a session-specific liveness
// signal before acting on provider-level noise.
type LinkHealthObserver interface {
	NotifyLinkHealth(unhealthy bool)
}

// LinkLossReporter is implemented by transports whose carrier session can
// find its link lost on its own while every state it reads still says up,
// and rebuild it. SetLinkLostHandler registers cb for that and says whether
// the carrier under this transport reports at all.
type LinkLossReporter interface {
	SetLinkLostHandler(cb func(reason string)) bool
}

// PeerResetter is implemented by transports (and engines) that latch onto a
// single remote peer and can be told to forget it, so the next frame from any
// peer re-latches.
type PeerResetter interface {
	ResetPeer()
}

// Options is a marker for per-transport option structs.
type Options interface {
	TransportOptions()
}

// OptionsAs extracts the per-transport options from cfg. A nil Options
// yields the zero value of T, which every transport turns into its documented
// defaults via withDefaults. name identifies the transport in the error.
func OptionsAs[T Options](cfg Config, name string) (T, error) {
	var zero T
	if cfg.Options == nil {
		return zero, nil
	}
	opts, ok := cfg.Options.(T)
	if !ok {
		return zero, fmt.Errorf("%w: %s: got %T", ErrOptionsTypeMismatch, name, cfg.Options)
	}
	return opts, nil
}

// MaxFPS bounds the frame rate every video transport derives its writer tick
// from: time.Second/FPS truncates to zero above one billion, and a zero tick
// panics time.NewTicker and divides by zero in the keepalive arithmetic.
const MaxFPS = 240

// NormalizeFPS clamps fps into (0, MaxFPS], substituting def when it is unset.
func NormalizeFPS(fps, def int) int {
	if fps <= 0 {
		return def
	}
	if fps > MaxFPS {
		return MaxFPS
	}
	return fps
}

// TrafficConfig controls optional reliability-oriented send shaping.
type TrafficConfig struct {
	MaxPayloadSize int
	MinDelay       time.Duration
	MaxDelay       time.Duration
}

// Config holds common transport configuration applicable to every transport.
type Config struct {
	// RoomURL is the room the carrier joins; with ChannelID it derives the
	// binding token that keeps two pairs sharing one room apart.
	RoomURL   string
	ChannelID string
	Name      string
	// Network is the netbind network the carrier's sockets bind to ("" is
	// the default route).
	Network string
	OnData  func([]byte)
	// OnPeerData is set on the multi-peer (server) side; nil is single-peer.
	OnPeerData     func(peerID string, data []byte)
	OnDatagram     func([]byte)
	OnPeerDatagram func(peerID string, data []byte)
	// ServerSide tells the engine it serves many peers.
	ServerSide bool
	// Options carries transport-specific tuning. Type is per-transport-package.
	Options Options
	// Traffic controls payload-size and pacing shaping around Send.
	Traffic TrafficConfig
}
