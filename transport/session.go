package transport

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/control"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// Session is one logical session between a client and an exit node.
type Session struct {
	mu sync.Mutex

	local            [32]byte
	peer             [32]byte
	params           PeerParameters
	remote           PeerParameters
	exit             bool
	ready            bool
	started          bool
	stopped          bool
	sequence         uint64
	highest          uint64
	window           replayWindow
	handshakeTimeout time.Duration

	helloInterval time.Duration
	restartMin    time.Duration
	restartMax    time.Duration

	keepaliveInterval time.Duration
	linkTimeout       time.Duration
	peerKeepalive     bool
	// keepaliveProbes counts the pings a client sent to learn whether its
	// exit answers them (peerKeepalive), see keepaliveLoop.
	keepaliveProbes int
	// keepaliveProbeDelay is how long after its handshake a client sends
	// the first of them: the exit is ready once our echo reaches it.
	keepaliveProbeDelay time.Duration
	noPong              bool

	// Idle pacing (see pacingLocked): after idleAfter without IPv4 either
	// way, carriers are pinged every keepaliveIdle and count as lost after
	// linkTimeoutIdle. idleAfter 0 turns it off.
	idleAfter       time.Duration
	keepaliveIdle   time.Duration
	linkTimeoutIdle time.Duration
	lastData        time.Time // the last IPv4 sent or received
	// idlePingActive (OPENFLUX_IDLE_PING_ACTIVE=1, off by default) narrows
	// idle pings to the active carrier and one next instead of every
	// carrier: see idlePingTargetsLocked. Data still wakes every carrier.
	idlePingActive bool

	// wakeOnSend (OPENFLUX_WAKE_ON_SEND=1, off by default) makes Send ask
	// the carriers below to come back (a Telemost group brings parked lanes
	// into the room) before it checks whether the session is ready, so a
	// packet that arrives while every lane is parked still wakes one. At
	// most once per wakeEvery. Only IPv4 data wakes: control and pings do
	// not.
	wakeOnSend bool
	lastWake   time.Time
	// standby (SetStandby) pauses the idle keepalive, hellos and silence
	// resets while the phone is in standby; Wake resumes them.
	standby bool

	// hello pace state (helloLoop), reset by Wake so a pending hello goes
	// out at once instead of waiting out helloBackoff/helloSlow.
	helloStarted  time.Time
	helloLastSent time.Time
	helloNow      chan struct{}

	// exitSilentAfter: a ready exit whose client has not been heard on any
	// carrier for this long resets the session (keepaliveLoop), so it stops
	// pinging dead carriers and takes a fresh handshake; longer than the
	// client's idle keepalive (keepaliveIdle, 25 s) so a sleeping phone is
	// not reset. 0 turns it off.
	exitSilentAfter time.Duration
	// pingSilentCap: a carrier the peer has been silent on for this long is
	// no longer pinged (pingQuiet); heard from again, it comes back. 0 turns
	// it off.
	pingSilentCap time.Duration

	// clock is the time source for pacing and timestamps; nil is time.Now.
	// Tests set it to advance time without sleeping.
	clock func() time.Time

	// One-way carriers, see session_answer.go. 0 turns a rule off.
	peerDataWindow       time.Duration
	unansweredAfter      time.Duration
	probeUnansweredAfter time.Duration
	// Carriers that deliver little, see session_loss.go. lossyAbove 0 turns
	// the rule off.
	lossyAbove float64
	lossyFor   time.Duration

	// The fast rule and the recovery hysteresis, see session_loss.go.
	lossyFastFor    time.Duration
	lossyRecoverFor time.Duration
	lossyCooldown   time.Duration

	followed    string    // the carriers last reported as the client's
	activeSince time.Time // when IPv4 resumed after an idle spell
	// peerHeard: the last time anything came from the peer on any carrier
	// (PeerHeard). Not cleared when a carrier is marked stalled.
	peerHeard time.Time
	// usageAll: the whole session was announced as in use (UsageNotifier) at
	// its first IPv4 packet, not only the carrier that packet went through.
	usageAll bool
	// otherSession: the last time a client got a frame from its exit for
	// a session it is not in (challenge mismatch).
	otherSession time.Time

	candidate     *candidatePeer
	candidateLast time.Time
	nudgeLast     time.Time // the last hello an exit sent to a peer that spoke out of turn

	links map[string]*transportLink
	order []string
	// placement spreads flows over carriers of equal priority (flowplace.go).
	placement flowPlacement

	dataCallback    func([]byte)
	controlCallback ControlHandler

	done chan struct{}
	once sync.Once
	wg   sync.WaitGroup

	// Counters for diagnostics.
	cntHelloSent   atomic.Uint64
	cntHelloRecv   atomic.Uint64
	cntHelloAccept atomic.Uint64
	cntHelloReject atomic.Uint64
	cntDataSent    atomic.Uint64
	cntDataRecv    atomic.Uint64
	cntDataDrop    atomic.Uint64
	cntCtrlSent    atomic.Uint64
	cntCtrlRecv    atomic.Uint64
	cntDecodeErr   atomic.Uint64
	cntUnknownKind atomic.Uint64

	// Classic fallback, see SetClassic.
	classic      ClassicMode
	classicCodec string
	classicLink  *transportLink // exit: the carrier a classic client was last heard on
	classicSeen  bool           // client: the exit answered in classic mode
	classicSince time.Time      // client: when data started going out classic
	alternates   []string       // KDF contexts the peer may derive instead, see KDFContexts

	cntClassicSent atomic.Uint64
	cntClassicRecv atomic.Uint64
	cntClassicDrop atomic.Uint64
}

// ClassicMode is how a Session treats peers of the classic (pre-Session)
// layering.
type ClassicMode int

const (
	// ClassicOff: Session peers only (--negotiate, and every exit that was
	// configured as a Session). Classic frames are dropped with a log line.
	ClassicOff ClassicMode = iota
	// ClassicFallback (client, one carrier): until the exit answers the
	// Session handshake, IPv4 goes out in the classic layering, so an exit
	// that predates Session, or runs classic, still works; the client keeps
	// offering the handshake and switches to the Session once answered.
	ClassicFallback
	// ClassicAccept (exit configured classic): the exit also serves
	// classic clients, as long as no Session client is active. Session
	// clients get a Session, so an updated client never runs classic.
	ClassicAccept
)

// classicWait is how long a client with classic fallback waits for the
// Session handshake before letting data go out classic.
const classicWait = 3 * time.Second

type candidatePeer struct {
	sender  [32]byte
	local   [32]byte
	expires time.Time
}

const (
	candidateTTL      = 20 * time.Second
	candidateInterval = time.Second
)

type transportLink struct {
	name      string
	raw       Transport
	demux     *frameDemux
	encrypted *EncryptedTransport
	batched   *BatchedTransport
	priority  int

	// The classic pipeline on the same carrier, nil unless SetClassic:
	// classicEnc(classicCodec(classic side of demux)).
	classicEnc   *EncryptedTransport
	classicCodec *CodecTransport
	classicHeard time.Time

	started   bool
	lastHeard time.Time
	dead      bool

	// See session_answer.go.
	dataHeard time.Time // the last IPv4 from the peer on this carrier
	pongHeard time.Time // the last LinkPong on it
	sendWait  time.Time // the first IPv4 sent since the peer last answered
	probed    bool      // pinged since sendWait

	// See session_loss.go: what the loss rule remembers about this carrier.
	lossy lossState
}

// SetClassic lets this Session also speak the classic layering: a client
// falls back to it while the exit does not answer the handshake
// (ClassicFallback), an exit serves classic clients (ClassicAccept). codec is
// the preferred classic framing (CodecBatched or CodecLegacy); the other one
// is accepted too and tried when the peer stays silent. Call before
// AddTransport.
func (s *Session) SetClassic(codec string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.exit {
		s.classic = ClassicAccept
	} else {
		s.classic = ClassicFallback
	}
	s.classicCodec = codec
	utils.Debugf("[SESSION] classic mode: %s (preferred codec %s)", s.classic, codecName(codec != CodecLegacy))
}

func (m ClassicMode) String() string {
	switch m {
	case ClassicFallback:
		return "fallback"
	case ClassicAccept:
		return "accept"
	}
	return "off"
}

// SetAlternateContexts gives every carrier, present and future, the KDF
// contexts the peer may derive its keys from instead of this side's (see
// KDFContexts and EncryptedTransport).
func (s *Session) SetAlternateContexts(contexts []string) {
	s.mu.Lock()
	s.alternates = append(s.alternates, contexts...)
	links := make([]*transportLink, 0, len(s.links))
	for _, l := range s.links {
		links = append(links, l)
	}
	s.mu.Unlock()
	for _, l := range links {
		l.encrypted.SetAlternateContexts(contexts)
	}
}

// SetAlternateSecrets gives every carrier the secret a rotation replaced:
// packets under it still open, while answers keep the current secret once the
// peer has been heard on it (see EncryptedTransport.SetAlternateSecrets).
func (s *Session) SetAlternateSecrets(secrets []string) {
	s.mu.Lock()
	links := make([]*transportLink, 0, len(s.links))
	for _, l := range s.links {
		links = append(links, l)
	}
	s.mu.Unlock()
	for _, l := range links {
		if err := l.encrypted.SetAlternateSecrets(secrets); err != nil {
			utils.Debugf("[CRYPTO] previous secret for %q: %v", l.name, err)
		}
	}
}

