package yandex

import (
	"testing"
	"time"

	"github.com/pion/interceptor"
	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// A lane that has stopped is out of the room: neither the peer clock nor the
// stall watchdog may hand it a peer or start a new participant in its place.
// Before this, stopped lanes of a replaced group kept logging "joining the
// room again" every cooldown for as long as the process lived.
func TestTelemostStoppedLaneIsLeftAlone(t *testing.T) {
	f := newFakeTelemost(t)
	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 2, false, transport.DefaultConfig())
	t.Cleanup(g.StopGroup)
	g.SetStall(50*time.Millisecond, 0)
	swaps := make(chan transport.Transport, 4)
	g.SetSwapHook(func(idx int, l transport.Transport) { swaps <- l })
	lanes := g.Lanes()
	l0 := lanes[0].(*TelemostTransport)
	if err := l0.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, l := range g.Lanes() {
			_ = l.Stop()
		}
	})
	deadline := time.Now().Add(3 * time.Second)
	for len(f.helloList()) < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the lane never said hello: %v", f.helloList())
		}
		time.Sleep(10 * time.Millisecond)
	}
	tag := laneTag{role: "exit", group: "deadbeef", start: time.Now().UnixMilli(), index: 0}
	f.describe(participantName+tag.hidden(), true)
	deadline = time.Now().Add(2 * time.Second)
	for {
		l0.lane.mu.Lock()
		target := l0.lane.target
		at := l0.lane.targetAt
		l0.lane.mu.Unlock()
		if target == "peer-1" && !at.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("lane 0 never picked the streaming peer (target %q)", target)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // past SetStall's 50ms
	if err := l0.Stop(); err != nil {
		t.Fatal(err)
	}
	// The peer clock must not hand a stopped lane a peer: its descriptions
	// are stale and nothing can be subscribed to it.
	l0.lane.mu.Lock()
	l0.lane.target = ""
	l0.lane.mu.Unlock()
	g.recompute()
	l0.lane.mu.Lock()
	target := l0.lane.target
	l0.lane.mu.Unlock()
	if target != "" {
		t.Fatalf("a stopped lane was given peer %q", target)
	}
	// Even with the watchdog called directly on the stopped lane, nothing
	// may join the room for it.
	l0.lane.mu.Lock()
	l0.lane.target = "peer-1"
	l0.lane.targetAt = time.Now().Add(-time.Second)
	l0.lane.mu.Unlock()
	g.reviveStalled([]*TelemostTransport{l0}, map[string]tmPart{
		"peer-1": {streaming: true, tagged: true, tag: tag, since: time.Now()},
	})
	select {
	case nl := <-swaps:
		t.Cleanup(func() { _ = nl.Stop() })
		t.Fatal("a stopped lane was swapped for a new participant")
	case <-time.After(3500 * time.Millisecond):
	}
	if got := len(f.helloList()); got != 1 {
		t.Fatalf("stopped lane said hello again: %v", f.helloList())
	}
}

// StopGroup ends the background peer clock and stall watchdog with the
// group. A stopped group must not revive lanes or log rejoins any more.
func TestTelemostStoppedGroupIsSilent(t *testing.T) {
	f := newFakeTelemost(t)
	g := NewTelemostGroup("", "https://telemost.yandex.ru/j/1", 1, false, transport.DefaultConfig())
	t.Cleanup(g.StopGroup)
	g.SetStall(50*time.Millisecond, 0)
	swaps := make(chan transport.Transport, 2)
	g.SetSwapHook(func(idx int, l transport.Transport) { swaps <- l })
	l0 := g.Lanes()[0].(*TelemostTransport)
	if err := l0.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l0.Stop() })
	deadline := time.Now().Add(3 * time.Second)
	for len(f.helloList()) < 1 {
		if time.Now().After(deadline) {
			t.Fatalf("the lane never said hello: %v", f.helloList())
		}
		time.Sleep(10 * time.Millisecond)
	}
	tag := laneTag{role: "exit", group: "deadbeef", start: time.Now().UnixMilli(), index: 0}
	f.describe(participantName+tag.hidden(), true)
	deadline = time.Now().Add(2 * time.Second)
	for {
		l0.lane.mu.Lock()
		target := l0.lane.target
		l0.lane.mu.Unlock()
		if target == "peer-1" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the lane never picked the streaming peer (target %q)", target)
		}
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	g.StopGroup()
	g.StopGroup() // idempotent
	g.reviveStalled([]*TelemostTransport{l0}, map[string]tmPart{
		"peer-1": {streaming: true, tagged: true, tag: tag, since: time.Now()},
	})
	g.recompute()
	select {
	case nl := <-swaps:
		t.Cleanup(func() { _ = nl.Stop() })
		t.Fatal("a stopped group revived a lane")
	case <-time.After(3000 * time.Millisecond):
	}
	if got := len(f.helloList()); got != 1 {
		t.Fatalf("a stopped group joined the room again: %v", f.helloList())
	}
}

