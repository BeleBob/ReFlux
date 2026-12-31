package mobile

import (
	"bytes"
	"compress/gzip"
	"net/netip"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/routing"
	"github.com/p1neappleXpress/OpenFlux/transport"
)

func writeRoutingFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "routing.dat.gz")
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(testRoutingData))
	w.Close()
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

type readyTransport struct {
	started chan struct{}
	stopped atomic.Bool
}

func (t *readyTransport) Start() error                    { close(t.started); return nil }
func (t *readyTransport) Stop() error                     { t.stopped.Store(true); return nil }
func (t *readyTransport) Send([]byte) error               { return nil }
func (t *readyTransport) Receive(func([]byte))            {}
func (t *readyTransport) IsConnected() bool               { return true }
func (t *readyTransport) Stats() transport.TransportStats { return transport.TransportStats{} }

// The routing lists are 1.7 MB of gzip and take a few hundred milliseconds
// to load: startPacket must not wait for them before starting the carriers.
// It used to call newRouter() first, so the first connect after the lists or
// the settings changed held the transport back for that whole time.
func TestRoutingLoadDoesNotHoldUpTransportStart(t *testing.T) {
	Stop()
	oldLoad := loadRoutingFile
	var releaseOnce sync.Once
	release := make(chan struct{})
	releaseLoad := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(func() {
		releaseLoad()
		Stop()
		SetRouting("", "", "")
		loadRoutingFile = oldLoad
		routingSetup.mu.Lock()
		routingSetup.data, routingSetup.dataStamp = nil, ""
		routingSetup.mu.Unlock()
	})

	path := writeRoutingFile(t)
	if msg := SetRouting(`{"mode":"russia"}`, path, ""); msg != "" {
		t.Fatal(msg)
	}
	loadStarted := make(chan struct{})
	loadRoutingFile = func(p string) (*routing.Data, error) {
		close(loadStarted)
		<-release
		return oldLoad(p)
	}

	tr := &readyTransport{started: make(chan struct{})}
	done := make(chan string, 1)
	go func() {
		done <- startPacket(func() (transport.Transport, error) { return tr, nil })
	}()

	select {
	case <-loadStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("the routing load never started")
	}
	select {
	case <-tr.started:
	case <-time.After(2 * time.Second):
		releaseLoad()
		<-done
		t.Fatal("the carrier start waited for the routing lists")
	}
	releaseLoad()
	select {
	case msg := <-done:
		if msg != "" {
			t.Fatalf("start: %q", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the start did not finish")
	}
	pr := active.Load()
	if pr == nil {
		t.Fatal("the router was not installed after the lists loaded")
	}
	if got := pr.router.Decide("ya.ru.", netip.MustParseAddr("5.255.255.242")); got != routing.Direct {
		t.Errorf("ya.ru decided %v, want direct", got)
	}
}

// PreloadRouting loads the lists ahead of a start; the router built later
// then reuses them instead of reading the file again.
func TestPreloadRoutingLoadsAheadOfStart(t *testing.T) {
	Stop()
	oldLoad := loadRoutingFile
	var loads atomic.Int32
	loadRoutingFile = func(p string) (*routing.Data, error) {
		loads.Add(1)
		return oldLoad(p)
	}
	t.Cleanup(func() {
		Stop()
		SetRouting("", "", "")
		loadRoutingFile = oldLoad
		routingSetup.mu.Lock()
		routingSetup.data, routingSetup.dataStamp = nil, ""
		routingSetup.mu.Unlock()
	})

	path := writeRoutingFile(t)
	if msg := SetRouting(`{"mode":"russia"}`, path, ""); msg != "" {
		t.Fatal(msg)
	}
	PreloadRouting()
	if got := loads.Load(); got != 1 {
		t.Fatalf("PreloadRouting loaded the lists %d times, want 1", got)
	}
	r := newRouter()
	if r == nil || r.Decide("ya.ru.", netip.MustParseAddr("5.255.255.242")) != routing.Direct {
		t.Fatal("the router did not reuse the preloaded lists")
	}
	if got := loads.Load(); got != 1 {
		t.Errorf("newRouter loaded the lists again: %d loads", got)
	}
}
