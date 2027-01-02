package vkteams

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/engine"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/engine/vkcalls"
	media "github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams/internal/transport/vp8channel"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// The carrier: tunnel bytes ride inside a VP8 video track of a VK Teams call.
// Both ends join the room as guests (no account, see api.go) and connect to
// the call's SFU through the ported olcRTC engine and vp8 channel (NOTICE.md).
//
// The room is a pair: one exit node and one client. Both run the same path:
// the guest join yields the signalling endpoint and ICE servers, the engine
// brings up the WebRTC connection to the SFU, and the vp8 channel carries the
// reliable byte stream (KCP, framed as VP8 keyframes) over the published and
// received video tracks. A guest has no identity in the room beyond the join
// link, so the channel's binding token is derived from the canonical link
// (see internal/transport/common.BindingToken).

const (
	// defaultBatchBytes is the BatchSizeHinter hint: the coalescing batch in
	// one vp8 sample is up to ~60 KB, so a 32 KB batch fits comfortably.
	defaultBatchBytes = 32 * 1024
)

// The timing bounds below are variables so tests can shorten them.
var (
	// stopDeadline bounds Stop: closing the peer connection, leaving the
	// call over the signalling socket and stopping the KCP planes should
	// take well under a second; Stop gives up waiting after this long.
	stopDeadline = 3500 * time.Millisecond

	// rejoinFirstDelay and rejoinMaxDelay space full re-joins when a session
	// ends for good (the engine's reconnect limit or a refused join).
	rejoinFirstDelay = 2 * time.Second
	rejoinMaxDelay   = 60 * time.Second
)

// errNotConnected is returned by Send before the session is up.
var errNotConnected = errors.New("vkteams: not connected")

// Carrier implements transport.Transport over a VK Teams call room.
type Carrier struct {
	*transport.BaseTransport

	room  string // canonical join link
	api   *API
	name  string // guest display name; "" picks a random one per join
	fps   int    // vp8_fps parameter, 0 takes the media default
	batch int    // vp8_batch parameter, 0 takes the media default

	// Hooks replaced in tests: joining the room and opening the engine
	// session over a join.
	join        func(ctx context.Context) (Join, error)
	openSession func(ctx context.Context, j Join, refresh func(context.Context) (engine.Credentials, error)) (engine.Session, error)
	newMedia    func(ctx context.Context, sess engine.Session) (media.Transport, error)

	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
	// started is set by Start: Stop only waits for a run that exists.
	started atomic.Bool

	mu    sync.Mutex
	media media.Transport // media transport of the running session
}

// NewTransport builds the carrier for a VK Teams room link. params:
//
//	"name"       guest display name (default: a random ordinary first name
//	             per join)
//	"vp8_fps"    writer frame rate, 1..240 (default 60, the media layer's)
//	"vp8_batch"  KCP packets per bundled VP8 sample (default 64)
//
// Nothing touches the network until Start.
func NewTransport(roomURL string, params map[string]interface{}, base transport.TransportConfig) (*Carrier, error) {
	_, canonical, err := ParseRoom(roomURL)
	if err != nil {
		return nil, err
	}
	c := &Carrier{
		BaseTransport: transport.NewBaseTransport(base),
		room:          canonical,
		api:           NewAPI(base.Network),
		name:          paramString(params, "name"),
		fps:           paramInt(params, "vp8_fps"),
		batch:         paramInt(params, "vp8_batch"),
		done:          make(chan struct{}),
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.join = c.joinRoom
	c.openSession = c.openEngine
	c.newMedia = c.openMedia
	return c, nil
}

func paramString(params map[string]interface{}, key string) string {
	s, _ := params[key].(string)
	return strings.TrimSpace(s)
}

// paramInt reads an integer parameter given as a number or a string; 0 when
// absent or unreadable (the default).
func paramInt(params map[string]interface{}, key string) int {
	switch v := params[key].(type) {
	case int:
		return v
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return 0
}

// PreferredBatchBytes implements transport.BatchSizeHinter.
func (c *Carrier) PreferredBatchBytes() int { return defaultBatchBytes }

// Start joins the room and brings the session up in the background; Send
// works once IsConnected reports true.
func (c *Carrier) Start() error {
	if c.started.Load() {
		return errors.New("vkteams: already started")
	}
	if err := c.BaseTransport.Start(); err != nil {
		return err
	}
	// Only once the base transport is up: a failed Start must leave nothing
	// for Stop to wait for.
	c.started.Store(true)
	go c.run()
	return nil
}

// Stop leaves the call and stops the carrier. It is idempotent and bounded:
// it waits at most stopDeadline for the session to close (the engine's Close
// sends the signalling hangup, closes the peer connection and the socket,
// and the media layer stops its KCP planes).
func (c *Carrier) Stop() error {
	var err error
	c.stopOnce.Do(func() {
		c.cancel()
		if c.started.Load() {
			timer := time.NewTimer(stopDeadline)
			select {
			case <-c.done:
			case <-timer.C:
				utils.Infof("[vkteams] stop: session did not close within %s", stopDeadline)
			}
			timer.Stop()
		}
		err = c.BaseTransport.Stop()
	})
	return err
}

// Send transmits one message over the room's VP8/KCP channel.
func (c *Carrier) Send(data []byte) error {
	if !c.IsConnected() {
		return errNotConnected
	}
	c.mu.Lock()
	m := c.media
	c.mu.Unlock()
	if m == nil {
		return errNotConnected
	}
	if err := m.Send(data); err != nil {
		return err
	}
	c.RecordSend(len(data))
	return nil
}

// receive delivers one message from the media layer to the transport's
// callback and counts it.
func (c *Carrier) receive(data []byte) {
	c.RecordReceive(len(data))
	c.CallReceive(data)
}

// run keeps a session up until Stop: a session that ends for good is
// joined again after a growing pause.
func (c *Carrier) run() {
	defer close(c.done)
	delay := rejoinFirstDelay
	for {
		if c.ctx.Err() != nil {
			return
		}
		started := time.Now()
		err := c.runOnce()
		if c.ctx.Err() != nil {
			return
		}
		utils.Infof("[vkteams] session ended after %s: %v", time.Since(started).Round(time.Second), err)
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, rejoinMaxDelay)
	}
}

// runOnce joins the room, opens the engine and the media channel and serves
// until the session ends or the carrier stops.
func (c *Carrier) runOnce() error {
	c.SetConnected(false)
	j, err := c.join(c.ctx)
	if err != nil {
		return fmt.Errorf("join: %w", err)
	}
	refresh := func(ctx context.Context) (engine.Credentials, error) {
		j2, err := c.join(ctx)
		if err != nil {
			return engine.Credentials{}, err
		}
		return joinCredentials(j2)
	}
	sess, err := c.openSession(c.ctx, j, refresh)
	if err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	m, err := c.newMedia(c.ctx, sess)
	if err != nil {
		_ = sess.Close()
		return fmt.Errorf("media: %w", err)
	}
	ended := make(chan string, 1)
	m.SetShouldReconnect(func() bool { return c.ctx.Err() == nil })
	m.SetEndedCallback(func(reason string) {
		select {
		case ended <- reason:
		default:
		}
	})
	m.SetReconnectCallback(func() {
		c.RecordReconnect()
		c.SetConnected(true)
	})
	go m.WatchConnection(c.ctx)

	c.mu.Lock()
	c.media = m
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.media == m {
			c.media = nil
		}
		c.mu.Unlock()
		c.SetConnected(false)
		_ = m.Close()
	}()

	if err := m.Connect(c.ctx); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	c.SetConnected(true)
	select {
	case <-c.ctx.Done():
		return nil
	case reason := <-ended:
		return fmt.Errorf("session ended: %s", reason)
	}
}

