package jitsi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/internal/olcrtc/engine"
	"github.com/p1neappleXpress/OpenFlux/internal/olcrtc/names"
	"github.com/p1neappleXpress/OpenFlux/transport"
	jitsieng "github.com/p1neappleXpress/OpenFlux/transport/jitsi/internal/engine"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// The carrier: tunnel bytes go through a Jitsi Meet room's data channel.
// Both ends join the room as guests (no account, see room.go) and the JVB
// relays frames between their endpoints as EndpointMessage payloads (the
// ported olcRTC jitsi engine, NOTICE.md). One room is one exit node and one
// client.
//
// The two limits below are olcRTC's datachannel semantics, kept here because
// the Jitsi bridge is the service that enforces them:
//
//   - maxPayloadSize (12 KiB) is its MaxPayloadSize: the largest frame the
//     carrier hands to the engine. The JVB EndpointMessage carries the
//     payload base64-encoded inside a JSON message of at most about 16 KiB,
//     and base64 inflates by 4/3, so the raw frame is 3/4 of that.
//   - writeInterval (5 ms) is its WriteInterval, which upstream applies in
//     the record batching above the link: a frame smaller than half a record
//     follows the previous small frame no sooner than this. The bridge
//     queues at most 50 messages per sender and drops the oldest when
//     forwarding falls behind, so a burst of small frames (new connections'
//     SYNs and acks) sent back to back would lose acks; one small frame per
//     interval leaves the queue a quarter of a second to stall. Frames of
//     half a record or more go at once.
const (
	maxPayloadSize      = 12 * 1024
	preferredBatchBytes = maxPayloadSize
	writeInterval       = 5 * time.Millisecond
	smallFrame          = maxPayloadSize / 2
)

// The timing bounds below are variables so tests can shorten them.
var (
	// stopDeadline bounds Stop: closing the engine session (the signalling
	// hangup, the peer connection and the socket) should take well under a
	// second.
	stopDeadline = 3500 * time.Millisecond
	// rejoinFirstDelay and rejoinMaxDelay space full re-joins after a session
	// ended for good (the engine's reconnect limit or a refused join).
	rejoinFirstDelay = 2 * time.Second
	rejoinMaxDelay   = 60 * time.Second
)

// errNotConnected is returned by Send before the bridge is open.
var errNotConnected = errors.New("jitsi: not connected")

// Carrier implements transport.Transport over a Jitsi room's data channel.
type Carrier struct {
	*transport.BaseTransport

	host, room, canonical string
	name                  string // "" picks a random ordinary first name per join

	// Hooks replaced in tests: opening the engine session, the clock and the
	// sleep of the small-frame interval.
	openSession func(ctx context.Context, cfg engine.Config) (engine.Session, error)
	now         func() time.Time
	sleep       func(ctx context.Context, d time.Duration) error

	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	stopOnce sync.Once
	started  atomic.Bool

	mu   sync.Mutex
	sess engine.Session

	paceMu    sync.Mutex
	lastSmall time.Time
}

// NewTransport builds the carrier for a Jitsi room link
// (https://<host>/<room>). params:
//
//	"name"  guest display name (default: a random ordinary first name per join)
//
// Nothing touches the network until Start.
func NewTransport(roomURL string, params map[string]interface{}, base transport.TransportConfig) (*Carrier, error) {
	host, room, canonical, err := ParseRoom(roomURL)
	if err != nil {
		return nil, err
	}
	c := &Carrier{
		BaseTransport: transport.NewBaseTransport(base),
		host:          host,
		room:          room,
		canonical:     canonical,
		name:          paramString(params, "name"),
		done:          make(chan struct{}),
	}
	c.openSession = jitsieng.New
	c.now = time.Now
	c.sleep = sleepCtx
	c.ctx, c.cancel = context.WithCancel(context.Background())
	return c, nil
}

func paramString(params map[string]interface{}, key string) string {
	s, _ := params[key].(string)
	return strings.TrimSpace(s)
}

// PreferredBatchBytes implements transport.BatchSizeHinter.
func (c *Carrier) PreferredBatchBytes() int { return preferredBatchBytes }

// MaxFrame implements transport.FrameLimiter: the engine refuses frames above
// the bridge's message size.
func (c *Carrier) MaxFrame() int { return maxPayloadSize }

