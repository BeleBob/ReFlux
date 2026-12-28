package yandex

import (
	"bytes"
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

func TestVP8SendModeDefaultsAndEnv(t *testing.T) {
	t.Setenv("TELEMOST_VP8_MODE", "")
	if got := vp8SendModeFor(true); got != vp8KeyframesOnly {
		t.Errorf("exit default = %v, want keyframes (safe rollout before the app decoder)", got)
	}
	if got := vp8SendModeFor(false); got != vp8InterFrames {
		t.Errorf("client default = %v, want inter-frames", got)
	}
	cases := []struct {
		env  string
		want vp8SendMode
	}{
		{"kf", vp8KeyframesOnly},
		{"keyframes", vp8KeyframesOnly},
		{"frame", vp8InterFrames},
		{"inter", vp8InterFrames},
		{"1", vp8InterFrames},
		{"0", vp8KeyframesOnly},
	}
	for _, c := range cases {
		t.Setenv("TELEMOST_VP8_MODE", c.env)
		if got := vp8SendModeFor(true); got != c.want {
			t.Errorf("env %q exit = %v, want %v", c.env, got, c.want)
		}
		if got := vp8SendModeFor(false); got != c.want {
			t.Errorf("env %q client = %v, want %v", c.env, got, c.want)
		}
	}
	t.Setenv("TELEMOST_VP8_MODE", "bogus")
	if got := vp8SendModeFor(true); got != vp8KeyframesOnly {
		t.Errorf("unknown env must fall back to the role default, got %v", got)
	}
	if got := vp8SendModeFor(false); got != vp8InterFrames {
		t.Errorf("unknown env must fall back to the role default, got %v", got)
	}

	t.Setenv("TELEMOST_VP8_MODE", "")
	if tr := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", true, transport.DefaultConfig()); tr.vp8SendMode != vp8KeyframesOnly {
		t.Errorf("exit transport mode = %v", tr.vp8SendMode)
	}
	if tr := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", false, transport.DefaultConfig()); tr.vp8SendMode != vp8InterFrames {
		t.Errorf("client transport mode = %v", tr.vp8SendMode)
	}
	t.Setenv("TELEMOST_VP8_MODE", "frame")
	if tr := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", true, transport.DefaultConfig()); tr.vp8SendMode != vp8InterFrames {
		t.Errorf("exit transport ignored TELEMOST_VP8_MODE=frame: %v", tr.vp8SendMode)
	}
}

func TestVP8KeyframeDue(t *testing.T) {
	now := time.Now()
	if !vp8KeyframeDue(time.Time{}, now) {
		t.Error("the first frame must be a keyframe")
	}
	if vp8KeyframeDue(now, now.Add(500*time.Millisecond)) {
		t.Error("a second frame after half a second must be an inter-frame")
	}
	if !vp8KeyframeDue(now, now.Add(vp8KeyframeInterval)) {
		t.Error("a frame after the interval must be a keyframe")
	}
}

type capturedRTP struct {
	hdr     rtp.Header
	payload []byte
}

type captureWriter struct{ pkts []capturedRTP }

func (w *captureWriter) WriteRTP(h *rtp.Header, p []byte) (int, error) {
	w.pkts = append(w.pkts, capturedRTP{hdr: *h, payload: append([]byte(nil), p...)})
	return len(p), nil
}
func (w *captureWriter) Write(b []byte) (int, error) { return len(b), nil }

type captureTrackContext struct {
	stubTrackContext
	w *captureWriter
}

func (c captureTrackContext) WriteStream() webrtc.TrackLocalWriter { return c.w }
func (c captureTrackContext) ID() string                           { return "capture" }

func newCaptureVP8Transport(t *testing.T) (*TelemostTransport, *captureWriter) {
	t.Helper()
	tr := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", false, transport.DefaultConfig())
	tr.shareCodecMime = webrtc.MimeTypeVP8
	track := NewTelemostTrack(webrtc.RTPCodecCapability{
		MimeType: webrtc.MimeTypeVP8, ClockRate: 90000,
	}, webrtc.RTPCodecTypeVideo, "video", "stream")
	w := &captureWriter{}
	ctx := captureTrackContext{
		stubTrackContext: stubTrackContext{
			codec: webrtc.RTPCodecParameters{
				RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeVP8, ClockRate: 90000},
				PayloadType:        96,
			},
			id: "capture",
		},
		w: w,
	}
	if _, err := track.Bind(ctx); err != nil {
		t.Fatalf("bind: %v", err)
	}
	tr.sharingTrack = track
	tr.publishPlan = &videoTrackPlan{info: sdpInfo{boundSSRC: 0x01020304}, mode: modeSingle}
	tr.sharePayloadT = 96
	tr.trackReady.Store(true)
	return tr, w
}