// newLink builds a carrier's pipelines: the Session's
// batched(encrypted(session side)) and, with classic mode on, the classic
// encrypted(codec(classic side)) sharing its keys.
func (s *Session) newLink(name string, raw Transport, secret, context string, priority int) (*transportLink, error) {
	d := newFrameDemux(raw, name)
	enc, err := NewEncryptedTransport(d.side(true), secret, context, s.exit)
	if err != nil {
		return nil, fmt.Errorf("session: wrap %q: %w", name, err)
	}
	s.mu.Lock()
	alternates := append([]string(nil), s.alternates...)
	classic, codec := s.classic, s.classicCodec
	s.mu.Unlock()
	enc.SetAlternateContexts(alternates)
	batchHint := 0
	if h, ok := raw.(BatchSizeHinter); ok {
		batchHint = h.PreferredBatchBytes()
	}
	link := &transportLink{
		name:      name,
		raw:       raw,
		demux:     d,
		encrypted: enc,
		batched:   NewBatchedTransport(enc, batchHint),
		priority:  priority,
	}
	if classic != ClassicOff {
		link.classicCodec = NewCodecTransport(d.side(false), codec, !s.exit)
		link.classicEnc = enc.SharingKeys(link.classicCodec)
	}
	// A carrier that refuses big frames (Mail.ru since 2026-10-12) gets
	// batches that fit.
	if budget := batchBudget(raw); budget > 0 {
		link.batched.LimitFrame(budget)
		if link.classicCodec != nil {
			link.classicCodec.LimitFrame(budget)
		}
	}
	// One that limits how often it sends (Mail.ru since 2026-10-14) gets
	// batches that wait for it, so it sends fewer and fuller frames.
	if p := pacerOf(raw); p != nil {
		link.batched.Pace(p)
		if link.classicCodec != nil {
			link.classicCodec.Pace(p)
		}
	}
	return link, nil
}

func NewSession(p PeerParameters, exit bool) (*Session, error) {
	if !validParameters(p) {
		return nil, errors.New("session requires IPv4/TCP and a packet limit from 1280 to 65000")
	}
	s := &Session{
		params:           p,
		exit:             exit,
		links:            make(map[string]*transportLink),
		done:             make(chan struct{}),
		handshakeTimeout: 20 * time.Second,
		helloInterval:    250 * time.Millisecond,
		restartMin:       time.Second,
		restartMax:       30 * time.Second,

		keepaliveInterval:   10 * time.Second,
		linkTimeout:         30 * time.Second,
		keepaliveProbeDelay: 2 * time.Second,

		idleAfter:       time.Minute,
		keepaliveIdle:   25 * time.Second,
		linkTimeoutIdle: 80 * time.Second,
		idlePingActive:  os.Getenv("OPENFLUX_IDLE_PING_ACTIVE") == "1",
		wakeOnSend:      os.Getenv("OPENFLUX_WAKE_ON_SEND") == "1",
		helloNow:        make(chan struct{}, 1),

		exitSilentAfter: 2 * time.Minute,
		pingSilentCap:   5 * time.Minute,

		peerDataWindow:       10 * time.Second,
		unansweredAfter:      8 * time.Second,
		probeUnansweredAfter: 3 * time.Second,

		lossyAbove:      lossyAbove,
		lossyFor:        lossyFor,
		lossyFastFor:    lossyFastFor,
		lossyRecoverFor: lossyRecoverFor,
		lossyCooldown:   lossyCooldown,
	}
	if _, err := rand.Read(s.local[:]); err != nil {
		return nil, err
	}
	side := "CLIENT"
	if exit {
		side = "EXIT"
	}
	utils.Debugf("[SESSION] created side=%s local=%s params.caps=0x%x params.maxPacket=%d",
		side, shortID(s.local), p.Capabilities, p.MaxPacketSize)
	return s, nil
}

// now returns the session's time source: time.Now unless a test set clock.
func (s *Session) now() time.Time {
	if s.clock != nil {
		return s.clock()
	}
	return time.Now()
}

func validParameters(p PeerParameters) bool {
	const allowed = control.CapabilityIPv4 | control.CapabilityTCP |
		control.CapabilityUDP | control.CapabilityICMPErrors
	return p.Capabilities&^allowed == 0 &&
		p.Capabilities&(control.CapabilityIPv4|control.CapabilityTCP) ==
			control.CapabilityIPv4|control.CapabilityTCP &&
		p.MaxPacketSize >= 1280 && p.MaxPacketSize <= MaxNegotiatedPacket
}

func (s *Session) AddTransport(name string, raw Transport, secret, context string, priority int) error {
	if raw == nil {
		return errors.New("session: nil transport")
	}
	if name == "" {
		return errors.New("session: empty transport name")
	}

	s.mu.Lock()
	if s.started {
		s.mu.Unlock()
		return errors.New("session: cannot add transport after Start")
	}
	if _, exists := s.links[name]; exists {
		s.mu.Unlock()
		return fmt.Errorf("session: transport %q already added", name)
	}
	s.mu.Unlock()

	link, err := s.newLink(name, raw, secret, context, priority)
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.links[name] = link
	s.order = insertByPriority(s.order, name, link.priority, s.links)
	s.noteWakeCarrierLocked(raw)
	s.mu.Unlock()
	utils.Debugf("[SESSION] AddTransport name=%q type=%T priority=%d", name, raw, priority)
	return nil
}

func (s *Session) RemoveTransport(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	link, ok := s.links[name]
	if !ok {
		return fmt.Errorf("session: transport %q not found", name)
	}
	delete(s.links, name)
	s.order = dropFromOrder(s.order, name)
	_ = link.batched.Stop()
	return nil
}

// ReplaceTransport hot-swaps the carrier named `name` for a freshly built one
// - a transport reloaded from an updated .flux - without disturbing the rest
// of the session: the handshake, the other carriers and the packet flow all
// stay up, and only this one link blinks while it reconnects. The new
// transport is built first, so a build failure leaves the running link
// untouched; only then is the old link torn down (its raw transport Stop()ed
// through the demux→enc→batched chain) and the new one started in its place,
// supervised into the background if it does not come up at once. Unlike
// AddTransport it is meant to run on a started session. If no carrier by that
// name exists it just adds the new one.
func (s *Session) ReplaceTransport(name string, raw Transport, secret, context string, priority int) error {
	if raw == nil {
		return errors.New("session: nil transport")
	}
	if name == "" {
		return errors.New("session: empty transport name")
	}
	link, err := s.newLink(name, raw, secret, context, priority)
	if err != nil {
		return err
	}

	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		link.stop()
		return errors.New("session: stopped")
	}
	old := s.links[name]
	started := s.started
	s.links[name] = link
	s.order = dropFromOrder(s.order, name)
	s.order = insertByPriority(s.order, name, priority, s.links)
	s.noteWakeCarrierLocked(raw)
	s.mu.Unlock()

	// Tear the old pipeline down after the new link is in place, so a packet
	// arriving mid-swap is never routed to a half-stopped carrier.
	if old != nil {
		old.stop()
	}

	if !started {
		return nil // Start() will bring it up with the rest
	}
	if err := s.startLink(link); err != nil {
		utils.Infof("[SESSION] replaced carrier %q did not start: %v; retrying in the background", name, err)
		s.superviseLink(link)
	} else {
		utils.Infof("[SESSION] carrier %q hot-swapped to a new build", name)
	}
	return nil
}

func dropFromOrder(order []string, name string) []string {
	for i, n := range order {
		if n == name {
			return append(order[:i], order[i+1:]...)
		}
	}
	return order
}

func insertByPriority(order []string, name string, priority int, links map[string]*transportLink) []string {
	pos := len(order)
	for i, n := range order {
		if links[n].priority < priority {
			pos = i
			break
		}
	}
	out := make([]string, 0, len(order)+1)
	out = append(out, order[:pos]...)
	out = append(out, name)
	out = append(out, order[pos:]...)
	return out
}

func (s *Session) Start() error {
	s.mu.Lock()
	if s.stopped || s.started {
		s.mu.Unlock()
		return errors.New("session already started or stopped")
	}
	if len(s.order) == 0 {
		s.mu.Unlock()
		return errors.New("session: no transports added")
	}
	s.started = true
	links := make([]*transportLink, 0, len(s.order))
	for _, name := range s.order {
		links = append(links, s.links[name])
	}
	exit := s.exit
	timeout := s.handshakeTimeout
	local := s.local
	order := append([]string(nil), s.order...)
	if s.classic == ClassicFallback && len(links) != 1 {
		// A classic exit has exactly one carrier; several can only mean a
		// Session exit.
		utils.Debugf("[SESSION] classic fallback off: %d carriers (a classic exit has one)", len(links))
		s.classic = ClassicOff
		for _, l := range links {
			l.classicEnc, l.classicCodec = nil, nil
		}
	}
	classic := s.classic
	s.mu.Unlock()

	role := "client"
	if exit {
		role = "exit"
	}
	utils.Debugf("[SESSION] Start role=%s timeout=%v local=%s transports=%v classic=%s",
		role, timeout, shortID(local), order, classic)

	// Start every carrier in parallel: a slow Start (e.g. Telemost doing its
	// HTTP setup) must not hold back the others or the handshake.
	for _, link := range links {
		s.wg.Add(1)
		go func(link *transportLink) {
			defer s.wg.Done()
			if err := s.startLink(link); err != nil {
				utils.Infof("[SESSION] carrier %q failed to start: %v; retrying in the background", link.name, err)
				s.superviseLink(link)
			} else {
				utils.Debugf("[SESSION] transport %q started (priority=%d)", link.name, link.priority)
			}
		}(link)
	}
	s.wg.Add(1)
	go s.keepaliveLoop()
	if exit {
		utils.Debugf("[SESSION] exit: Start returning, waiting for a client")
		return nil
	}

	s.wg.Add(1)
	go s.helloLoop()

	if classic == ClassicFallback {
		wait := min(classicWait, timeout)
		if err := s.waitReady(wait); err == nil {
			s.logHandshake()
			return nil
		}
		s.mu.Lock()
		stopped := s.stopped
		if !stopped && !s.ready {
			s.classicSince = s.now()
		}
		s.mu.Unlock()
		if stopped {
			return errors.New("session: stopped")
		}
		utils.Infof("[SESSION] no Session handshake from the exit within %v on %q: sending in classic mode meanwhile; "+
			"switching to the Session as soon as the exit answers", wait, order[0])
		return nil
	}

	utils.Debugf("[SESSION] client: waiting for handshake (timeout=%v)", timeout)
	if err := s.waitReady(timeout); err != nil {
		utils.Debugf("[SESSION] handshake FAILED after %v: %v", timeout, err)
		s.dumpDiagnostics("handshake-failure")
		_ = s.Stop()
		return fmt.Errorf("session: handshake failed: %w", err)
	}

	s.logHandshake()
	return nil
}