// joinRoom joins the room as a guest (a fresh guest identity per join).
func (c *Carrier) joinRoom(ctx context.Context) (Join, error) {
	return c.api.Join(ctx, c.room, c.name)
}

// openEngine opens the engine session over a guest join. refresh re-joins
// the room with fresh credentials (a new guest, new endpoint) for the
// engine's own reconnect and its signalling-only guest recruiters.
func (c *Carrier) openEngine(ctx context.Context, j Join, refresh func(context.Context) (engine.Credentials, error)) (engine.Session, error) {
	creds, err := joinCredentials(j)
	if err != nil {
		return nil, err
	}
	return vkcalls.NewTeams(ctx, engine.Config{
		URL:     creds.URL,
		Token:   creds.Token,
		Name:    c.name,
		Extra:   creds.Extra,
		Network: c.BaseTransport.GetConfig().Network,
		Refresh: refresh,
	})
}

// openMedia opens the vp8 channel over the engine session.
func (c *Carrier) openMedia(ctx context.Context, sess engine.Session) (media.Transport, error) {
	cfg := media.Config{
		RoomURL: c.room,
		Name:    c.name,
		OnData:  c.receive,
		Options: vp8channel.Options{FPS: c.fps, BatchSize: c.batch},
	}
	return vp8channel.New(ctx, sess, cfg)
}

// joinCredentials turns a guest join into the engine's credentials: the
// signalling endpoint URL (it carries the join token), the peer-id hint and
// the ICE servers as the JSON document the engine decodes.
func joinCredentials(j Join) (engine.Credentials, error) {
	ice, err := iceServersJSON(j.StunServer, j.TurnServer)
	if err != nil {
		return engine.Credentials{}, err
	}
	extra := map[string]string{"ice_servers": ice}
	if hint := endpointPeerID(j.Endpoint); hint != "" {
		extra["peer_id_hint"] = hint
	}
	return engine.Credentials{URL: j.Endpoint, Token: j.Token, Extra: extra}, nil
}

// endpointPeerID reads the peer id hint the join endpoint's query carries.
func endpointPeerID(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return u.Query().Get("peerId")
}

// iceServersJSON renders the join's stun_server and turn_server as the
// [{"urls":[...],"username":...,"credential":...}] JSON document the engine
// reads (iceServersOf).
func iceServersJSON(stun, turn json.RawMessage) (string, error) {
	servers := []map[string]any{}
	for _, raw := range []json.RawMessage{stun, turn} {
		if len(raw) == 0 || string(raw) == "null" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		entry := map[string]any{}
		switch urls := m["urls"].(type) {
		case string:
			if urls != "" {
				entry["urls"] = []string{urls}
			}
		case []any:
			var list []string
			for _, v := range urls {
				if s, ok := v.(string); ok && s != "" {
					list = append(list, s)
				}
			}
			if len(list) > 0 {
				entry["urls"] = list
			}
		}
		if name, _ := m["username"].(string); name != "" {
			entry["username"] = name
		}
		if cred, _ := m["credential"].(string); cred != "" {
			entry["credential"] = cred
		}
		if len(entry) > 0 {
			servers = append(servers, entry)
		}
	}
	b, err := json.Marshal(servers)
	if err != nil {
		return "", fmt.Errorf("vkteams: ice servers: %w", err)
	}
	return string(b), nil
}
