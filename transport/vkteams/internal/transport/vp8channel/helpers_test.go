package vp8channel

import (
	"context"
	"encoding/binary"
	"sync/atomic"

	"github.com/pion/webrtc/v4"
	kcp "github.com/xtaci/kcp-go/v5"
)

// pionVideoMTU is what pion hands a payloader for one packet: its outbound
// MTU minus the RTP header and the worst-case extensions (the value the
// adapted olcRTC tests use).
const pionVideoMTU = 1188

// kcpSegments builds a KCP packet of the given commands, each with body as
// its data (from the adapted olcRTC tests).
func kcpSegments(body []byte, cmds ...byte) []byte {
	var packet []byte
	for _, cmd := range cmds {
		hdr := make([]byte, kcp.IKCP_OVERHEAD)
		binary.LittleEndian.PutUint32(hdr, kcpConvID)
		hdr[kcpCmdOff] = cmd
		binary.LittleEndian.PutUint32(hdr[kcpLenOff:], uint32(len(body))) //nolint:gosec // test body
		packet = append(append(packet, hdr...), body...)
	}
	return packet
}

// frameOf builds a frame the way the rest of the transport does: the VP8
// keepalive, the epoch header, the payload.
func frameOf(token, src, dst uint32, payload []byte) []byte {
	hdr := buildEpochHeaderTo(token, src, dst)
	return append(hdr[:], payload...)
}

// fakeVideoStream is the minimal videoSession (common.SubscriberVideoSession)
// the unit tests attach their transports to.
type fakeVideoStream struct {
	canSend    bool
	trackAdded bool
	closed     bool
	reconnects atomic.Int32
}

func (f *fakeVideoStream) Connect(context.Context) error                                  { return nil }
func (f *fakeVideoStream) Close() error                                                   { f.closed = true; return nil }
func (f *fakeVideoStream) SetReconnectCallback(func())                                    {}
func (f *fakeVideoStream) SetShouldReconnect(func() bool)                                 {}
func (f *fakeVideoStream) SetEndedCallback(func(string))                                  {}
func (f *fakeVideoStream) WatchConnection(context.Context)                                {}
func (f *fakeVideoStream) CanSend() bool                                                  { return f.canSend }
func (f *fakeVideoStream) SubscriberCanSend() bool                                        { return f.canSend }
func (f *fakeVideoStream) Reconnect(string)                                               { f.reconnects.Add(1) }
func (f *fakeVideoStream) AddTrack(webrtc.TrackLocal) error                               { f.trackAdded = true; return nil }
func (f *fakeVideoStream) SetTrackHandler(func(*webrtc.TrackRemote, *webrtc.RTPReceiver)) {}
