package transport

import (
	"sync"
	"sync/atomic"
	"time"
)

type TransportConfig struct {
	MaxReconnectAttempts int
	ReconnectDelay       time.Duration
	ReconnectMultiplier  float64
	MaxQueueSize         int
	KeepAliveInterval    time.Duration
	// Network the carrier dials through (netbind): "" is the default
	// route, or netbind.NetworkCellular, NetworkWiFi, NetworkEthernet, so
	// a Session's carriers may leave through different networks.
	Network string
}

type Transport interface {
	Start() error
	Stop() error
	Send(data []byte) error
	Receive(callback func([]byte))
	IsConnected() bool
	Stats() TransportStats
}

type TransportStats struct {
	BytesSent     uint64
	BytesReceived uint64
	PacketsSent   uint64
	PacketsRecv   uint64
	Reconnects    uint64
	QueueWaits    uint64
	SendRetries   uint64
	Dropped       uint64
	Connected     bool
	Uptime        time.Duration
}

// BatchSizeHinter is an optional interface a transport implements to raise the
// default coalescing batch size for its carrier. A carrier capped by the number
// of messages per connection rather than by bytes wants each message as large
// as possible: the Mail.ru docs chat channel, for instance, is cut by the
// server's anti-abuse after ~12 messages regardless of their size, so a small
// batch wastes most of the per-connection budget. newLink passes the hint to
// NewBatchedTransport; OPENFLUX_BATCH_BYTES still overrides it.
type BatchSizeHinter interface {
	PreferredBatchBytes() int
}

// WindowHinter is an optional interface for a carrier that moves only a few
// kilobytes a second (a document's cursor channel). InflightBytes is what it
// can have in flight: its rate times its round trip, the round trip taken
// generously. A tunnel's TCP buffers are otherwise sized for a path of
// megabytes a second, thousands of times what such a carrier carries: a
// sender fills them far faster than the carrier drains them, the queue
// behind it grows by seconds and its head is dropped for standing - packets
// the carrier would have delivered, each one a hole TCP waits seconds to
// close. With the hint the tunnel sizes its buffers to the carrier (see
// tunnel.TuneTCPWindow). A Session reports the smallest value over the
// carriers data goes over, and none when one of them says nothing.
type WindowHinter interface {
	InflightBytes() int
}

// UsageNotifier is an optional interface a carrier implements when it can act
// on a hint that real IPv4 data went through it (as opposed to keepalive or
// control traffic): a carrier that parks extra lanes while idle wakes them at
// once, instead of waiting for a data rate a slow link never reaches.
type UsageNotifier interface {
	NotifyUsage()
}

// Waker is an optional interface for a carrier whose lanes may be parked
// while idle (Telemost): Wake asks them to come back into the room before a
// frame goes out, because a parked carrier refuses Send and NotifyUsage
// (called only after a successful Send) would come too late. It must not
// block; the join and the Session handshake happen in the background.
type Waker interface {
	Wake()
}

// WakeOnDataer is an optional interface for a carrier that may park its last
// lane while idle (Telemost with park_last set): true makes Session.Send
// wake it even when OPENFLUX_WAKE_ON_SEND is off, because with every lane
// parked Send fails and NotifyUsage (after a successful Send) never runs.
type WakeOnDataer interface {
	WakeOnData() bool
}

func DefaultConfig() TransportConfig {
	return TransportConfig{
		MaxReconnectAttempts: 999999,
		ReconnectDelay:       0,
		ReconnectMultiplier:  1.1,
		MaxQueueSize:         1024,
		KeepAliveInterval:    10 * time.Second,
	}
}

type BaseTransport struct {
	config    TransportConfig
	running   atomic.Int32
	connected atomic.Int32
	stats     TransportStats
	startTime time.Time

	receiveCallback func([]byte)
	Mu              sync.RWMutex

	reconnectAttempts atomic.Int32

	// done is closed by Stop. Subclasses can select on Done() to
	// interrupt sleeps and backoff loops.
	done     chan struct{}
	doneOnce sync.Once
}

func NewBaseTransport(config TransportConfig) *BaseTransport {
	return &BaseTransport{
		config:    config,
		startTime: time.Now(),
		done:      make(chan struct{}),
	}
}

func (b *BaseTransport) Start() error {
	b.doneOnce = sync.Once{}
	b.done = make(chan struct{})
	b.running.Store(1)
	b.startTime = time.Now()
	return nil
}

func (b *BaseTransport) Stop() error {
	b.running.Store(0)
	b.connected.Store(0)
	if b.done != nil {
		b.doneOnce.Do(func() { close(b.done) })
	}
	return nil
}

// Done returns a channel that closes when the transport is stopped.
// Subclasses and callers can select on it to interrupt sleeps.
func (b *BaseTransport) Done() <-chan struct{} {
	b.Mu.RLock()
	d := b.done
	b.Mu.RUnlock()
	if d == nil {
		// Never started; return a channel that blocks forever.
		return make(chan struct{})
	}
	return d
}

func (b *BaseTransport) IsRunning() bool {
	return b.running.Load() == 1
}

func (b *BaseTransport) IsConnected() bool {
	return b.connected.Load() == 1
}

func (b *BaseTransport) SetConnected(connected bool) {
	if connected {
		b.connected.Store(1)
	} else {
		b.connected.Store(0)
	}
}

func (b *BaseTransport) Receive(callback func([]byte)) {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	b.receiveCallback = callback
}

func (b *BaseTransport) CallReceive(data []byte) {
	b.Mu.RLock()
	cb := b.receiveCallback
	b.Mu.RUnlock()
	if cb != nil {
		cb(data)
	}
}

func (b *BaseTransport) GetSession(accessor func(interface{})) {
	b.Mu.RLock()
	defer b.Mu.RUnlock()
	// This is a helper for subclasses
}

func (b *BaseTransport) Stats() TransportStats {
	return TransportStats{
		BytesSent:     atomic.LoadUint64(&b.stats.BytesSent),
		BytesReceived: atomic.LoadUint64(&b.stats.BytesReceived),
		PacketsSent:   atomic.LoadUint64(&b.stats.PacketsSent),
		PacketsRecv:   atomic.LoadUint64(&b.stats.PacketsRecv),
		Reconnects:    uint64(b.reconnectAttempts.Load()),
		Connected:     b.IsConnected(),
		Uptime:        time.Since(b.startTime),
	}
}

func (b *BaseTransport) RecordSend(bytes int) {
	atomic.AddUint64(&b.stats.BytesSent, uint64(bytes))
	atomic.AddUint64(&b.stats.PacketsSent, 1)
}

func (b *BaseTransport) RecordReceive(bytes int) {
	atomic.AddUint64(&b.stats.BytesReceived, uint64(bytes))
	atomic.AddUint64(&b.stats.PacketsRecv, 1)
}

func (b *BaseTransport) RecordReconnect() {
	b.reconnectAttempts.Add(1)
}

func (b *BaseTransport) GetConfig() TransportConfig {
	return b.config
}