// Start joins the room and brings the session up in the background; Send
// works once IsConnected reports true.
func (c *Carrier) Start() error {
	if c.started.Load() {
		return errors.New("jitsi: already started")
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

// Stop leaves the room and stops the carrier. It is idempotent and bounded:
// it waits at most stopDeadline for the session to close (the engine's Close
// leaves the MUC, closes the peer connection and the websocket).
func (c *Carrier) Stop() error {
	var err error
	c.stopOnce.Do(func() {
		c.cancel()
		if c.started.Load() {
			timer := time.NewTimer(stopDeadline)
			select {
			case <-c.done:
			case <-timer.C:
				utils.Infof("[jitsi] stop: session did not close within %s", stopDeadline)
			}
			timer.Stop()
		}
		err = c.BaseTransport.Stop()
	})
	return err
}

// Send hands one frame to the room's data channel.
func (c *Carrier) Send(data []byte) error {
	if !c.IsConnected() {
		return errNotConnected
	}
	c.mu.Lock()
	sess := c.sess
	c.mu.Unlock()
	if sess == nil || !sess.CanSend() {
		return errNotConnected
	}
	if err := c.paceSmall(len(data)); err != nil {
		return err
	}
	if err := sess.Send(data); err != nil {
		return err
	}
	c.RecordSend(len(data))
	return nil
}

// paceSmall keeps at least writeInterval between two small frames (olcRTC's
// datachannel WriteInterval). A frame of half a record or more passes at once.
func (c *Carrier) paceSmall(n int) error {
	if n >= smallFrame {
		return nil
	}
	c.paceMu.Lock()
	defer c.paceMu.Unlock()
	if !c.lastSmall.IsZero() {
		if wait := writeInterval - c.now().Sub(c.lastSmall); wait > 0 {
			if err := c.sleep(c.ctx, wait); err != nil {
				return err
			}
		}
	}
	c.lastSmall = c.now()
	return nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// receive delivers one frame from the engine to the transport's callback.
func (c *Carrier) receive(data []byte) {
	c.RecordReceive(len(data))
	c.CallReceive(data)
}

// run keeps a session up until Stop: a session that ends for good is joined
// again after a growing pause.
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
		utils.Infof("[jitsi] session ended after %s: %v", time.Since(started).Round(time.Second), err)
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, rejoinMaxDelay)
	}
}

// runOnce opens the engine session and serves until it ends or the carrier
// stops.
func (c *Carrier) runOnce() error {
	c.SetConnected(false)
	name := c.name
	if name == "" {
		name = names.GuestName()
	}
	quietJ()
	sess, err := c.openSession(c.ctx, engine.Config{
		URL:     c.host,
		Name:    name,
		Extra:   map[string]string{"room": c.room},
		Network: c.BaseTransport.GetConfig().Network,
		OnData:  c.receive,
	})
	if err != nil {
		return fmt.Errorf("engine: %w", err)
	}
	ended := make(chan string, 1)
	sess.SetShouldReconnect(func() bool { return c.ctx.Err() == nil })
	sess.SetEndedCallback(func(reason string) {
		select {
		case ended <- reason:
		default:
		}
	})
	sess.SetReconnectCallback(func() {
		c.RecordReconnect()
		c.SetConnected(true)
	})
	go sess.WatchConnection(c.ctx)

	c.mu.Lock()
	c.sess = sess
	c.mu.Unlock()
	stopReady := make(chan struct{})
	go func() {
		tick := time.NewTicker(25 * time.Millisecond)
		defer tick.Stop()
		for {
			if sess.CanSend() {
				select {
				case <-stopReady:
					return
				default:
				}
				c.SetConnected(true)
				return
			}
			select {
			case <-stopReady:
				return
			case <-c.ctx.Done():
				return
			case <-tick.C:
			}
		}
	}()
	defer func() {
		close(stopReady)
		c.mu.Lock()
		if c.sess == sess {
			c.sess = nil
		}
		c.mu.Unlock()
		c.SetConnected(false)
		_ = sess.Close()
	}()

	if err := sess.Connect(c.ctx); err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	select {
	case <-c.ctx.Done():
		return nil
	case reason := <-ended:
		return fmt.Errorf("session ended: %s", reason)
	}
}