// One publish tick is one VP8 video frame: the packets share one RTP
// timestamp and picture id, the first is a keyframe or inter-frame, the rest
// are continuation packets (S=0), and only the last has the marker bit.
func TestTelemostVP8InterFrameTick(t *testing.T) {
	tr, w := newCaptureVP8Transport(t)
	dec := NewCanvasVideoDecoder(1920, 1080)
	frames := [][]byte{[]byte("one"), []byte("two"), []byte("three")}
	const ts = uint32(4242)
	tr.writeVP8Tick(frames, ts, false, nil)
	if len(w.pkts) != len(frames) {
		t.Fatalf("wrote %d packets, want %d", len(w.pkts), len(frames))
	}
	var firstPic [2]byte
	var firstTLO byte
	for i, p := range w.pkts {
		if p.hdr.Timestamp != ts {
			t.Errorf("packet %d ts=%d, want %d (one timestamp per tick)", i, p.hdr.Timestamp, ts)
		}
		if p.hdr.Marker != (i == len(frames)-1) {
			t.Errorf("packet %d marker=%v", i, p.hdr.Marker)
		}
		if p.hdr.SSRC != 0x01020304 {
			t.Errorf("packet %d ssrc=%08x", i, p.hdr.SSRC)
		}
		got, err := dec.DecodeFrame(p.payload)
		if err != nil || !bytes.Equal(got, frames[i]) {
			t.Fatalf("packet %d decoded %q err=%v, want %q", i, got, err, frames[i])
		}
		if i == 0 {
			if p.payload[0] != 0x90 || (p.payload[6]&0x01) != 1 {
				t.Errorf("first packet is not an inter-frame start: desc=%02x tag=%02x", p.payload[0], p.payload[6])
			}
			copy(firstPic[:], p.payload[2:4])
			firstTLO = p.payload[4]
		} else {
			if p.payload[0] != 0x80 {
				t.Errorf("packet %d is not a continuation (S=0): desc=%02x", i, p.payload[0])
			}
			if !bytes.Equal(p.payload[2:4], firstPic[:]) || p.payload[4] != firstTLO {
				t.Errorf("packet %d pic id/tlo differ from the first packet", i)
			}
		}
	}

	// A keyframe tick carries the sync code and width/height in the first
	// packet; its continuation packet has no frame header.
	before := len(w.pkts)
	tr.writeVP8Tick([][]byte{[]byte("key"), []byte("cont")}, ts+1, true, nil)
	if len(w.pkts) != before+2 {
		t.Fatalf("keyframe tick wrote %d packets, want 2", len(w.pkts)-before)
	}
	kf := w.pkts[before]
	if kf.payload[0] != 0x90 || (kf.payload[6]&0x01) != 0 ||
		!bytes.Equal(kf.payload[9:12], []byte{0x9d, 0x01, 0x2a}) {
		t.Errorf("keyframe first packet header wrong: % x", kf.payload[:16])
	}
	if got, _ := dec.DecodeFrame(kf.payload); !bytes.Equal(got, []byte("key")) {
		t.Errorf("keyframe decoded %q", got)
	}
	cont := w.pkts[before+1]
	if cont.payload[0] != 0x80 {
		t.Errorf("keyframe continuation desc=%02x", cont.payload[0])
	}
	if got, _ := dec.DecodeFrame(cont.payload); !bytes.Equal(got, []byte("cont")) {
		t.Errorf("continuation decoded %q", got)
	}
}

// The old one-keyframe-per-fragment path (TELEMOST_VP8_MODE=kf, exit default)
// keeps working and writes the old keyframe layout with marker set.
func TestTelemostVP8KeyframeModeStillWorks(t *testing.T) {
	tr, w := newCaptureVP8Transport(t)
	tr.vp8SendMode = vp8KeyframesOnly
	if err := tr.sendFrame([]byte("legacy")); err != nil {
		t.Fatalf("sendFrame: %v", err)
	}
	if len(w.pkts) != 1 || !w.pkts[0].hdr.Marker || w.pkts[0].payload[0] != 0x90 {
		t.Fatalf("legacy frame wrong: %+v", w.pkts)
	}
	if got, _ := NewCanvasVideoDecoder(1920, 1080).DecodeFrame(w.pkts[0].payload); !bytes.Equal(got, []byte("legacy")) {
		t.Fatalf("legacy frame decoded %q", got)
	}
}

// Self-view: the SFU can return our own published stream on the subscriber
// track. Our own filler shape is dropped before it counts as peer activity;
// the other role's filler still reaches the tunnel and marks the lane alive.
func TestTelemostDropsOwnSelfViewFiller(t *testing.T) {
	for _, exit := range []bool{false, true} {
		tr := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", exit, transport.DefaultConfig())
		var got [][]byte
		tr.Receive(func(p []byte) { got = append(got, append([]byte(nil), p...)) })
		own, peer := keepalivePayload(0), probeKeepalivePayload(0)
		if exit {
			own, peer = probeKeepalivePayload(0), keepalivePayload(0)
		}
		if !tr.selfFiller(own) {
			t.Errorf("exit=%v: own filler not recognised", exit)
		}
		if tr.selfFiller(peer) {
			t.Errorf("exit=%v: peer filler taken for own", exit)
		}
		if tr.deliverVideoFrame(own) {
			t.Errorf("exit=%v: own filler delivered", exit)
		}
		// Our own Session record echoed back carries our send direction
		// (client 0, exit 1); the peer's carries the other one.
		ownDir, peerDir := byte(0), byte(1)
		if exit {
			ownDir, peerDir = 1, 0
		}
		ownRecord := []byte{'O', 'F', 'X', 1, ownDir, 0, 0, 0}
		peerRecord := []byte{'O', 'F', 'X', 1, peerDir, 0, 0, 0}
		if tr.deliverVideoFrame(ownRecord) {
			t.Errorf("exit=%v: own Session echo delivered", exit)
		}
		if len(got) != 0 || tr.videoAt.Load() != 0 {
			t.Errorf("exit=%v: own echo reached the tunnel or refreshed videoAt (%d, %d)", exit, len(got), tr.videoAt.Load())
		}
		if !tr.deliverVideoFrame(peer) {
			t.Errorf("exit=%v: peer filler was dropped", exit)
		}
		if !tr.deliverVideoFrame(peerRecord) {
			t.Errorf("exit=%v: peer Session record was dropped", exit)
		}
		if len(got) != 2 || !bytes.Equal(got[0], peer) || !bytes.Equal(got[1], peerRecord) {
			t.Errorf("exit=%v: peer frames not delivered: %d", exit, len(got))
		}
		if tr.videoAt.Load() == 0 {
			t.Errorf("exit=%v: peer frames did not mark the lane alive", exit)
		}
	}
}
