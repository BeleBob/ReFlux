package jitsi

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/internal/olcrtc/engine"
	"github.com/p1neappleXpress/OpenFlux/transport"
)

var (
	_ transport.Transport       = (*Carrier)(nil)
	_ transport.FrameLimiter    = (*Carrier)(nil)
	_ transport.BatchSizeHinter = (*Carrier)(nil)
)

// fakeEngine is an engine.Session driven by the test.
type fakeEngine struct {
	cfg engine.Config

	canSend    atomic.Bool
	connect    atomic.Int32
	connectErr error
	closes     atomic.Int32
	mu         sync.Mutex
	sent       [][]byte
	sendErr    error
	endedCb    func(string)
	reconnCb   func()
	should     func() bool
}

func (f *fakeEngine) Connect(context.Context) error { f.connect.Add(1); return f.connectErr }
func (f *fakeEngine) Send(data []byte) error {
	if err := f.sendErr; err != nil {
		return err
	}
	f.mu.Lock()
	f.sent = append(f.sent, append([]byte(nil), data...))
	f.mu.Unlock()
	return nil
}
func (f *fakeEngine) Close() error { f.closes.Add(1); return nil }
func (f *fakeEngine) SetReconnectCallback(cb func()) {
	f.mu.Lock()
	f.reconnCb = cb
	f.mu.Unlock()
}
func (f *fakeEngine) SetShouldReconnect(fn func() bool) {
	f.mu.Lock()
	f.should = fn
	f.mu.Unlock()
}
func (f *fakeEngine) SetEndedCallback(cb func(string)) {
	f.mu.Lock()
	f.endedCb = cb
	f.mu.Unlock()
}

// shouldFn returns the reconnect policy the carrier installed.
func (f *fakeEngine) shouldFn() func() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.should
}
func (f *fakeEngine) WatchConnection(context.Context) {}
func (f *fakeEngine) CanSend() bool                   { return f.canSend.Load() }
func (f *fakeEngine) SubscriberCanSend() bool         { return f.canSend.Load() }
func (f *fakeEngine) GetBufferedAmount() uint64       { return 0 }
func (f *fakeEngine) Reconnect(string)                {}
func (f *fakeEngine) end(reason string) {
	f.mu.Lock()
	cb := f.endedCb
	f.mu.Unlock()
	if cb != nil {
		cb(reason)
	}
}
func (f *fakeEngine) sentBytes() [][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]byte, len(f.sent))
	copy(out, f.sent)
	return out
}

// fakeJitsi returns a carrier whose engine sessions are made by open, and
// keeps the created sessions.
type fakeJitsi struct {
	mu       sync.Mutex
	sessions []*fakeEngine
	connect  func(i int, f *fakeEngine) error
	count    atomic.Int32
}

func (fj *fakeJitsi) open(ctx context.Context, cfg engine.Config) (engine.Session, error) {
	i := int(fj.count.Add(1))
	f := &fakeEngine{cfg: cfg}
	fj.mu.Lock()
	fj.sessions = append(fj.sessions, f)
	fj.mu.Unlock()
	if fj.connect != nil {
		if err := fj.connect(i, f); err != nil {
			return nil, err
		}
	}
	return f, nil
}

func (fj *fakeJitsi) session(i int) *fakeEngine {
	fj.mu.Lock()
	defer fj.mu.Unlock()
	if i <= 0 || i > len(fj.sessions) {
		return nil
	}
	return fj.sessions[i-1]
}

