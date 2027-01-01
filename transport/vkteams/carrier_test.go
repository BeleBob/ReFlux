package vkteams

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/engine"
	media "github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/transport"
)

const testRoomHash = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdEfGhIjKl"

func TestNewTransportCanonicalRoomAndParams(t *testing.T) {
	web := "https://myteam.mail.ru/webim/vkcalls.html?saas=1&call_id=" + testRoomHash
	c, err := NewTransport(web, map[string]interface{}{
		"name": "Tester", "vp8_fps": float64(30), "vp8_batch": "16",
	}, transport.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://calls.myteam.mail.ru/join/" + testRoomHash; c.room != want {
		t.Errorf("room = %q, want canonical %q", c.room, want)
	}
	if c.name != "Tester" || c.fps != 30 || c.batch != 16 {
		t.Errorf("params: name=%q fps=%d batch=%d", c.name, c.fps, c.batch)
	}
	if got := c.PreferredBatchBytes(); got != 32*1024 {
		t.Errorf("PreferredBatchBytes = %d, want 32768", got)
	}
	if c.api == nil {
		t.Error("api client not set")
	}

	// A bare room hash is accepted like the CLI's room links are.
	if _, err := NewTransport(testRoomHash, nil, transport.DefaultConfig()); err != nil {
		t.Errorf("bare hash: %v", err)
	}
	// A link on another host is refused.
	if _, err := NewTransport("https://evil.example/join/"+testRoomHash, nil, transport.DefaultConfig()); err == nil {
		t.Error("a room link on a foreign host was accepted")
	}
}

func TestJoinCredentialsBuildsICEAndHint(t *testing.T) {
	j := Join{
		Endpoint:   "wss://videowebrtc.okcdn.ru/ws2?token=a&peerId=abc123",
		Token:      "tok",
		StunServer: json.RawMessage(`{"urls":["stun:193.203.43.16:19302"]}`),
		TurnServer: json.RawMessage(`{"urls":["turn:193.203.43.16:19302"],"username":"1:2","credential":"c"}`),
	}
	creds, err := joinCredentials(j)
	if err != nil {
		t.Fatal(err)
	}
	if creds.URL != j.Endpoint || creds.Token != "tok" {
		t.Errorf("credentials url/token = %q/%q", creds.URL, creds.Token)
	}
	if creds.Extra["peer_id_hint"] != "abc123" {
		t.Errorf("peer_id_hint = %q", creds.Extra["peer_id_hint"])
	}
	var servers []map[string]any
	if err := json.Unmarshal([]byte(creds.Extra["ice_servers"]), &servers); err != nil {
		t.Fatalf("ice_servers is not JSON: %v (%q)", err, creds.Extra["ice_servers"])
	}
	if len(servers) != 2 {
		t.Fatalf("ice servers = %+v, want stun and turn", servers)
	}
	if servers[1]["username"] != "1:2" || servers[1]["credential"] != "c" {
		t.Errorf("turn entry = %+v", servers[1])
	}
	// No ICE servers at all is an empty JSON list, not an error.
	empty, err := joinCredentials(Join{Endpoint: "wss://x/ws2"})
	if err != nil || empty.Extra["ice_servers"] != "[]" || empty.Extra["peer_id_hint"] != "" {
		t.Errorf("empty join credentials = %+v, err %v", empty, err)
	}
}

// fakeEngineSession is a do-nothing engine session for the carrier state
// machine tests.
type fakeEngineSession struct {
	closed atomic.Int32
}

func (f *fakeEngineSession) Connect(context.Context) error   { return nil }
func (f *fakeEngineSession) Send([]byte) error               { return nil }
func (f *fakeEngineSession) Close() error                    { f.closed.Add(1); return nil }
func (f *fakeEngineSession) SetReconnectCallback(func())     {}
func (f *fakeEngineSession) SetShouldReconnect(func() bool)  {}
func (f *fakeEngineSession) SetEndedCallback(func(string))   {}
func (f *fakeEngineSession) WatchConnection(context.Context) {}
func (f *fakeEngineSession) CanSend() bool                   { return true }
func (f *fakeEngineSession) SubscriberCanSend() bool         { return true }
func (f *fakeEngineSession) GetBufferedAmount() uint64       { return 0 }
func (f *fakeEngineSession) Reconnect(string)                {}

