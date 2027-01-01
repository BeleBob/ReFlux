package vp8channel

import (
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/logger"
)

// handleIncomingFrame parses the epoch header and delivers the KCP payload to
// the plane it belongs to.
//
// ReFlux runs the channel as a pair of equal peers sharing one room (the exit
// node and its client) and has no upper-layer crypto handshake to name the
// peer's epoch (olcRTC's ConfirmPeer). The first well-formed frame carrying
// this pair's binding token latches the peer epoch; a frame from another
// epoch once the latched peer has been silent for peerRestartGrace means the
// peer restarted its media pipe (its engine rejoined and its KCP restarted
// under a new epoch): our planes restart too and follow it. The OpenFlux
// Session above authenticates the bytes; the binding token only keeps another
// pair's frames in the same room apart.
func (p *streamTransport) handleIncomingFrame(frame []byte) {
	frameToken, src, dst, ok := parseEpochHeader(frame)
	if !ok {
		logger.Debugf("vp8channel: incoming frame bad header len=%d", len(frame))
		return
	}
	if frameToken != p.bindingToken {
		logger.Debugf("vp8channel: incoming frame token mismatch got=0x%08x want=0x%08x", frameToken, p.bindingToken)
		return
	}
	kcpPayload := frame[epochHdrLen:]
	if src == p.localEpochValue() || src == (p.localEpochValue()|controlEpochFlag) {
		return // own loopback (data or control)
	}
	p.peerSeen.Store(true)
	// Drop frames addressed to a different participant. dst==0 broadcasts are
	// always accepted (bootstrap before the sender learns our epoch).
	if !p.acceptsDst(dst) {
		return
	}
	if !p.serverMode && !p.followPeerEpoch(src) {
		return
	}

	// Control-plane frames have the high bit set in the src epoch field.
	// Route them to the control plane and never mix them with bulk data.
	if src&controlEpochFlag != 0 {
		p.handleControlFrame(src, dst, kcpPayload)
		return
	}
	if packets, ok := splitDatagramBatchPayload(kcpPayload); ok {
		p.handleDatagramBatchFrame(src, packets)
		return
	}
	if payload, ok := splitDatagramPayload(kcpPayload); ok {
		p.handleDatagramFrame(src, payload)
		return
	}

	if p.serverMode {
		p.handlePeerFrame(src, kcpPayload)
		return
	}
	p.handleSinglePeerData(kcpPayload)
}

// followPeerEpoch keeps the single-peer planes on the remote epoch and says
// whether the frame belongs to the current peer and should be delivered:
//
//   - the first frame latches its epoch;
//   - a frame of the latched epoch refreshes lastPeerFrameNano;
//   - a frame from another epoch while the latched peer is still talking is
//     ignored (an old frame in flight, or another room participant with the
//     same token, which a room pair should not have);
//   - after peerRestartGrace of silence the peer has restarted its media
//     pipe: our planes restart with a fresh local epoch and follow the new
//     one.
func (p *streamTransport) followPeerEpoch(src uint32) bool {
	base := src &^ controlEpochFlag
	if !p.peerConfirmed.Load() {
		p.confirmEpoch(base)
		return true
	}
	if base == p.peerEpoch.Load() {
		p.lastPeerFrameNano.Store(time.Now().UnixNano())
		return true
	}
	last := p.lastPeerFrameNano.Load()
	if last != 0 && time.Since(time.Unix(0, last)) < p.peerRestartGrace {
		logger.Debugf("vp8channel: ignoring epoch 0x%08x while 0x%08x is latched", base, p.peerEpoch.Load())
		return false
	}
	logger.Infof("vp8channel: peer restarted its media pipe (epoch 0x%08x -> 0x%08x), restarting planes",
		p.peerEpoch.Load(), base)
	p.restartPlanes()
	p.confirmEpoch(base)
	return true
}

// acceptsDst reports whether a frame addressed to dst is for us. dst==0 is a
// broadcast (accepted by everyone, used before the sender has learned our
// epoch). Otherwise the frame must target either our data epoch or our
// control epoch (data|controlEpochFlag).
func (p *streamTransport) acceptsDst(dst uint32) bool {
	if dst == 0 {
		return true
	}
	le := p.localEpochValue()
	return dst == le || dst == (le|controlEpochFlag)
}

// handleSinglePeerData delivers the bulk KCP payload of a frame from the
// latched peer (followPeerEpoch has already accepted the epoch).
func (p *streamTransport) handleSinglePeerData(kcpPayload []byte) {
	if len(kcpPayload) == 0 {
		return
	}
	deliverKCPPayload(p.data.get(), kcpPayload)
}

// handlePeerFrame routes incoming KCP data to a per-peer KCP runtime,
// creating one on demand. Each peer epoch gets its own independent KCP
// session so multiple clients can coexist in the same room.
func (p *streamTransport) handlePeerFrame(peerEpoch uint32, kcpPayload []byte) {
	// Registering the peer even for an empty keepalive is what refreshes its
	// idle timer, so a quiet-but-live client is not swept away.
	sess := p.peerSessionFor(peerEpoch)
	if sess == nil || len(kcpPayload) == 0 {
		return
	}

	deliverKCPPayload(sess.data, kcpPayload)
}