func (s *Session) logHandshake() {
	s.mu.Lock()
	peer := s.peer
	remote := s.remote
	s.mu.Unlock()
	utils.Debugf("[SESSION] handshake OK: peer=%s caps=0x%x maxPacket=%d",
		shortID(peer), remote.Capabilities, remote.MaxPacketSize)
	s.dumpDiagnostics("handshake-success")
}

func (s *Session) dumpDiagnostics(why string) {
	utils.Debugf("[SESSION-DIAG] reason=%s", why)
	utils.Debugf("[SESSION-DIAG] helloSent=%d helloRecv=%d helloAccept=%d helloReject=%d",
		s.cntHelloSent.Load(), s.cntHelloRecv.Load(), s.cntHelloAccept.Load(), s.cntHelloReject.Load())
	utils.Debugf("[SESSION-DIAG] dataSent=%d dataRecv=%d dataDrop=%d",
		s.cntDataSent.Load(), s.cntDataRecv.Load(), s.cntDataDrop.Load())
	utils.Debugf("[SESSION-DIAG] ctrlSent=%d ctrlRecv=%d decodeErr=%d unknownKind=%d",
		s.cntCtrlSent.Load(), s.cntCtrlRecv.Load(), s.cntDecodeErr.Load(), s.cntUnknownKind.Load())
	s.mu.Lock()
	for name, l := range s.links {
		utils.Debugf("[SESSION-DIAG] link=%q started=%v dead=%v lastHeard=%v raw.IsConnected=%v",
			name, l.started, l.dead, s.now().Sub(l.lastHeard).Round(time.Millisecond), l.raw.IsConnected())
		if l.encrypted != nil {
			so, se, ro, rf, rr, bh, bl := l.encrypted.CryptoStats()
			utils.Debugf("[SESSION-DIAG]   crypto link=%q sendOK=%d sendErr=%d recvOK=%d recvFail=%d recvReplay=%d badHdr=%d badLen=%d ctx=%q",
				name, so, se, ro, rf, rr, bh, bl, l.encrypted.Context())
		}
		if l.classicCodec != nil {
			utils.Debugf("[SESSION-DIAG]   classic link=%q codec=%s heard=%v", name, l.classicCodec.Current(), !l.classicHeard.IsZero())
		}
	}
	utils.Debugf("[SESSION-DIAG] classic mode=%s sent=%d recv=%d drop=%d", s.classic, s.cntClassicSent.Load(), s.cntClassicRecv.Load(), s.cntClassicDrop.Load())
	s.mu.Unlock()
	if why != "handshake-success" {
		utils.Infof("[SESSION] handshake not complete (%s): %s", why, s.diagnose())
	}
}

// diagnose names the likeliest reason the exit has not answered the
// handshake, from what did arrive on the carriers.
func (s *Session) diagnose() string {
	s.mu.Lock()
	var recv, ok, fail uint64
	connected := false
	for _, l := range s.links {
		recv += l.raw.Stats().PacketsRecv
		connected = connected || l.raw.IsConnected()
		if l.encrypted != nil {
			_, _, ro, rf, _, _, _ := l.encrypted.CryptoStats()
			ok += ro
			fail += rf
		}
	}
	classicHeard := s.classicSeen
	s.mu.Unlock()
	hellos := s.cntHelloRecv.Load()
	switch {
	case !connected:
		return "no carrier is connected on this side (document unreachable, captcha, or network)"
	case classicHeard:
		return "the exit answers in classic mode only (an old or classic exit); traffic flows classic"
	case recv == 0:
		return "nothing arrived from the exit on any carrier: it is not running, uses another document/room, or is on another carrier"
	case ok == 0 && fail > 0:
		return "packets arrived but none decrypted under any KDF context: the encryption key differs from the exit's"
	case ok > 0 && hellos == 0:
		return "packets decrypted but none was a Session hello: the exit runs classic mode"
	}
	return fmt.Sprintf("%d frames arrived, %d decrypted, %d hellos; see [SESSION-DIAG] at -dd", recv, ok, hellos)
}

func (s *Session) startLink(link *transportLink) error {
	// Wire the receive chain before the carrier starts: a listener bound in
	// Start can accept a peer at once, and a frame arriving before the chain
	// is in place is dropped silently - the peer's first hello, on a fresh
	// node, gone for good.
	link.batched.Receive(func(p []byte) { s.receive(link, p) })
	if err := link.batched.Start(); err != nil {
		return err
	}
	if link.classicCodec != nil {
		if err := link.classicCodec.Start(); err != nil {
			utils.Debugf("[SESSION] %q classic pipeline: %v", link.name, err)
		} else {
			link.classicEnc.Receive(func(p []byte) { s.receiveClassic(link, p) })
		}
	}

	s.mu.Lock()
	stopped := s.stopped
	ready := s.ready
	if !stopped {
		link.started = true
	}
	s.mu.Unlock()
	if stopped {
		link.stop()
		return errors.New("session stopped")
	}
	// A carrier that comes up in an established session (e.g. once a check
	// was passed) is probed at once: the pong marks it heard, instead of it
	// waiting for the next keepalive tick.
	if ready {
		go func() { _ = s.sendControlVia(link, control.SubtypeLinkPing, nil) }()
	}
	return nil
}

func (s *Session) superviseLink(link *transportLink) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		delay := s.restartMin
		attempt := 0
		for {
			select {
			case <-s.done:
				return
			case <-time.After(delay):
			}
			s.mu.Lock()
			current := s.links[link.name] == link
			s.mu.Unlock()
			if !current {
				return
			}
			attempt++
			err := s.startLink(link)
			if err == nil {
				utils.Infof("[SESSION] carrier %q up after %d retries", link.name, attempt)
				return
			}
			utils.Debugf("[SESSION] transport %q start retry #%d: %v", link.name, attempt, err)
			if utils.Throttled("session.restart."+link.name, 2*time.Minute) {
				utils.Infof("[SESSION] carrier %q still not up after %d retries: %v", link.name, attempt, err)
			}
			if delay *= 2; delay > s.restartMax {
				delay = s.restartMax
			}
		}
	}()
}

// helloBackoff is when the hello pace drops from helloInterval to
// helloSlow; an exit proven classic gets one every helloClassic.
const (
	helloBackoff = 20 * time.Second
	helloSlow    = 2 * time.Second
	helloClassic = 10 * time.Second
)

// sessionWakeEvery is the least gap between two wakes asked by Session.Send.
const sessionWakeEvery = time.Second

func (s *Session) helloLoop() {
	defer s.wg.Done()
	tick := time.NewTicker(s.helloInterval)
	defer tick.Stop()
	s.mu.Lock()
	if s.helloStarted.IsZero() {
		s.helloStarted = s.now()
	}
	s.mu.Unlock()
	attempt := 0
	for {
		select {
		case <-s.done:
			return
		case <-tick.C:
		case <-s.helloNow:
		}
		names, ready, local, peer := s.helloOnce()
		if !ready && len(names) > 0 {
			attempt++
			if attempt == 1 || attempt%20 == 0 {
				utils.Debugf("[SESSION] hello #%d via %v (local=%s peer=%s)",
					attempt, names, shortID(local), shortID(peer))
			}
		}
		for _, name := range names {
			if err := s.helloVia(name); err != nil {
				utils.Debugf("[SESSION] hello via %q: %v", name, err)
			}
		}
		if attempt == 80 && !ready {
			attempt++
			s.dumpDiagnostics("handshake-slow")
		}
	}
}

// helloOnce decides whether this tick sends hellos and updates the pace. A
// wake reset helloStarted and helloLastSent, so a pending hello goes out on
// the next call whatever the pace had backed off to; standby sends none.
func (s *Session) helloOnce() (names []string, ready bool, local, peer [32]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	if s.helloStarted.IsZero() {
		s.helloStarted = now
	}
	ready = s.ready
	local, peer = s.local, s.peer
	if s.standby {
		return nil, ready, local, peer
	}
	pace := s.helloInterval
	if now.Sub(s.helloStarted) > helloBackoff {
		pace = max(pace, helloSlow)
	}
	if s.classicSeen {
		pace = max(pace, helloClassic)
	}
	if !ready && (s.helloLastSent.IsZero() || now.Sub(s.helloLastSent) >= pace) {
		for _, name := range s.order {
			if s.links[name].started {
				names = append(names, name)
			}
		}
		if len(names) > 0 {
			s.helloLastSent = now
		}
	}
	if ready {
		s.helloStarted = now
	}
	return names, ready, local, peer
}

// Wake asks the session's carriers to come back now (a parked Telemost lane
// rejoins the room) and resets the hello pace so a pending handshake goes
// out at once. It also leaves standby. It does not block: a lane that has
// to join again and the handshake take as long as they take, and the first
// packets may be lost until then (TCP retries them).
func (s *Session) Wake() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.standby = false
	s.resetHelloPaceLocked()
	wakers := s.collectWakersLocked()
	s.mu.Unlock()
	for _, w := range wakers {
		w.Wake()
	}
	s.pokeHello()
}

// SetStandby holds off idle keepalive pings, hellos and silence-timeout
// resets while the phone is in standby (screen off, network asleep), so the
// session does not fail over or reset on a silence it could not avoid and
// the app can keep reporting CONNECTED. Wake (or SetStandby(false)) resumes
// them; a silence longer than the timeout is then seen as usual and a fresh
// handshake follows at once.
func (s *Session) SetStandby(on bool) {
	s.mu.Lock()
	s.standby = on
	s.mu.Unlock()
}

// wakeLocked collects the carriers that can be asked to wake. Caller holds s.mu.
func (s *Session) collectWakersLocked() []Waker {
	var out []Waker
	for _, name := range s.order {
		l := s.links[name]
		if l == nil || !l.started {
			continue
		}
		if w, ok := l.raw.(Waker); ok {
			out = append(out, w)
		}
	}
	return out
}

