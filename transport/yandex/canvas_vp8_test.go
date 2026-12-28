package yandex

import (
	"bytes"
	"encoding/binary"
	"testing"
)

func TestCanvasVP8FramePacketsDecode(t *testing.T) {
	gen := &CanvasVideoGenerator{width: 1920, height: 1080}
	dec := NewCanvasVideoDecoder(1920, 1080)

	cases := []struct {
		name         string
		keyframe     bool
		continuation bool
		payload      []byte
	}{
		{"keyframe", true, false, bytes.Repeat([]byte{0x11, 0x22}, 100)},
		{"interframe", false, false, bytes.Repeat([]byte{0x33, 0x44}, 150)},
		{"continuation", false, true, bytes.Repeat([]byte{0x55, 0x66}, 120)},
	}
	for _, tc := range cases {
		pkt := gen.GenerateFramePacket(tc.payload, 42, 7, tc.keyframe, tc.continuation)
		got, err := dec.DecodeFrame(pkt)
		if err != nil {
			t.Fatalf("%s: DecodeFrame error: %v", tc.name, err)
		}
		if !bytes.Equal(got, tc.payload) {
			t.Fatalf("%s: decoded %d bytes != want %d bytes", tc.name, len(got), len(tc.payload))
		}
	}
}

// The decoder used before inter-frames only knew the old one-keyframe-per-
// fragment layout (90 e0 ... 10-byte keyframe header). It must still read
// frames from peers that keep sending keyframes (old app, a node still in kf
// mode), or the rollout in either direction breaks.
func TestCanvasVP8OldKeyframeStillDecodes(t *testing.T) {
	gen := &CanvasVideoGenerator{width: 1920, height: 1080}
	dec := NewCanvasVideoDecoder(1920, 1080)
	payload := bytes.Repeat([]byte{0x5a}, 300)
	old := gen.GenerateKeyFrame(payload)
	if len(old) < 16 || old[0] != 0x90 || old[9] != 0x9d || old[10] != 0x01 || old[11] != 0x2a {
		t.Fatalf("old keyframe layout changed: % x", old[:min(len(old), 16)])
	}
	got, err := dec.DecodeFrame(old)
	if err != nil {
		t.Fatalf("DecodeFrame old keyframe: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("old keyframe decoded %d bytes != want %d", len(got), len(payload))
	}
	// A pathological short payload is not a frame.
	if got, err := dec.DecodeFrame([]byte{0x90, 0xe0, 0, 1}); err != nil || got != nil {
		t.Fatalf("short frame: got %v, %v; want nil, nil", got, err)
	}
}

// legacyDecodeVP8 is the decoder of app 2.1.6 / node cf1ec24: it only knows
// the one-keyframe-per-fragment layout and needs the 10-byte keyframe header.
// It must still read old keyframes, and it must not read inter-frames: that
// is why exit nodes keep sending keyframes until the app has the new decoder.
func legacyDecodeVP8(frameData []byte) []byte {
	if len(frameData) < 15 {
		return nil
	}
	offset := 1
	if frameData[0]&0x80 != 0 && len(frameData) > offset {
		ext := frameData[offset]
		offset++
		if ext&0x80 != 0 && len(frameData) > offset {
			picID := frameData[offset]
			offset++
			if picID&0x80 != 0 && len(frameData) > offset {
				offset++
			}
		}
		if ext&0x40 != 0 && len(frameData) > offset {
			offset++
		}
		if (ext&0x20 != 0 || ext&0x10 != 0) && len(frameData) > offset {
			offset++
		}
	}
	if len(frameData) < offset+10 {
		return nil
	}
	if frameData[offset+3] == 0x9d && frameData[offset+4] == 0x01 && frameData[offset+5] == 0x2a {
		offset += 10
	}
	if len(frameData) < offset+4 {
		return nil
	}
	n := binary.BigEndian.Uint32(frameData[offset : offset+4])
	offset += 4
	if n == 0 || int(n) > len(frameData)-offset {
		return nil
	}
	return frameData[offset : offset+int(n)]
}

func TestCanvasVP8LegacyDecoderAndNewFrames(t *testing.T) {
	gen := &CanvasVideoGenerator{width: 1920, height: 1080}
	payload := bytes.Repeat([]byte{0x7b}, 200)
	if got := legacyDecodeVP8(gen.GenerateKeyFrame(payload)); !bytes.Equal(got, payload) {
		t.Fatalf("legacy decoder lost an old keyframe: %d vs %d bytes", len(got), len(payload))
	}
	// The old decoder has no notion of an inter-frame header and rejects the
	// first packet of every inter-frame tick; the stream is unusable for it.
	inter := gen.GenerateFramePacket(payload, 42, 7, false, false)
	if got := legacyDecodeVP8(inter); got != nil {
		t.Fatalf("legacy decoder accepted an inter-frame start: %d bytes", len(got))
	}
}