// fakeMedia is a media.Transport whose lifecycle the test drives.
type fakeMedia struct {
	mu         sync.Mutex
	connectErr error
	sendErr    error
	connected  bool
	closed     int
	closeBlock chan struct{}
	onConnect  chan struct{}
	ended      func(string)
	should     func() bool
	reconn     func()
}

func (m *fakeMedia) Connect(context.Context) error {
	m.mu.Lock()
	err := m.connectErr
	if err == nil {
		m.connected = true
	}
	c := m.onConnect
	m.mu.Unlock()
	if err == nil && c != nil {
		c <- struct{}{}
	}
	return err
}

func (m *fakeMedia) Send([]byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.sendErr
}

func (m *fakeMedia) Close() error {
	m.mu.Lock()
	m.closed++
	block := m.closeBlock
	m.connected = false
	m.mu.Unlock()
	if block != nil {
		<-block
	}
	return nil
}

func (m *fakeMedia) SetReconnectCallback(cb func())      { m.mu.Lock(); m.reconn = cb; m.mu.Unlock() }
func (m *fakeMedia) SetShouldReconnect(fn func() bool)   { m.mu.Lock(); m.should = fn; m.mu.Unlock() }
func (m *fakeMedia) SetEndedCallback(cb func(string))    { m.mu.Lock(); m.ended = cb; m.mu.Unlock() }
func (m *fakeMedia) WatchConnection(ctx context.Context) { <-ctx.Done() }
func (m *fakeMedia) CanSend() bool                       { m.mu.Lock(); defer m.mu.Unlock(); return m.connected }
func (m *fakeMedia) Features() media.Features            { return media.Features{MaxPayloadSize: 60 * 1024} }
func (m *fakeMedia) Reconnect(string)                    {}
func (m *fakeMedia) triggerEnded(reason string) {
	m.mu.Lock()
	cb := m.ended
	m.mu.Unlock()
	if cb != nil {
		cb(reason)
	}
}

// testCarrier builds a Carrier whose room join returns a stub Join and whose
// sessions and media come from the test's channels.
type testCarrier struct {
	c      *Carrier
	joins  atomic.Int32
	medias chan *fakeMedia
	sess   atomic.Pointer[fakeEngineSession]
}