// resetHelloPaceLocked makes a pending hello due on the next helloLoop step.
// Caller holds s.mu.
func (s *Session) resetHelloPaceLocked() {
	s.helloStarted = s.now()
	s.helloLastSent = time.Time{}
}

func (s *Session) pokeHello() {
	if s.helloNow == nil {
		return
	}
	select {
	case s.helloNow <- struct{}{}:
	default:
	}
}

// noteWakeCarrierLocked turns wake-on-send on for a carrier that says it may
// park its last lane (WakeOnDataer): without a wake its parked tunnel would
// refuse every packet forever with OPENFLUX_WAKE_ON_SEND off. Caller holds s.mu.
func (s *Session) noteWakeCarrierLocked(raw Transport) {
	if s.wakeOnSend {
		return
	}
	if w, ok := raw.(WakeOnDataer); ok && w.WakeOnData() {
		s.wakeOnSend = true
		utils.Infof("[SESSION] %T may park its last lane: wake-on-send enabled", raw)
	}
}

// Stopped reports whether Stop has run.
func (s *Session) Stopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}

// maybeWake wakes the carriers for an IPv4 Send at most once per
// sessionWakeEvery. The rate limit keeps a burst of packets from waking the
// lanes and resetting the hello pace on every one.
func (s *Session) maybeWake() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	now := s.now()
	if !s.lastWake.IsZero() && now.Sub(s.lastWake) < sessionWakeEvery {
		s.mu.Unlock()
		return
	}
	s.lastWake = now
	s.resetHelloPaceLocked()
	wakers := s.collectWakersLocked()
	s.mu.Unlock()
	for _, w := range wakers {
		w.Wake()
	}
	s.pokeHello()
}

// keepaliveProbeMax is how many keepalive ticks a client pings every carrier
// to learn whether its exit answers pings (keepaliveLoop).
const keepaliveProbeMax = 3

func (s *Session) keepaliveLoop() {
	defer s.wg.Done()
	tick := time.NewTicker(s.keepaliveInterval)
	defer tick.Stop()
	for {
		select {
		case <-s.done:
			return
		case <-tick.C:
		}
		s.mu.Lock()
		if s.standby {
			s.mu.Unlock()
			continue
		}
		now := s.now()
		s.sampleLossLocked(now)
		ping, timeout := s.pacingLocked(now)
		if !s.exit && s.ready {
			bound := timeout
			if !s.peerKeepalive {
				// A peer that has not answered a single ping either predates
				// keepalive (its silence in idle is normal, so wait longer
				// before giving up on it) or the session is too young to have
				// pinged yet. Waiting forever is the one thing it must not
				// mean: a node restarted under such a client used to leave it
				// a zombie, helloing into a session the node would never
				// answer, with no way out but a client restart.
				bound = 6 * timeout
			}
			if s.peerSilentForLocked(now, bound) {
				s.resetLocked()
				utils.Infof("[SESSION] exit silent on every carrier for %v: handshaking again", bound)
			} else if s.otherSession.After(s.peerHeard) && s.peerSilentForLocked(now, timeout) {
				// The exit talks, only not to this session: the client took a
				// challenge the exit had dropped (it came late). Silence alone
				// would not tell a client that does not know yet whether its
				// exit answers pings.
				s.resetLocked()
				utils.Infof("[SESSION] the exit answers for another session for %v: handshaking again", timeout)
			}
		} else if s.exit && s.ready && s.peerSilentForLocked(now, s.exitSilentAfter) {
			// The client is gone (a phone that vanished keeps the exit
			// sending pings into dead carriers for hours, each one a new
			// piece on a striped carrier). Drop the session and wait for a
			// fresh handshake: Send then returns ErrNegotiationPending and
			// no pings go out until a new hello arrives.
			s.resetLocked()
			utils.Infof("[SESSION] the client has been silent on every carrier for %v: resetting the session, waiting for a new handshake", s.exitSilentAfter)
		}
		// A client learns that its exit answers pings from the first
		// pong, and only then takes the exit's silence for a restart.
		// Pings go only to quiet carriers, so under steady traffic none
		// went out: a client in use never learned it, and when its exit
		// restarted it kept sending into the old session for good. Until
		// it knows, it pings every carrier on the first ticks whatever
		// the traffic; an exit that never answers costs keepaliveProbeMax
		// pings.
		if !s.exit && s.ready && !s.peerKeepalive && s.keepaliveProbes < keepaliveProbeMax {
			s.keepaliveProbes++
			ping = 0
		}
		s.mu.Unlock()
		s.pingQuiet(ping)
	}
}

// pingQuiet pings every carrier the peer has not been heard on for quiet.
func (s *Session) pingQuiet(quiet time.Duration) {
	var links []*transportLink
	s.mu.Lock()
	if s.ready {
		links = s.pingTargetsLocked(s.now(), quiet)
	}
	s.mu.Unlock()
	for _, l := range links {
		if err := s.sendControlVia(l, control.SubtypeLinkPing, nil); err != nil {
			utils.Debugf("[SESSION] LinkPing via %q: %v", l.name, err)
		} else {
			utils.Debugf("[SESSION] LinkPing -> %q", l.name)
		}
	}
}

// pingTargetsLocked returns the carriers pingQuiet pings at now: every
// started carrier the peer has not been heard on for quiet (or left for not
// answering). In idle with idlePingActive on it narrows that set to the
// active carrier and one next (idlePingTargetsLocked). Caller holds s.mu.
func (s *Session) pingTargetsLocked(now time.Time, quiet time.Duration) []*transportLink {
	var links []*transportLink
	for _, name := range s.order {
		l := s.links[name]
		// A carrier left for not answering (session_answer.go) is
		// pinged too: only a pong brings it back.
		if !l.started || l.dead || (now.Sub(l.lastHeard) < quiet && !s.unansweredLocked(l, now)) {
			continue
		}
		// A carrier the peer has been silent on for a long time is
		// not fed more pings: on a striped carrier each one is a new
		// piece, and a far end that is gone gives each one up
		// (gaveUp) for hours. The peer's own packets bring it back;
		// a carrier never heard from yet is still probed.
		if s.pingSilentCap > 0 && !l.lastHeard.IsZero() && now.Sub(l.lastHeard) >= s.pingSilentCap {
			continue
		}
		links = append(links, l)
	}
	if s.idlePingActive && quiet == s.keepaliveIdle && s.idleLocked(now) {
		links = s.idlePingTargetsLocked(now, links)
	}
	return links
}

// idlePingTargetsLocked narrows the carriers of an idle ping. A phone's
// radio wakes for every ping relayed to the peer, and pinging every carrier
// of a striped set in idle is a constant trickle of frames for nothing. The
// active carrier is the first one the peer was heard on within linkTimeout
// (IPv4 or a pong) or, when none was, the first of the highest-priority
// group; it and the next carrier in priority order are pinged, so a failover
// target is already known to work when the active one fails. If the peer has
// not been heard on any carrier for linkTimeoutIdle, every carrier is pinged
// again until one answers. Caller holds s.mu.
func (s *Session) idlePingTargetsLocked(now time.Time, links []*transportLink) []*transportLink {
	if len(links) <= 2 {
		return links
	}
	if s.linkTimeoutIdle > 0 && (s.peerHeard.IsZero() || now.Sub(s.peerHeard) >= s.linkTimeoutIdle) {
		return links
	}
	active := 0
	for i, l := range links {
		if s.linkTimeout > 0 && now.Sub(l.lastHeard) < s.linkTimeout {
			active = i
			break
		}
	}
	next := active + 1
	if next >= len(links) {
		next = 0
	}
	if next == active {
		return links[:1]
	}
	return []*transportLink{links[active], links[next]}
}

// pacingLocked returns how long a carrier may stay quiet before it is
// pinged, and how long silent before it counts as lost. With no IPv4 for
// idleAfter the session is idle: pings every keepaliveIdle instead of
// keepaliveInterval, so a phone's radio can sleep between them (each one
// is relayed to the peer, which answers). Nobody waits on a failover then,
// so a lost carrier may take linkTimeoutIdle to notice. When IPv4 resumes,
// the quiet carriers are pinged at once (markDataLocked) and keep the idle
// timeout for one linkTimeout more: a carrier last heard in the idle pace
// gets a full timeout to answer before it is taken for lost, instead of
// failing over or handshaking again on the first packet.
// Caller holds s.mu.
func (s *Session) pacingLocked(now time.Time) (ping, timeout time.Duration) {
	switch {
	case s.idleLocked(now):
		return s.keepaliveIdle, s.linkTimeoutIdle
	case s.idleAfter > 0 && now.Sub(s.activeSince) < s.linkTimeout:
		return s.keepaliveInterval, s.linkTimeoutIdle
	}
	return s.keepaliveInterval, s.linkTimeout
}

// idleLocked: no IPv4 either way for idleAfter. Caller holds s.mu.
func (s *Session) idleLocked(now time.Time) bool {
	return s.idleAfter > 0 && now.Sub(s.lastData) >= s.idleAfter
}

// markDataLocked notes IPv4 sent or received. It reports whether the
// session was idle until now: the caller then pings the quiet carriers
// (pingQuiet with keepaliveInterval) outside the lock. Caller holds s.mu.
func (s *Session) markDataLocked(now time.Time) (woke bool) {
	woke = s.idleLocked(now)
	if woke {
		s.activeSince = now
	}
	s.lastData = now
	return woke
}

// peerSilentForLocked reports whether the peer has been heard on no carrier
// for at least silence. Caller holds s.mu.
func (s *Session) peerSilentForLocked(now time.Time, silence time.Duration) bool {
	if silence <= 0 {
		return false
	}
	for _, l := range s.links {
		if now.Sub(l.lastHeard) < silence {
			return false
		}
	}
	return true
}

func (s *Session) resetLocked() {
	s.ready = false
	s.peer = [32]byte{}
	s.remote = PeerParameters{}
	s.sequence, s.highest, s.window = 0, 0, replayWindow{}
	s.peerKeepalive = false
	s.keepaliveProbes = 0
	s.usageAll = false
	s.candidate = nil
	if _, err := rand.Read(s.local[:]); err != nil {
		utils.Debugf("[SESSION] new challenge: %v", err)
	}
}