func newFakeCarrier(t *testing.T, fj *fakeJitsi) *Carrier {
	t.Helper()
	c, err := NewTransport("https://Meet.Example.ORG/Room-AbCdEf123456/", map[string]interface{}{}, transport.TransportConfig{})
	if err != nil {
		t.Fatal(err)
	}
	c.openSession = fj.open
	return c
}

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestNewTransportCanonicalRoomAndParams(t *testing.T) {
	c, err := NewTransport("https://Meet.Example.ORG/Room-AbCdEf123456/", map[string]interface{}{"name": "  Анна  "}, transport.TransportConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if c.canonical != "https://meet.example.org/room-abcdef123456" || c.host != "meet.example.org" || c.room != "room-abcdef123456" {
		t.Errorf("canonical = %q, host = %q, room = %q", c.canonical, c.host, c.room)
	}
	if c.name != "Анна" {
		t.Errorf("name = %q, want trimmed param", c.name)
	}
	if _, err := NewTransport("http://meet.example.org/room-abcdef123456", nil, transport.TransportConfig{}); err == nil {
		t.Error("NewTransport accepted an http link")
	}
}

func TestCarrierConnectsSendsAndReceives(t *testing.T) {
	fj := &fakeJitsi{}
	c := newFakeCarrier(t, fj)
	var got [][]byte
	var mu sync.Mutex
	c.Receive(func(p []byte) {
		mu.Lock()
		got = append(got, append([]byte(nil), p...))
		mu.Unlock()
	})
	if err := c.Send([]byte("early")); !errors.Is(err, errNotConnected) {
		t.Errorf("Send before Start = %v, want errNotConnected", err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop() }()
	waitFor(t, 2*time.Second, "engine session", func() bool { return fj.session(1) != nil })
	f := fj.session(1)
	waitFor(t, 2*time.Second, "Connect", func() bool { return f.connect.Load() == 1 })
	if f.cfg.URL != "meet.example.org" || f.cfg.Extra["room"] != "room-abcdef123456" {
		t.Errorf("engine config = %+v", f.cfg)
	}
	if f.cfg.Name == "" {
		t.Error("engine config has no guest name")
	}
	if fn := f.shouldFn(); fn == nil || !fn() {
		t.Error("SetShouldReconnect not installed or false while running")
	}
	// The carrier reports connected only once the bridge is open.
	if c.IsConnected() {
		t.Error("connected before the bridge opened")
	}
	if err := c.Send([]byte("too early")); !errors.Is(err, errNotConnected) {
		t.Errorf("Send before bridge = %v, want errNotConnected", err)
	}
	f.canSend.Store(true)
	waitFor(t, 2*time.Second, "connected", c.IsConnected)
	if err := c.Send([]byte("hello")); err != nil {
		t.Fatalf("Send: %v", err)
	}
	sent := f.sentBytes()
	if len(sent) != 1 || string(sent[0]) != "hello" {
		t.Errorf("engine sent %q", sent)
	}
	f.cfg.OnData([]byte("back"))
	waitFor(t, time.Second, "receive", func() bool { mu.Lock(); defer mu.Unlock(); return len(got) == 1 })
	if string(got[0]) != "back" {
		t.Errorf("received %q", got[0])
	}
	if st := c.Stats(); st.BytesSent != 5 || st.BytesReceived != 4 {
		t.Errorf("stats = %+v", st)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if f.closes.Load() != 1 {
		t.Errorf("session closed %d times, want 1", f.closes.Load())
	}
}

func TestCarrierRejoinsAfterSessionEnd(t *testing.T) {
	oldFirst, oldMax := rejoinFirstDelay, rejoinMaxDelay
	rejoinFirstDelay, rejoinMaxDelay = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { rejoinFirstDelay, rejoinMaxDelay = oldFirst, oldMax })

	fj := &fakeJitsi{}
	c := newFakeCarrier(t, fj)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop() }()
	waitFor(t, 2*time.Second, "first session", func() bool { return fj.session(1) != nil })
	fj.session(1).end("reconnect limit reached")
	waitFor(t, 2*time.Second, "second session", func() bool { return fj.session(2) != nil })
	if fj.session(1).closes.Load() != 1 {
		t.Errorf("ended session closed %d times", fj.session(1).closes.Load())
	}
}

func TestCarrierConnectFailureRetries(t *testing.T) {
	oldFirst, oldMax := rejoinFirstDelay, rejoinMaxDelay
	rejoinFirstDelay, rejoinMaxDelay = 5*time.Millisecond, 10*time.Millisecond
	t.Cleanup(func() { rejoinFirstDelay, rejoinMaxDelay = oldFirst, oldMax })

	fj := &fakeJitsi{connect: func(i int, f *fakeEngine) error {
		if i == 1 {
			return errors.New("join refused")
		}
		return nil
	}}
	c := newFakeCarrier(t, fj)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Stop() }()
	waitFor(t, 2*time.Second, "second attempt", func() bool { return fj.session(2) != nil })
}