func newTestCarrier(t *testing.T, medias ...*fakeMedia) *testCarrier {
	t.Helper()
	c, err := NewTransport("https://calls.myteam.mail.ru/join/"+testRoomHash, nil, transport.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	tc := &testCarrier{c: c, medias: make(chan *fakeMedia, len(medias)+4)}
	for _, m := range medias {
		tc.medias <- m
	}
	c.join = func(ctx context.Context) (Join, error) {
		n := tc.joins.Add(1)
		return Join{
			RoomURL:  c.room,
			Endpoint: "wss://example.test/ws2?token=t" + string(rune('0'+n)),
			Token:    "tok",
		}, nil
	}
	c.openSession = func(ctx context.Context, j Join, refresh func(context.Context) (engine.Credentials, error)) (engine.Session, error) {
		s := &fakeEngineSession{}
		tc.sess.Store(s)
		return s, nil
	}
	c.newMedia = func(ctx context.Context, sess engine.Session) (media.Transport, error) {
		select {
		case m := <-tc.medias:
			return m, nil
		default:
			return nil, errors.New("test: no media queued")
		}
	}
	return tc
}

func waitClosed(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestCarrierConnectedSendsAndReceives(t *testing.T) {
	m := &fakeMedia{onConnect: make(chan struct{}, 1)}
	tc := newTestCarrier(t, m)
	c := tc.c
	if err := c.Send([]byte("before start")); !errors.Is(err, errNotConnected) {
		t.Errorf("Send before start = %v, want errNotConnected", err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	waitClosed(t, m.onConnect, "media connect")
	deadline := time.Now().Add(5 * time.Second)
	for !c.IsConnected() {
		if time.Now().After(deadline) {
			t.Fatal("carrier did not report connected")
		}
		time.Sleep(time.Millisecond)
	}

	var got atomic.Pointer[[]byte]
	c.Receive(func(b []byte) {
		cp := append([]byte(nil), b...)
		got.Store(&cp)
	})
	c.receive([]byte("from the room"))
	if p := got.Load(); p == nil || string(*p) != "from the room" {
		t.Errorf("receive callback got %v", p)
	}
	if err := c.Send([]byte("hello")); err != nil {
		t.Errorf("Send: %v", err)
	}
	st := c.Stats()
	if st.PacketsSent != 1 || st.BytesSent != 5 || st.PacketsRecv != 1 || !st.Connected {
		t.Errorf("stats = %+v", st)
	}

	// A media Send error is passed up.
	m.mu.Lock()
	m.sendErr = errors.New("kcp window full")
	m.mu.Unlock()
	if err := c.Send([]byte("x")); err == nil || !strings.Contains(err.Error(), "window full") {
		t.Errorf("Send error = %v", err)
	}
	// A reconnect callback marks the carrier connected and counts.
	m.mu.Lock()
	reconn := m.reconn
	m.mu.Unlock()
	reconn()
	if c.Stats().Reconnects != 1 {
		t.Errorf("Reconnects = %d, want 1", c.Stats().Reconnects)
	}
}

func TestCarrierRejoinsAfterSessionEnd(t *testing.T) {
	oldFirst, oldMax := rejoinFirstDelay, rejoinMaxDelay
	rejoinFirstDelay, rejoinMaxDelay = 5*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { rejoinFirstDelay, rejoinMaxDelay = oldFirst, oldMax })

	m1 := &fakeMedia{onConnect: make(chan struct{}, 1)}
	m2 := &fakeMedia{onConnect: make(chan struct{}, 1)}
	tc := newTestCarrier(t, m1, m2)
	c := tc.c
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Stop() })
	waitClosed(t, m1.onConnect, "first connect")
	m1.triggerEnded("rejoin test")
	waitClosed(t, m2.onConnect, "second connect")
	if got := tc.joins.Load(); got < 2 {
		t.Errorf("joins = %d, want at least 2", got)
	}
	// The first media was closed on the way out.
	waitFor(t, 5*time.Second, func() bool {
		m1.mu.Lock()
		defer m1.mu.Unlock()
		return m1.closed >= 1
	}, "first media closed")
}

func waitFor(t *testing.T, limit time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

func TestCarrierStopIsIdempotentAndBounded(t *testing.T) {
	oldDeadline := stopDeadline
	stopDeadline = 80 * time.Millisecond
	t.Cleanup(func() { stopDeadline = oldDeadline })

	m := &fakeMedia{onConnect: make(chan struct{}, 1), closeBlock: make(chan struct{})}
	tc := newTestCarrier(t, m)
	c := tc.c
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, m.onConnect, "media connect")

	started := time.Now()
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("Stop took %s, want it bounded by the deadline", elapsed)
	}
	// Idempotent: a second Stop returns at once and does not close again.
	if err := c.Stop(); err != nil {
		t.Fatalf("second Stop: %v", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("second Stop took too long: total %s", elapsed)
	}
	// Let the deferred media close finish so the run goroutine exits.
	close(m.closeBlock)
	waitClosed(t, c.done, "carrier run exit")
	m.mu.Lock()
	closed := m.closed
	m.mu.Unlock()
	if closed != 1 {
		t.Errorf("media closed %d times, want 1", closed)
	}
}

func TestCarrierStopBeforeStartDoesNotWait(t *testing.T) {
	oldDeadline := stopDeadline
	stopDeadline = time.Minute
	t.Cleanup(func() { stopDeadline = oldDeadline })

	c, err := NewTransport("https://calls.myteam.mail.ru/join/"+testRoomHash, nil, transport.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
		t.Fatalf("Stop before Start took %s", elapsed)
	}
}