func (s *Session) waitReady(timeout time.Duration) error {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	lastLog := s.now()
	for !s.handshakeDone() {
		select {
		case <-s.done:
			return errors.New("session stopped")
		case <-timer.C:
			return errors.New("handshake timed out")
		case <-tick.C:
			if s.now().Sub(lastLog) >= 5*time.Second {
				s.mu.Lock()
				state := "waiting"
				if s.ready {
					state = "ready-but-no-live-link"
				}
				s.mu.Unlock()
				utils.Debugf("[SESSION] handshake still pending (%s)", state)
				lastLog = s.now()
			}
		}
	}
	return nil
}

func (s *Session) Stop() error {
	s.once.Do(func() {
		s.mu.Lock()
		s.stopped = true
		s.ready = false
		close(s.done)
		links := make([]*transportLink, 0, len(s.links))
		for _, l := range s.links {
			links = append(links, l)
		}
		s.mu.Unlock()
		for _, l := range links {
			l.stop()
		}
	})
	s.wg.Wait()
	return nil
}

// stop takes down the carrier once: the batched wrapper stops it through
// the encryption layer and the demux, the classic pipeline only its own
// queue.
func (l *transportLink) stop() {
	if l.classicCodec != nil {
		_ = l.classicCodec.Stop()
	}
	_ = l.batched.Stop()
}

func (s *Session) IsConnected() bool {
	s.mu.Lock()
	ready := s.ready && !s.stopped
	classic := s.classicConnectedLocked()
	s.mu.Unlock()
	if classic {
		return true
	}
	if !ready {
		return false
	}
	return s.anyLive()
}

// PeerHeard is when the peer was last heard on any carrier; zero when it
// never was. IsConnected also counts a carrier that is only attached on
// this side, so an exit keeps reading connected while it holds its
// document, long after its client went away: a status that means "the
// client is there" needs this.
func (s *Session) PeerHeard() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.peerHeard
}

// handshakeDone reports whether the Session handshake completed and a
// carrier reaches the peer (IsConnected also counts classic mode).
func (s *Session) handshakeDone() bool {
	s.mu.Lock()
	ready := s.ready && !s.stopped
	s.mu.Unlock()
	return ready && s.anyLive()
}

// classicConnectedLocked: a classic-fallback client counts as connected
// while its carrier is (what classic mode always reported); an exit while
// a classic client was heard lately. Caller holds s.mu.
func (s *Session) classicConnectedLocked() bool {
	if s.stopped || s.ready {
		return false
	}
	switch s.classic {
	case ClassicFallback:
		l := s.classicTargetLocked()
		return l != nil && s.connectedLocked(l)
	case ClassicAccept:
		l := s.classicLink
		return l != nil && s.now().Sub(l.classicHeard) < s.linkTimeout
	}
	return false
}

// classicTargetLocked is the carrier classic IPv4 goes out on, or nil.
// Caller holds s.mu.
func (s *Session) classicTargetLocked() *transportLink {
	switch s.classic {
	case ClassicFallback:
		if len(s.order) == 1 {
			if l := s.links[s.order[0]]; l.started && l.classicEnc != nil {
				return l
			}
		}
	case ClassicAccept:
		return s.classicLink
	}
	return nil
}

// sessionActiveLocked reports whether the Session client was heard
// recently enough that a classic client must not take the exit's replies
// from it: a live client sends a keepalive at least every
// keepaliveInterval, so half that again covers one lost. A client that
// went away yields to a classic one after that, not after linkTimeout.
// Caller holds s.mu.
func (s *Session) sessionActiveLocked() bool {
	if !s.ready {
		return false
	}
	ping, _ := s.pacingLocked(s.now())
	window := ping * 3 / 2
	for _, l := range s.links {
		if s.connectedLocked(l) && s.now().Sub(l.lastHeard) < window {
			return true
		}
	}
	return false
}

// Mode names what IPv4 currently goes out as: "session", "classic" or ""
// (nothing yet).
func (s *Session) Mode() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.stopped:
		return ""
	case s.exit && s.classicLink != nil && !s.sessionActiveLocked():
		return "classic"
	case s.ready:
		return "session"
	case s.classicTargetLocked() != nil:
		return "classic"
	}
	return ""
}

func (s *Session) anyLive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.liveLinksLocked()) > 0
}

// connectedLocked reports whether a carrier is up on this side.
// Caller holds s.mu.
func (s *Session) connectedLocked(l *transportLink) bool {
	return l != nil && !l.dead && l.started && l.raw.IsConnected()
}

// heardLocked reports whether the peer was heard on a carrier within
// linkTimeout: the carrier is known to work both ways, not just to be
// attached to its document on this side. Caller holds s.mu.
func (s *Session) heardLocked(l *transportLink) bool {
	_, timeout := s.pacingLocked(s.now())
	return s.connectedLocked(l) && s.now().Sub(l.lastHeard) < timeout
}

func (s *Session) ActiveTransport() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.classicConnectedLocked() {
		if l := s.classicTargetLocked(); l != nil {
			return l.name
		}
	}
	if !s.ready || s.stopped {
		return ""
	}
	if links := s.liveLinksLocked(); len(links) > 0 {
		return links[0].name
	}
	return ""
}

// ActiveTransports names every carrier data goes through now: the
// highest-priority live ones, which Send spreads flows over. ActiveTransport
// is the first of them. Empty before the handshake or after Stop.
// Carriers says which carriers are attached on this side (connected to
// their document, a client there or not) and how many the session has. An
// exit nobody has talked to yet still holds its documents; one that holds
// none cannot be reached.
func (s *Session) Carriers() (attached []string, total int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range s.order {
		if s.connectedLocked(s.links[name]) {
			attached = append(attached, name)
		}
	}
	return attached, len(s.order)
}

func (s *Session) ActiveTransports() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ready || s.stopped {
		return nil
	}
	var names []string
	for _, l := range topLinks(s.liveLinksLocked()) {
		names = append(names, l.name)
	}
	return names
}

// topLinks is the group of live links Send places new flows on: the first
// one and every following one of the same priority. When that group has
// enough waiting to hold a new flow for seconds, or only lossy carriers
// are left in it, the next lower priority joins it so new flows spill over
// to carriers standing idle there; flows already placed keep their carrier
// until flowletGap (flowplace.go). Caller holds s.mu.
func topLinks(links []*transportLink) []*transportLink {
	if len(links) == 0 {
		return nil
	}
	top := links[:1:1]
	for _, l := range links[1:] {
		if l.priority != links[0].priority {
			break
		}
		top = append(top, l)
	}
	if len(top) == len(links) || !spillTop(top) {
		return top
	}
	// Only the next lower priority joins, not every one below it.
	next, ok := 0, false
	for _, l := range links[len(top):] {
		if l.priority < links[0].priority && (!ok || l.priority > next) {
			next, ok = l.priority, true
		}
	}
	if !ok {
		return top
	}
	out := make([]*transportLink, len(top), len(links))
	copy(out, top)
	for _, l := range links[len(top):] {
		if l.priority == next {
			out = append(out, l)
		}
	}
	return out
}

// spillTop reports whether the top priority group is too busy or too lossy
// to take new flows alone (spillLimit). Caller holds s.mu.
func spillTop(top []*transportLink) bool {
	var queued, limit int64
	lossy := true
	for _, l := range top {
		queued += l.batched.Backlog()
		limit += l.spillLimit()
		if !l.lossy.excluded {
			lossy = false
		}
	}
	return queued >= limit || lossy
}

// LiveTransports names the carriers that currently reach the peer, highest
// priority first. Empty before the handshake or after Stop.
func (s *Session) LiveTransports() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.classicConnectedLocked() {
		if l := s.classicTargetLocked(); l != nil {
			return []string{l.name}
		}
	}
	if !s.ready || s.stopped {
		return nil
	}
	var names []string
	for _, l := range s.liveLinksLocked() {
		names = append(names, l.name)
	}
	return names
}

func (s *Session) IsExit() bool { return s.exit }

func (s *Session) PeerParameters() (PeerParameters, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.remote, s.ready && !s.stopped
}

func (s *Session) Transports() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.order...)
}

func (s *Session) Receive(cb func([]byte)) {
	s.mu.Lock()
	s.dataCallback = cb
	s.mu.Unlock()
}

func (s *Session) SetControlHandler(h ControlHandler) {
	s.mu.Lock()
	s.controlCallback = h
	s.mu.Unlock()
}

// ---- hello ----

func (s *Session) buildHello() *control.Envelope {
	env := &control.Envelope{
		Kind:  control.KindHello,
		Role:  s.roleLocked(),
		Local: s.local,
		Peer:  s.peer,
		Hello: &control.HelloTail{
			Capabilities:  control.Capabilities(s.params.Capabilities),
			MaxPacketSize: uint16(s.params.MaxPacketSize),
		},
	}
	if s.ready {
		env.Hello.Ready = 1
	}
	return env
}

func (s *Session) helloVia(name string) error {
	s.mu.Lock()
	link, ok := s.links[name]
	if !ok {
		s.mu.Unlock()
		return fmt.Errorf("transport %q not found", name)
	}
	env := s.buildHello()
	local, peer, ready := s.local, s.peer, s.ready
	s.mu.Unlock()

	raw, err := env.Encode()
	if err != nil {
		return err
	}
	n := s.cntHelloSent.Add(1)
	utils.Debugf("[SESSION] hello #%d -> %q role=%d local=%s peer=%s ready=%v size=%d",
		n, name, env.Role, shortID(local), shortID(peer), ready, len(raw))
	if utils.IsVerbose() {
		utils.Debugf("[SESSION] hello hexdump:\n%s", hex.Dump(raw))
	}
	// A hello is repeated until answered: never wait for a carrier that takes nothing.
	return link.batched.TrySend(raw)
}

// ---- IPv4 data ----