func TestCarrierStopIsIdempotentAndBounded(t *testing.T) {
	fj := &fakeJitsi{}
	c := newFakeCarrier(t, fj)
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 2*time.Second, "session", func() bool { return fj.session(1) != nil })
	start := time.Now()
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("Stop took %v", d)
	}
	if c.IsConnected() {
		t.Error("connected after Stop")
	}
}

func TestCarrierStopBeforeStartDoesNotWait(t *testing.T) {
	fj := &fakeJitsi{}
	c := newFakeCarrier(t, fj)
	start := time.Now()
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > time.Second {
		t.Error("Stop before Start waited")
	}
	if err := c.Start(); err == nil {
		// The base transport allows a restart; the carrier keeps its
		// stopped state, so it must not start a run after Stop.
		_ = c.Stop()
	}
}

func TestCarrierSmallFramesFollowTheWriteInterval(t *testing.T) {
	fj := &fakeJitsi{}
	c := newFakeCarrier(t, fj)
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	var sleeps []time.Duration
	c.now = func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	c.sleep = func(_ context.Context, d time.Duration) error {
		mu.Lock()
		sleeps = append(sleeps, d)
		now = now.Add(d)
		mu.Unlock()
		return nil
	}
	fake := &fakeEngine{}
	fake.canSend.Store(true)
	c.mu.Lock()
	c.sess = fake
	c.mu.Unlock()
	c.SetConnected(true)

	small := make([]byte, 100)
	if err := c.Send(small); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(small); err != nil {
		t.Fatal(err)
	}
	if err := c.Send(small); err != nil {
		t.Fatal(err)
	}
	if len(sleeps) != 2 {
		t.Fatalf("small-frame sleeps = %v, want 2 entries", sleeps)
	}
	for i, d := range sleeps {
		if d != writeInterval {
			t.Errorf("sleep %d = %v, want %v", i, d, writeInterval)
		}
	}
	// A frame of half a record or more is not held behind the interval.
	big := make([]byte, smallFrame)
	if err := c.Send(big); err != nil {
		t.Fatal(err)
	}
	bigAgain := make([]byte, smallFrame)
	if err := c.Send(bigAgain); err != nil {
		t.Fatal(err)
	}
	if len(sleeps) != 2 {
		t.Errorf("large frames were paced: sleeps = %v", sleeps)
	}
}

func TestCarrierLimits(t *testing.T) {
	c, err := NewTransport("https://meet.example.org/room-abcdef123456", nil, transport.TransportConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if c.MaxFrame() != 12*1024 {
		t.Errorf("MaxFrame = %d, want 12 KiB (olcRTC datachannel MaxPayloadSize)", c.MaxFrame())
	}
	if c.PreferredBatchBytes() != 12*1024 {
		t.Errorf("PreferredBatchBytes = %d, want 12 KiB", c.PreferredBatchBytes())
	}
}

func TestCarrierSendErrorPropagates(t *testing.T) {
	fj := &fakeJitsi{}
	c := newFakeCarrier(t, fj)
	fake := &fakeEngine{sendErr: errors.New("bridge gone")}
	fake.canSend.Store(true)
	c.mu.Lock()
	c.sess = fake
	c.mu.Unlock()
	c.SetConnected(true)
	if err := c.Send([]byte("x")); err == nil || err.Error() != "bridge gone" {
		t.Errorf("Send error = %v", err)
	}
}
