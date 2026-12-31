package mobile

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/control"
)

// swapWire is one end of an in-process carrier pair. Its send loop keeps
// frames in order; hold can stop delivery of everything sent on this wire.
type swapWire struct {
	peer   *swapWire
	hold   <-chan struct{}
	mu     sync.Mutex
	cb     func([]byte)
	once   sync.Once
	wire   chan []byte
	alive  atomic.Bool
	starts atomic.Int32
	stops  atomic.Int32
}

func newSwapPair() (*swapWire, *swapWire) {
	a, b := &swapWire{}, &swapWire{}
	a.peer, b.peer = b, a
	return a, b
}

func (w *swapWire) Start() error {
	w.starts.Add(1)
	w.alive.Store(true)
	w.once.Do(func() {
		w.wire = make(chan []byte, 4096)
		go func() {
			for b := range w.wire {
				if w.hold != nil {
					<-w.hold
				}
				p := w.peer
				if p == nil {
					continue
				}
				p.mu.Lock()
				cb := p.cb
				p.mu.Unlock()
				if cb != nil {
					cb(b)
				}
			}
		}()
	})
	return nil
}

func (w *swapWire) Stop() error {
	w.stops.Add(1)
	w.alive.Store(false)
	return nil
}

func (w *swapWire) Send(b []byte) error {
	if !w.alive.Load() {
		return nil
	}
	w.mu.Lock()
	wire := w.wire
	w.mu.Unlock()
	if wire == nil {
		return nil
	}
	select {
	case wire <- append([]byte(nil), b...):
	default:
		return fmt.Errorf("swap wire queue full")
	}
	return nil
}

func (w *swapWire) Receive(cb func([]byte)) {
	w.mu.Lock()
	w.cb = cb
	w.mu.Unlock()
}

func (w *swapWire) IsConnected() bool { return w.alive.Load() }

func (w *swapWire) Stats() transport.TransportStats {
	return transport.TransportStats{Connected: w.alive.Load()}
}

func (w *swapWire) started() int32 { return w.starts.Load() }
func (w *swapWire) stopped() int32 { return w.stops.Load() }