func (s *Session) Send(p []byte) error {
	// Wake parked lanes before the ready check: with every lane parked the
	// send below fails and NotifyUsage (after a successful send) never runs.
	if s.wakeOnSend {
		s.maybeWake()
	}
	s.mu.Lock()
	if !s.stopped && s.classic != ClassicOff {
		// A client whose exit has not answered the handshake, or an exit
		// whose current client is a classic one: classic layering.
		if l := s.classicTargetLocked(); l != nil && (!s.ready || (s.exit && !s.sessionActiveLocked())) {
			s.mu.Unlock()
			return s.sendClassic(l, p)
		}
	}
	if !s.ready || s.stopped {
		s.mu.Unlock()
		return ErrNegotiationPending
	}
	if err := permittedPacket(p, s.remote); err != nil {
		s.mu.Unlock()
		return err
	}
	if s.sequence == ^uint64(0) {
		s.mu.Unlock()
		return errors.New("session sequence exhausted; restart both peers")
	}
	s.sequence++
	seq := s.sequence
	env := &control.Envelope{
		Kind:  control.KindIPv4,
		Role:  s.roleLocked(),
		Local: s.local,
		Peer:  s.peer,
		Data:  &control.DataTail{Sequence: seq},
	}
	woke := s.markDataLocked(s.now())
	links := s.liveLinksLocked()
	top := topLinks(links)
	s.mu.Unlock()
	if woke {
		go s.pingQuiet(s.keepaliveInterval)
	}

	if len(links) == 0 {
		return errors.New("session: no live transport")
	}

	raw, err := env.Encode()
	if err != nil {
		return err
	}
	raw = append(raw, p...)

	chosen := s.placement.pick(top, p, s.now())
	s.mu.Lock()
	probe := s.sentDataLocked(chosen, s.now())
	s.mu.Unlock()
	if probe {
		go s.probeUnanswered(chosen)
	}

	n := s.cntDataSent.Add(1)
	if n == 1 || n%100 == 0 {
		utils.Debugf("[SESSION] send IPv4 #%d seq=%d via %q size=%d proto=%d", n, seq, chosen.name, len(p), p[9])
	}
	if err := chosen.batched.Send(raw); err != nil {
		return err
	}
	notifyUsage(chosen)
	if n == 1 {
		s.noteFirstDataUsage()
	}
	return nil
}

// notifyUsage tells the carrier below link that real IPv4 data went through
// it, for carriers that act on it (see UsageNotifier).
func notifyUsage(link *transportLink) {
	if u, ok := link.raw.(UsageNotifier); ok {
		u.NotifyUsage()
	}
}

// notifyUsageAll tells every carrier that the session is in use. A session
// starts with carriers other than a parked one (a weak LTE link), and the
// first IPv4 packet may go through another transport: the parked lanes must
// still wake at session start and on the first packet, not wait for the
// traffic to reach them or for a rate threshold they may never cross.
func (s *Session) notifyUsageAll() {
	s.mu.Lock()
	links := make([]*transportLink, 0, len(s.links))
	for _, l := range s.links {
		links = append(links, l)
	}
	s.mu.Unlock()
	for _, l := range links {
		notifyUsage(l)
	}
}

// noteFirstDataUsage announces the session to every carrier once its first
// IPv4 packet is carried, whichever carrier carries it.
func (s *Session) noteFirstDataUsage() {
	s.mu.Lock()
	first := !s.usageAll
	s.usageAll = true
	s.mu.Unlock()
	if first {
		s.notifyUsageAll()
	}
}

// liveLinksLocked returns the carriers to route through, in priority order.
//
// Carriers the peer has been heard on come first; a carrier that is merely
// connected on this side may be stuck on the other (a document attached
// while the peer's side waits on a captcha), and ranking it by priority
// alone sends everything into it until keepalives catch up. Only when no
// carrier has been heard lately (a peer that predates keepalive and is
// idle, or the heard ones just went away) do connected carriers stand in,
// so sending is still tried rather than refused.
//
// The stand-ins are ordered by when the peer was last heard on them, the
// most recent first, and a carrier the peer has never answered on goes
// last whatever its priority: a room or a document attached here whose
// other side nobody reads takes every packet put into it. On 2026-11-27 a
// phone kept filling the cups.online rooms for hours while the exit's
// stripe there had stopped reporting, and every mail.ru carrier was
// momentarily down or silent: the priority-100 rooms took all the data,
// nothing came back, and the app still called that connected. Ordering
// the stand-ins this way keeps the data on the carrier the peer answered
// on last; a peer that has never been heard yet (the first packets of a
// session) still gets every connected carrier, by priority.
// Caller holds s.mu.
func (s *Session) liveLinksLocked() []*transportLink {
	now := s.now()
	s.sampleLossLocked(now)
	out := make([]*transportLink, 0, len(s.links))
	for _, name := range s.order {
		if l := s.links[name]; s.heardLocked(l) {
			out = append(out, l)
		}
	}
	if len(out) > 0 {
		return s.answeringLocked(out, now)
	}
	answered := make([]*transportLink, 0, len(s.links))
	never := make([]*transportLink, 0, len(s.links))
	for _, name := range s.order {
		l := s.links[name]
		if !s.connectedLocked(l) {
			continue
		}
		if l.lastHeard.IsZero() {
			never = append(never, l)
		} else {
			answered = append(answered, l)
		}
	}
	sort.SliceStable(answered, func(i, j int) bool {
		return answered[i].lastHeard.After(answered[j].lastHeard)
	})
	out = append(answered, never...)
	if len(out) == 0 {
		return out
	}
	return s.answeringLocked(out, now)
}

func (s *Session) SendControl(subtype control.Subtype, payload []byte) error {
	s.mu.Lock()
	links := s.liveLinksLocked()
	s.mu.Unlock()
	if len(links) == 0 {
		return errors.New("session: no live transport for control")
	}
	return s.sendControlVia(links[0], subtype, payload)
}

