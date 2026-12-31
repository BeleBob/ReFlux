package transport

import (
	"testing"
	"time"
)

// slowStartTransport is a fake carrier whose Start blocks like a carrier
// that brings its document up over a slow network call (Telemost waits for
// its own timeout).
type slowStartTransport struct {
	*negotiationWire
	delay   time.Duration
	release chan struct{}
}

func (w *slowStartTransport) Start() error {
	select {
	case <-w.release:
	case <-time.After(w.delay):
	}
	return w.negotiationWire.Start()
}

// TestSessionStartLinksInParallel: a carrier whose Start takes 5s (and holds
// the highest priority) must not hold back the handshake on a fast carrier.
func TestSessionStartLinksInParallel(t *testing.T) {
	slow := &slowStartTransport{
		negotiationWire: &negotiationWire{},
		delay:           5 * time.Second,
		release:         make(chan struct{}),
	}
	defer close(slow.release)

	fast, fastExit := &negotiationWire{}, &negotiationWire{}
	fast.peer, fastExit.peer = fastExit, fast

	params := PeerParameters{
		Capabilities:  CapabilityIPv4 | CapabilityTCP | CapabilityUDP,
		MaxPacketSize: 1500,
	}
	client, err := NewSession(params, false)
	if err != nil {
		t.Fatal(err)
	}
	client.helloInterval = 20 * time.Millisecond
	exit, err := NewSession(params, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.AddTransport("slow", slow, testSessionSecret, testSessionCtx, 100); err != nil {
		t.Fatal(err)
	}
	if err := client.AddTransport("fast", fast, testSessionSecret, testSessionCtx, 50); err != nil {
		t.Fatal(err)
	}
	if err := exit.AddTransport("fast", fastExit, testSessionSecret, testSessionCtx, 50); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Stop(); _ = exit.Stop() })

	if err := exit.Start(); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	if err := client.Start(); err != nil {
		t.Fatalf("client Start: %v", err)
	}
	if took := time.Since(began); took >= time.Second {
		t.Fatalf("session became ready in %v with a slow carrier; want < 1s", took)
	}
	if slow.starts() != 0 {
		t.Fatalf("slow carrier started (%d) before the slow Start could finish", slow.starts())
	}
}