// stubTrackContext is the least a TelemostTrack needs from Pion to bind.
type stubTrackContext struct {
	codec webrtc.RTPCodecParameters
	id    string
}

func (s stubTrackContext) CodecParameters() []webrtc.RTPCodecParameters {
	return []webrtc.RTPCodecParameters{s.codec}
}
func (s stubTrackContext) HeaderExtensions() []webrtc.RTPHeaderExtensionParameter {
	return nil
}
func (s stubTrackContext) SSRC() webrtc.SSRC                       { return 1 }
func (s stubTrackContext) SSRCRetransmission() webrtc.SSRC         { return 2 }
func (s stubTrackContext) SSRCForwardErrorCorrection() webrtc.SSRC { return 3 }
func (s stubTrackContext) WriteStream() webrtc.TrackLocalWriter {
	return stubTrackWriter{}
}
func (s stubTrackContext) ID() string { return s.id }
func (s stubTrackContext) RTCPReader() interceptor.RTCPReader {
	return nil
}

type stubTrackWriter struct{}

func (stubTrackWriter) WriteRTP(*rtp.Header, []byte) (int, error) { return 1, nil }
func (stubTrackWriter) Write(b []byte) (int, error)               { return len(b), nil }

// The publish clocks are per-lane goroutines ticking at 120 fps. They used to
// ignore Stop and run for the life of the process, so every lane ever created
// (a tunnel restart, a rejoin, a park) left another clock behind; on a phone
// that is the CPU never going idle and the phone heating with the screen off.
func TestPublisherClocksStopWithLane(t *testing.T) {
	cases := []struct {
		name  string
		start func(tr *TelemostTransport, stop <-chan struct{}) func()
		setup func(tr *TelemostTransport) error
	}{
		{
			name: "video",
			setup: func(tr *TelemostTransport) error {
				track := NewTelemostTrack(webrtc.RTPCodecCapability{
					MimeType: webrtc.MimeTypeVP8, ClockRate: 90000,
				}, webrtc.RTPCodecTypeVideo, "video", "stream")
				if _, err := track.Bind(stubTrackContext{
					codec: webrtc.RTPCodecParameters{
						RTPCodecCapability: trackCodec(track),
						PayloadType:        96,
					},
					id: "v",
				}); err != nil {
					return err
				}
				tr.sharingTrack = track
				return nil
			},
			start: func(tr *TelemostTransport, stop <-chan struct{}) func() {
				return func() { tr.runPublisherKeepalive(stop) }
			},
		},
		{
			name: "audio",
			setup: func(tr *TelemostTransport) error {
				track := NewTelemostTrack(webrtc.RTPCodecCapability{
					MimeType: webrtc.MimeTypeOpus, ClockRate: 48000, Channels: 1,
				}, webrtc.RTPCodecTypeAudio, "audio", "stream")
				if _, err := track.Bind(stubTrackContext{
					codec: webrtc.RTPCodecParameters{
						RTPCodecCapability: trackCodec(track),
						PayloadType:        111,
					},
					id: "a",
				}); err != nil {
					return err
				}
				tr.audioTrack = track
				return nil
			},
			start: func(tr *TelemostTransport, stop <-chan struct{}) func() {
				return func() { tr.runAudioPublisherKeepalive(stop) }
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", false, transport.DefaultConfig())
			if err := tr.BaseTransport.Start(); err != nil {
				t.Fatal(err)
			}
			if err := c.setup(tr); err != nil {
				t.Fatal(err)
			}
			stop := tr.newConnectionClocks()
			finished := make(chan struct{})
			go func() {
				c.start(tr, stop)()
				close(finished)
			}()
			time.Sleep(50 * time.Millisecond)
			if err := tr.Stop(); err != nil {
				t.Fatal(err)
			}
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatal("the publish clock kept ticking after the lane stopped")
			}
		})
	}
}

// Every serverHello starts its own generation of per-connection goroutines
// and ends the previous one; Stop ends the last one too.
func TestConnectionGenerationStop(t *testing.T) {
	tr := NewTelemostTransport("", "https://telemost.yandex.ru/j/1", false, transport.DefaultConfig())
	first := tr.newConnectionClocks()
	second := tr.newConnectionClocks()
	select {
	case <-first:
	default:
		t.Fatal("a new serverHello generation did not stop the previous one")
	}
	select {
	case <-second:
		t.Fatal("the new generation was stopped before it ran")
	default:
	}
	if err := tr.BaseTransport.Start(); err != nil {
		t.Fatal(err)
	}
	if err := tr.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-second:
	default:
		t.Fatal("Stop did not end the connection generation")
	}
}

func trackCodec(t *TelemostTrack) webrtc.RTPCodecCapability {
	return webrtc.RTPCodecCapability{
		MimeType:  t.codec.MimeType,
		ClockRate: t.codec.ClockRate,
		Channels:  t.codec.Channels,
	}
}