// SendControlEverywhere sends a control message on every live carrier, not
// just the first: a message with no acknowledgement of its own - the exit's
// ConfigOffer, sent once per handshake and every few minutes (config_offer.go)
// - otherwise rides one carrier, and a carrier that carries one way loses it.
// The receivers of such messages take them once (the offer keeps the newest
// version, mobile/config_offer.go), so a duplicate costs nothing.
func (s *Session) SendControlEverywhere(subtype control.Subtype, payload []byte) error {
	s.mu.Lock()
	links := s.liveLinksLocked()
	s.mu.Unlock()
	if len(links) == 0 {
		return errors.New("session: no live transport for control")
	}
	var firstErr error
	for _, l := range links {
		if err := s.sendControlVia(l, subtype, payload); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (s *Session) sendControlVia(link *transportLink, subtype control.Subtype, payload []byte) error {
	if subtype == 0 {
		return errors.New("session: empty control subtype")
	}
	if len(payload) > 0xffff {
		return fmt.Errorf("session: control payload too large (%d bytes)", len(payload))
	}
	s.mu.Lock()
	if !s.ready || s.stopped {
		s.mu.Unlock()
		return ErrNegotiationPending
	}
	env := &control.Envelope{
		Kind:  control.KindControl,
		Role:  s.roleLocked(),
		Local: s.local,
		Peer:  s.peer,
		Control: &control.ControlTail{
			Subtype:    subtype,
			Flags:      0,
			PayloadLen: uint16(len(payload)),
		},
	}
	s.mu.Unlock()

	raw, err := env.Encode()
	if err != nil {
		return err
	}
	if len(payload) > 0 {
		raw = append(raw, payload...)
	}
	n := s.cntCtrlSent.Add(1)
	utils.Debugf("[SESSION] control #%d -> %q subtype=0x%02x payloadLen=%d size=%d",
		n, link.name, subtype, len(payload), len(raw))
	if utils.IsVerbose() && utils.Sensitive() {
		utils.Debugf("[SESSION] control hexdump:\n%s", hex.Dump(raw))
	}
	// Control frames are periodic or answered; they must never hold the keepalive loop or the receive path.
	return link.batched.TrySend(raw)
}

func permittedPacket(p []byte, limits PeerParameters) error {
	if len(p) < 20 || p[0]>>4 != 4 ||
		int(p[0]&15)*4 < 20 || int(p[0]&15)*4 > len(p) {
		return errors.New("session: requires complete IPv4 packets")
	}
	if len(p) > limits.MaxPacketSize {
		return fmt.Errorf("IPv4 packet exceeds negotiated maximum %d", limits.MaxPacketSize)
	}
	switch p[9] {
	case 6:
	case 17:
		if limits.Capabilities&control.CapabilityUDP == 0 {
			return errors.New("peer does not support UDP")
		}
	case 1:
		if limits.Capabilities&control.CapabilityICMPErrors == 0 {
			return errors.New("peer does not support ICMP errors")
		}
	default:
		return errors.New("unsupported IP protocol")
	}
	return nil
}

// ---- classic layering ----

// sendClassic sends one IPv4 packet in the classic layering on link.
func (s *Session) sendClassic(link *transportLink, p []byte) error {
	if len(p) < 20 || p[0]>>4 != 4 {
		return errors.New("session: classic mode carries IPv4 packets only")
	}
	n := s.cntClassicSent.Add(1)
	if n == 1 || n%500 == 0 {
		utils.Debugf("[SESSION] classic send #%d via %q size=%d codec=%s ctx=%s",
			n, link.name, len(p), link.classicCodec.Current(), utils.Sha256Short([]byte(link.classicEnc.Context())))
	}
	if err := link.classicEnc.Send(p); err != nil {
		return err
	}
	notifyUsage(link)
	if n == 1 {
		s.noteFirstDataUsage()
	}
	return nil
}

// receiveClassic takes one decrypted IPv4 packet of the classic layering.
func (s *Session) receiveClassic(link *transportLink, p []byte) {
	if len(p) < 20 || p[0]>>4 != 4 {
		s.cntClassicDrop.Add(1)
		hint := ""
		if len(p) > 0 && p[0] == 0xFF {
			hint = " (a control frame of the iOS fork's own protocol, which this core does not speak; update the app to one built on this core)"
		}
		utils.Debugf("[SESSION] classic frame from %q is not IPv4 (%d bytes)%s", link.name, len(p), hint)
		return
	}
	now := s.now()
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	if s.exit {
		if s.sessionActiveLocked() {
			s.cntClassicDrop.Add(1)
			s.mu.Unlock()
			if utils.Throttled("session.classic.busy", 30*time.Second) {
				utils.Infof("[SESSION] classic packets on %q ignored: a Session client is active (one client per exit; another device uses the same key?)", link.name)
			}
			return
		}
		if s.classicLink != link {
			utils.Infof("[SESSION] classic client on %q (it does not speak the Session handshake): serving it in classic mode; update the client to get a Session", link.name)
		}
		s.classicLink = link
	} else if !s.classicSeen {
		s.classicSeen = true
		utils.Infof("[SESSION] the exit answers in classic mode on %q (it predates Session or runs classic): staying classic, still offering the handshake", link.name)
	}
	link.classicHeard = now
	s.peerHeard = now
	cb := s.dataCallback
	s.mu.Unlock()
	notifyUsage(link)
	n := s.cntClassicRecv.Add(1)
	if n == 1 {
		s.noteFirstDataUsage()
		utils.Debugf("[SESSION] classic recv #%d from %q size=%d", n, link.name, len(p))
	} else if n%500 == 0 {
		utils.Debugf("[SESSION] classic recv #%d from %q size=%d", n, link.name, len(p))
	}
	if cb != nil {
		cb(append([]byte(nil), p...))
	}
}

// ---- receive ----

func (s *Session) receive(link *transportLink, p []byte) {
	env, err := control.Decode(p)
	if err != nil {
		s.cntDecodeErr.Add(1)
		utils.Debugf("[SESSION] decode error #%d from %q (%d bytes): %v",
			s.cntDecodeErr.Load(), link.name, len(p), err)
		if utils.IsVerbose() && utils.Sensitive() {
			utils.Debugf("[SESSION] malformed packet hexdump:\n%s", hex.Dump(p))
		}
		return
	}
	if env.Role == s.roleLocked() {
		utils.Debugf("[SESSION] drop from %q: same role %d", link.name, env.Role)
		return
	}
	if utils.IsVerbose() {
		utils.Debugf("[SESSION] recv from %q kind=%d role=%d size=%d local=%s peer=%s",
			link.name, env.Kind, env.Role, len(p), shortID(env.Local), shortID(env.Peer))
	}
	switch env.Kind {
	case control.KindHello:
		s.receiveHello(link, env)
	case control.KindIPv4:
		s.receiveIPv4(link, p, env)
	case control.KindControl:
		s.receiveControl(link, p, env)
	default:
		s.cntUnknownKind.Add(1)
		utils.Debugf("[SESSION] unknown kind 0x%02x #%d from %q, ignoring",
			env.Kind, s.cntUnknownKind.Load(), link.name)
		if utils.IsVerbose() && utils.Sensitive() {
			utils.Debugf("[SESSION] unknown-kind hexdump:\n%s", hex.Dump(p))
		}
	}
}

func (s *Session) roleLocked() control.Role {
	if s.exit {
		return control.RoleExit
	}
	return control.RoleClient
}

func (s *Session) receiveHello(link *transportLink, env *control.Envelope) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	n := s.cntHelloRecv.Add(1)
	if env.Hello == nil || env.Hello.Reserved != 0 || env.Hello.Ready > 1 {
		s.cntHelloReject.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] hello #%d from %q REJECT: bad tail", n, link.name)
		return
	}
	sender := env.Local
	if sender == ([32]byte{}) {
		s.cntHelloReject.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] hello #%d from %q REJECT: zero local", n, link.name)
		return
	}
	params := PeerParameters{
		Capabilities:  control.Capabilities(env.Hello.Capabilities),
		MaxPacketSize: int(env.Hello.MaxPacketSize),
	}
	if !validParameters(params) {
		s.cntHelloReject.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] hello #%d from %q REJECT: invalid params caps=0x%x maxPacket=%d",
			n, link.name, params.Capabilities, params.MaxPacketSize)
		return
	}
	echo := env.Peer == s.local
	zero := env.Peer == ([32]byte{})

	utils.Debugf("[SESSION] hello #%d from %q sender=%s peer=%s echo=%v zero=%v ready=%v established=%v ourLocal=%s",
		n, link.name, shortID(sender), shortID(env.Peer), echo, zero, env.Hello.Ready == 1, s.ready, shortID(s.local))

	if s.ready && sender != s.peer {
		utils.Debugf("[SESSION] hello from unknown sender %s while established with %s; offering challenge",
			shortID(sender), shortID(s.peer))
		s.offerReplacementLocked(link, sender, params, env)
		return
	}
	if s.ready && (params.Capabilities&s.params.Capabilities != s.remote.Capabilities ||
		minInt(params.MaxPacketSize, s.params.MaxPacketSize) != s.remote.MaxPacketSize) {
		s.cntHelloReject.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] hello #%d from %q REJECT: params changed while established", n, link.name)
		return
	}
	if !echo && !zero {
		s.cntHelloReject.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] hello #%d from %q REJECT: stale peer echo", n, link.name)
		return
	}
	changed := sender != s.peer
	wasReady := s.ready
	s.peer = sender
	if echo {
		s.remote = PeerParameters{
			Capabilities:  params.Capabilities & s.params.Capabilities,
			MaxPacketSize: minInt(params.MaxPacketSize, s.params.MaxPacketSize),
		}
		s.ready = true
	}
	becameReady := !wasReady && s.ready
	link.lastHeard = s.now()
	s.peerHeard = link.lastHeard
	var names []string
	// An initial hello (zero peer echo) gets an answer every time it is
	// offered while the session is open: the client repeats it when our
	// first reply was lost, and only the first one was ever answered.
	if changed || (!wasReady && (echo || zero)) || (wasReady && env.Hello.Ready == 0) {
		names = append(names, s.order...)
	} else if zero {
		// The peer has not heard our answer yet: it was lost (an exit sends
		// hellos only in answer). Answer again where this one came from.
		names = append(names, link.name)
	}
	peer := s.peer
	s.mu.Unlock()

	s.cntHelloAccept.Add(1)
	if becameReady {
		// A session that just came up wakes carriers with idle-parked lanes
		// even if its first data goes through another transport.
		s.notifyUsageAll()
	}
	if echo && !wasReady && !s.exit && (s.classicSeen || !s.classicSince.IsZero()) {
		utils.Infof("[SESSION] the exit answered the Session handshake on %q: switching from classic to the Session", link.name)
	}
	if echo {
		utils.Debugf("[SESSION] hello #%d from %q ACCEPT: peer=%s -> ready (accept=%d)",
			n, link.name, shortID(peer), s.cntHelloAccept.Load())
	} else {
		utils.Debugf("[SESSION] hello #%d from %q ACCEPT: initial, no echo yet (peer=%s)",
			n, link.name, shortID(peer))
	}
	for _, name := range names {
		if err := s.helloVia(name); err != nil {
			utils.Debugf("[SESSION] hello reply via %q: %v", name, err)
		}
	}
	if echo && !wasReady && !s.exit {
		// Ask for the first pong at once instead of waiting for the
		// keepalive tick: keepalive support is confirmed within a round
		// trip, so a node restart that lands in the session's first
		// seconds finds the client's reset armed - not a client that has
		// no way to learn the exit is gone. Sent after the reply so the
		// exit is already ready when the ping lands.
		go func() { _ = s.sendControlVia(link, control.SubtypeLinkPing, nil) }()
		// Learn soon whether the exit answers pings (keepaliveLoop): a node
		// restarted in the first seconds strands a client that does not
		// know.
		time.AfterFunc(s.keepaliveProbeDelay, s.probeKeepalive)
	}
}

// probeKeepalive pings every carrier while a client does not know whether
// its exit answers pings.
func (s *Session) probeKeepalive() {
	s.mu.Lock()
	probe := !s.stopped && s.ready && !s.peerKeepalive
	s.mu.Unlock()
	if probe {
		s.pingQuiet(0)
	}
}

func (s *Session) offerReplacementLocked(link *transportLink, sender [32]byte, params PeerParameters, env *control.Envelope) {
	now := s.now()
	cand := s.candidate
	if cand != nil && now.After(cand.expires) {
		cand, s.candidate = nil, nil
	}

	if cand != nil && cand.sender == sender && env.Peer == cand.local {
		s.local = cand.local
		s.peer = sender
		s.remote = PeerParameters{
			Capabilities:  params.Capabilities & s.params.Capabilities,
			MaxPacketSize: minInt(params.MaxPacketSize, s.params.MaxPacketSize),
		}
		s.sequence, s.highest, s.window = 0, 0, replayWindow{}
		s.peerKeepalive = false
		s.keepaliveProbes = 0
		s.candidate = nil
		for _, l := range s.links {
			l.lastHeard = time.Time{}
		}
		link.lastHeard = now
		s.peerHeard = now
		names := append([]string(nil), s.order...)
		s.mu.Unlock()
		utils.Debugf("[SESSION] peer REPLACED by %s after fresh challenge echo", shortID(sender))
		if s.exit {
			utils.Infof("[SESSION] a new client took over the session on %q: the previous one restarted, or two devices use the same key (the exit serves one client at a time)", link.name)
		}
		for _, name := range names {
			_ = s.helloVia(name)
		}
		return
	}

	if env.Peer != ([32]byte{}) {
		utils.Debugf("[SESSION] candidate hello from %s rejected: peer echo non-zero", shortID(sender))
		s.mu.Unlock()
		return
	}
	if cand == nil || cand.sender != sender {
		if now.Sub(s.candidateLast) < candidateInterval {
			utils.Debugf("[SESSION] candidate hello from %s rate-limited", shortID(sender))
			s.mu.Unlock()
			return
		}
		cand = &candidatePeer{sender: sender, expires: now.Add(candidateTTL)}
		if _, err := rand.Read(cand.local[:]); err != nil {
			s.mu.Unlock()
			return
		}
		s.candidate = cand
		s.candidateLast = now
		utils.Debugf("[SESSION] new candidate %s: challenge=%s expires=%v",
			shortID(sender), shortID(cand.local), candidateTTL)
	}
	offer := &control.Envelope{
		Kind:  control.KindHello,
		Role:  s.roleLocked(),
		Local: cand.local,
		Peer:  sender,
		Hello: &control.HelloTail{
			Capabilities:  control.Capabilities(s.params.Capabilities),
			MaxPacketSize: uint16(s.params.MaxPacketSize),
		},
	}
	var links []*transportLink
	for _, name := range s.order {
		if l := s.links[name]; l.started {
			links = append(links, l)
		}
	}
	s.mu.Unlock()

	raw, err := offer.Encode()
	if err != nil {
		return
	}
	for _, l := range links {
		// The offer goes out from the receive path: a link that takes nothing must not hold it.
		_ = l.batched.TrySend(raw)
	}
}