// Two carriers are running; a ConfigOffer replaces one document with a new
// one, leaving the other untouched. The Session stays up: traffic goes over
// the untouched carrier while the new one starts, the new carrier becomes
// heard by a pong, and the old carrier is torn down. A changed key asks for
// the old full restart instead.
func TestSessionHotSwapCarrierKeepsSession(t *testing.T) {
	const (
		secret = "mobile session test secret"
		ctx    = "https://doc.example/context"
	)
	oldClient, oldExit := newSwapPair()
	secondClient, secondExit := newSwapPair()
	newClient, newExit := newSwapPair()
	gate := make(chan struct{})
	newClient.hold = gate

	wires := map[string]*swapWire{
		"https://doc.example/old":    oldClient,
		"https://doc.example/second": secondClient,
		"https://doc.example/new":    newClient,
	}
	origBuild := buildCarrier
	t.Cleanup(func() { buildCarrier = origBuild })
	buildCarrier = func(typ, url string, params map[string]interface{}, config transport.TransportConfig, exit bool) (transport.Transport, error) {
		if exit {
			return nil, fmt.Errorf("unexpected exit build for %s", url)
		}
		w, ok := wires[url]
		if !ok {
			return nil, fmt.Errorf("unexpected carrier %s %s", typ, url)
		}
		return w, nil
	}

	params := transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}
	exitSess, err := transport.NewSession(params, true)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range []struct {
		name string
		raw  transport.Transport
		prio int
	}{
		{"old", oldExit, 100},
		{"second", secondExit, 90},
		{"new", newExit, 100},
	} {
		if err := exitSess.AddTransport(l.name, l.raw, secret, ctx, l.prio); err != nil {
			t.Fatal(err)
		}
	}
	got := make(chan []byte, 8)
	exitSess.Receive(func(p []byte) { got <- append([]byte(nil), p...) })
	if err := exitSess.Start(); err != nil {
		t.Fatal(err)
	}
	defer exitSess.Stop()

	specs := fmt.Sprintf(`{"context":%q,"transports":[
		{"name":"old","type":"yandex","url":"https://doc.example/old","priority":100},
		{"name":"second","type":"mailru","url":"https://doc.example/second","priority":90}]}`, ctx)
	phone, clientSess, err := buildSessionWith(specs, secret, false, sessionOptions{strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = phone.Stop()
		Stop()
		_ = exitSess.Stop()
	})
	waitUntil(t, "both initial carriers heard", func() bool {
		return len(clientSess.LiveTransports()) == 2
	})

	offerCfg := share.Config{
		Name: "hot swap", Negotiate: true, Secret: secret, Context: ctx,
		Transports: []share.Transport{
			{Type: "yandex", Name: "new", URL: "https://doc.example/new", Priority: 100},
			{Type: "mailru", Name: "second", URL: "https://doc.example/second", Priority: 90},
		},
	}
	offerLink, err := share.MakeLink(offerCfg)
	if err != nil {
		t.Fatal(err)
	}
	offerLink = strings.Replace(offerLink, "openflux://", "reflux://", 1)
	offerBody, err := (&control.ConfigOffer{Link: offerLink, Version: 2}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	resJSON := ApplyConfigOffer(string(offerBody))
	var res configOfferResult
	if err := json.Unmarshal([]byte(resJSON), &res); err != nil {
		t.Fatalf("result %s: %v", resJSON, err)
	}
	if res.Status != "applied" || res.Version != 2 || res.Secret != secret || res.Specs == "" {
		t.Fatalf("ConfigOffer result = %+v, want applied with the new profile", res)
	}
	if oldClient.stopped() == 0 {
		t.Fatal("the old carrier was not stopped")
	}
	if newClient.started() == 0 {
		t.Fatal("the new carrier was not started")
	}
	if got := clientSess.Transports(); len(got) != 2 || got[0] != "new" || got[1] != "second" {
		t.Fatalf("transports after swap = %v, want [new second]", got)
	}
	waitUntil(t, "only the untouched second carrier live during the swap", func() bool {
		live := clientSess.LiveTransports()
		return len(live) == 1 && live[0] == "second"
	})
	if got := CurrentTransports(); got != "second" {
		t.Fatalf("CurrentTransports = %q during swap, want second", got)
	}
	if err := clientSess.Send(hotSwapPacket()); err != nil {
		t.Fatalf("send during swap: %v", err)
	}
	select {
	case <-got:
	case <-time.After(3 * time.Second):
		t.Fatal("traffic did not cross the untouched second carrier during the swap")
	}

	// The new carrier becomes heard when its ping gets the exit's pong.
	close(gate)
	waitUntil(t, "the new carrier heard", func() bool {
		for _, l := range clientSess.LinkStatuses() {
			if l.Name == "new" {
				return l.Live && l.HeardMs != 0
			}
		}
		return false
	})
	live := clientSess.LiveTransports()
	if len(live) != 2 || live[0] != "new" || live[1] != "second" {
		t.Fatalf("live transports after the swap = %v, want [new second]", live)
	}

	// A changed key cannot be hot-swapped: the result asks for a restart.
	keyCfg := offerCfg
	keyCfg.Secret = "another long session secret"
	keyLink, err := share.MakeLink(keyCfg)
	if err != nil {
		t.Fatal(err)
	}
	keyBody, err := (&control.ConfigOffer{Link: keyLink, Version: 3}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	resJSON = ApplyConfigOffer(string(keyBody))
	res = configOfferResult{}
	if err := json.Unmarshal([]byte(resJSON), &res); err != nil {
		t.Fatalf("result %s: %v", resJSON, err)
	}
	if res.Status != "restart" || res.Reason != "key_changed" || res.Secret != keyCfg.Secret {
		t.Fatalf("changed key result = %+v, want restart key_changed", res)
	}
	if got := clientSess.Transports(); len(got) != 2 || got[0] != "new" || got[1] != "second" {
		t.Fatalf("a key change must leave the live session alone, transports = %v", got)
	}
}

func hotSwapPacket() []byte {
	p := make([]byte, 28)
	p[0] = 0x45
	binary.BigEndian.PutUint16(p[2:4], uint16(len(p)))
	p[9] = 17
	return p
}