func (s *Session) receiveIPv4(link *transportLink, p []byte, env *control.Envelope) {
	s.mu.Lock()
	if env.Data == nil {
		s.cntDataDrop.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] IPv4 from %q: missing data tail", link.name)
		return
	}
	if !s.ready || s.stopped {
		s.cntDataDrop.Add(1)
		nudge := s.nudgeLocked()
		s.mu.Unlock()
		utils.Debugf("[SESSION] IPv4 from %q dropped: session not ready/stopped", link.name)
		s.nudge(link, nudge)
		return
	}
	if env.Local != s.peer || env.Peer != s.local {
		s.cntDataDrop.Add(1)
		if !s.exit {
			s.otherSession = s.now()
		}
		s.mu.Unlock()
		utils.Debugf("[SESSION] IPv4 from %q dropped: challenge mismatch", link.name)
		return
	}
	payload := p[control.EnvelopeSize:]
	if err := permittedPacket(payload, s.remote); err != nil {
		s.cntDataDrop.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] IPv4 from %q dropped: %v", link.name, err)
		return
	}
	if !s.acceptSequenceLocked(env.Data.Sequence) {
		s.cntDataDrop.Add(1)
		s.mu.Unlock()
		utils.Debugf("[SESSION] IPv4 from %q dropped: replay/out-of-window seq=%d (highest=%d)",
			link.name, env.Data.Sequence, s.highest)
		return
	}
	link.lastHeard = s.now()
	link.dataHeard = link.lastHeard
	s.peerHeard = link.lastHeard
	woke := s.markDataLocked(link.lastHeard)
	cb := s.dataCallback
	s.mu.Unlock()
	notifyUsage(link)
	n := s.cntDataRecv.Add(1)
	if n == 1 {
		s.noteFirstDataUsage()
		utils.Debugf("[SESSION] recv IPv4 #%d seq=%d from %q size=%d proto=%d",
			n, env.Data.Sequence, link.name, len(payload), payload[9])
	} else if n%100 == 0 {
		utils.Debugf("[SESSION] recv IPv4 #%d seq=%d from %q size=%d proto=%d",
			n, env.Data.Sequence, link.name, len(payload), payload[9])
	}
	if woke {
		go s.pingQuiet(s.keepaliveInterval)
	}
	if cb != nil {
		cb(append([]byte(nil), payload...))
	}
}

func (s *Session) receiveControl(link *transportLink, p []byte, env *control.Envelope) {
	if env.Control == nil || env.Control.Flags != 0 || env.Control.Subtype == 0 {
		utils.Debugf("[SESSION] control from %q: bad tail", link.name)
		return
	}
	s.mu.Lock()
	if !s.ready || s.stopped {
		nudge := s.nudgeLocked()
		s.mu.Unlock()
		utils.Debugf("[SESSION] control from %q dropped: session not ready/stopped", link.name)
		s.nudge(link, nudge)
		return
	}
	if env.Local != s.peer || env.Peer != s.local {
		if !s.exit {
			s.otherSession = s.now()
		}
		s.mu.Unlock()
		utils.Debugf("[SESSION] control from %q dropped: challenge mismatch", link.name)
		return
	}
	link.lastHeard = s.now()
	s.peerHeard = link.lastHeard
	switch env.Control.Subtype {
	case control.SubtypeLinkPing:
		noPong := s.noPong
		s.mu.Unlock()
		utils.Debugf("[SESSION] LinkPing from %q -> pong", link.name)
		if noPong {
			return
		}
		go func() { _ = s.sendControlVia(link, control.SubtypeLinkPong, nil) }()
		return
	case control.SubtypeLinkPong:
		s.peerKeepalive = true
		link.pongHeard = link.lastHeard
		s.mu.Unlock()
		utils.Debugf("[SESSION] LinkPong from %q: peer keepalive enabled", link.name)
		return
	}
	sub := env.Control.Subtype
	cb := s.controlCallback
	s.mu.Unlock()
	n := s.cntCtrlRecv.Add(1)
	utils.Debugf("[SESSION] control #%d from %q subtype=0x%02x payloadLen=%d",
		n, link.name, sub, env.Control.PayloadLen)
	if utils.IsVerbose() && utils.Sensitive() {
		utils.Debugf("[SESSION] control payload hexdump:\n%s", hex.Dump(p))
	}
	if cb == nil {
		utils.Debugf("[SESSION] control subtype=0x%02x has no handler, dropping", sub)
		return
	}
	payload := append([]byte(nil), p[control.EnvelopeSize:]...)
	go cb(sub, payload)
}

// replayWindowSize is how far behind the newest sequence a data packet may
// arrive and still be accepted once. Carriers of equal priority share
// flows and can differ in latency by hundreds of milliseconds, thousands
// of packets at speed, and cupsonline reorders whole batches across its
// rooms; a 64-packet window dropped nearly all a slower carrier delivered.
const replayWindowSize = 4096

// replayWindow is a ring of bits, one per sequence number within
// replayWindowSize of the newest one: set once that sequence was accepted.
type replayWindow [replayWindowSize / 64]uint64

func (w *replayWindow) has(seq uint64) bool {
	i := seq % replayWindowSize
	return w[i/64]&(1<<(i%64)) != 0
}

func (w *replayWindow) set(seq uint64) {
	i := seq % replayWindowSize
	w[i/64] |= 1 << (i % 64)
}

func (w *replayWindow) clear(seq uint64) {
	i := seq % replayWindowSize
	w[i/64] &^= 1 << (i % 64)
}

// acceptSequenceLocked accepts each sequence number at most once, and only
// within replayWindowSize of the newest one seen. Caller holds s.mu.
func (s *Session) acceptSequenceLocked(seq uint64) bool {
	if seq == 0 {
		return false
	}
	if seq > s.highest {
		// The slots of the numbers skipped over still hold bits from a
		// full turn of the ring ago.
		if seq-s.highest >= replayWindowSize {
			s.window = replayWindow{}
		} else {
			for n := s.highest + 1; n < seq; n++ {
				s.window.clear(n)
			}
		}
		s.highest = seq
		s.window.clear(seq)
		s.window.set(seq)
		return true
	}
	if s.highest-seq >= replayWindowSize || s.window.has(seq) {
		return false
	}
	s.window.set(seq)
	return true
}

func (s *Session) Stats() TransportStats {
	s.mu.Lock()
	links := make([]*transportLink, 0, len(s.links))
	for _, l := range s.links {
		links = append(links, l)
	}
	s.mu.Unlock()

	var out TransportStats
	for _, l := range links {
		st := l.batched.Stats()
		out.BytesSent += st.BytesSent
		out.BytesReceived += st.BytesReceived
		out.PacketsSent += st.PacketsSent
		out.PacketsRecv += st.PacketsRecv
		out.Reconnects += st.Reconnects
		out.QueueWaits += st.QueueWaits
		out.SendRetries += st.SendRetries
		out.Dropped += st.Dropped
	}
	out.Connected = s.IsConnected()
	return out
}

// MarkStalled forgets that the peer was heard on a carrier, so routing
// prefers the others until something arrives on it again. It is for a
// carrier known to be stuck, e.g. one that reported a captcha: it may stay
// connected while nothing gets through.
func (s *Session) MarkStalled(name string) {
	s.mu.Lock()
	if l, ok := s.links[name]; ok && !l.lastHeard.IsZero() {
		l.lastHeard = time.Time{}
		utils.Debugf("[SESSION] %q stalled: routing around it until the peer is heard on it", name)
	}
	s.mu.Unlock()
}

func (s *Session) MarkDead(name string) {
	s.mu.Lock()
	if l, ok := s.links[name]; ok {
		l.dead = true
	}
	s.mu.Unlock()
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func shortID(id [32]byte) string {
	return hex.EncodeToString(id[:4])
}

// nudgeLocked reports whether this exit should say hello now to a peer that has just
// spoken to it with a valid key but without a handshake: the exit has no client, so it
// has restarted (or never met this one) while the client still believes in the old
// session. The client re-handshakes only after its carriers have been silent for
// linkTimeout (30 s), and not at all if it never learned that its exit answers
// keepalives (a client younger than a keepalive interval). A hello at once makes it
// take the new exit over through the candidate exchange in about a round trip.
// Only an authenticated packet reaches here, and the answer is at most one per second,
// so nobody can use it to make the exit talk. Caller holds s.mu.
func (s *Session) nudgeLocked() bool {
	if !s.exit || s.ready || s.stopped {
		return false
	}
	now := time.Now()
	if now.Sub(s.nudgeLast) < time.Second {
		return false
	}
	s.nudgeLast = now
	return true
}

// nudge sends the hello nudgeLocked asked for over the link the peer spoke on.
func (s *Session) nudge(link *transportLink, send bool) {
	if !send {
		return
	}
	utils.Debugf("[SESSION] %q: a peer speaks without a handshake (this exit restarted?): saying hello", link.name)
	if err := s.helloVia(link.name); err != nil {
		utils.Debugf("[SESSION] hello nudge via %q: %v", link.name, err)
	}
}
