package mobile

import (
	"sync"
	"sync/atomic"
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
)

// offerCarrier is a carrier built for the ConfigOffer tests; nothing is
// started, only built and stopped.
type offerCarrier struct {
	starts atomic.Int32
	stops  atomic.Int32
}

func (c *offerCarrier) Start() error                    { c.starts.Add(1); return nil }
func (c *offerCarrier) Stop() error                     { c.stops.Add(1); return nil }
func (c *offerCarrier) Send([]byte) error               { return nil }
func (c *offerCarrier) Receive(func([]byte))            {}
func (c *offerCarrier) IsConnected() bool               { return true }
func (c *offerCarrier) Stats() transport.TransportStats { return transport.TransportStats{} }

type offerBuild struct {
	typ, url string
	params   map[string]interface{}
}

// newOfferProfile builds a client profile with one Telemost carrier whose
// local params are params and a Manager entry for it, ready for
// applyConfigSpecs (the Session is not started: unchanged and replaced
// carriers are enough to observe builds and the saved profile).
func newOfferProfile(t *testing.T, params map[string]interface{}) (*configProfile, *offerCarrier) {
	t.Helper()
	const (
		secret = "mobile session test secret"
		ctx    = "https://telemost.yandex.ru/j/ctx"
	)
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	m := manager.New(sess, nil, secret, ctx)
	raw := &offerCarrier{}
	if err := m.Add("telemost", "telemost", raw, 100, nil); err != nil {
		t.Fatal(err)
	}
	p := &configProfile{
		specs: []sessionSpec{{
			Name: "telemost", Type: "telemost", URL: "https://telemost.yandex.ru/j/1", Priority: 100,
			Params: params,
		}},
		secret: secret, context: ctx, m: m, sess: sess,
		types: map[string]string{"telemost": "telemost"},
		keys:  map[string]string{},
	}
	t.Cleanup(func() {
		_ = sess.Stop()
		setConfigProfile(nil)
		clearRoute()
		setClientSession(nil, nil)
	})
	return p, raw
}

func cloneOfferParams(in map[string]interface{}) map[string]interface{} {
	out := make(map[string]interface{}, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

// stubOfferBuild replaces buildCarrier for the test and records what each
// rebuilt carrier was given.
func stubOfferBuild(t *testing.T) (*[]offerBuild, *sync.Mutex) {
	t.Helper()
	orig := buildCarrier
	t.Cleanup(func() { buildCarrier = orig })
	var mu sync.Mutex
	builds := []offerBuild{}
	buildCarrier = func(typ, url string, params map[string]interface{}, _ transport.TransportConfig, _ bool) (transport.Transport, error) {
		mu.Lock()
		builds = append(builds, offerBuild{typ: typ, url: url, params: cloneOfferParams(params)})
		mu.Unlock()
		return &offerCarrier{}, nil
	}
	return &builds, &mu
}

// A ConfigOffer without park_last keeps the local park_last in the saved
// profile; a URL change rebuilds the carrier with it; an offer that names
// park_last wins; an unchanged carrier after the merge is not restarted.
func TestApplyConfigSpecsParkLastOffer(t *testing.T) {
	t.Setenv("OPENFLUX_IDLE_PING_ACTIVE", "")

	t.Run("offer without park_last keeps local value", func(t *testing.T) {
		p, _ := newOfferProfile(t, map[string]interface{}{"park_last": "300", "idle_park": "300"})
		builds, mu := stubOfferBuild(t)
		offer := []sessionSpec{{Name: "telemost", Type: "telemost", URL: "https://telemost.yandex.ru/j/1", Priority: 100}}
		if err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil); err != nil {
			t.Fatal(err)
		}
		if got := p.specs[0].Params["park_last"]; got != "300" {
			t.Fatalf("local park_last lost from the saved profile: %v", p.specs[0].Params)
		}
		mu.Lock()
		n := len(*builds)
		mu.Unlock()
		if n != 0 {
			t.Fatalf("unchanged carrier rebuilt %d times, want 0", n)
		}
	})

	t.Run("offer park_last wins", func(t *testing.T) {
		p, _ := newOfferProfile(t, map[string]interface{}{"park_last": "300"})
		builds, mu := stubOfferBuild(t)
		offer := []sessionSpec{{Name: "telemost", Type: "telemost", URL: "https://telemost.yandex.ru/j/1", Priority: 100,
			Params: map[string]interface{}{"park_last": "60"}}}
		if err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil); err != nil {
			t.Fatal(err)
		}
		if got := p.specs[0].Params["park_last"]; got != "60" {
			t.Fatalf("saved park_last = %v, want the offer's 60", got)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(*builds) != 1 {
			t.Fatalf("rebuilt %d carriers, want 1", len(*builds))
		}
		if got := (*builds)[0].params["park_last"]; got != "60" {
			t.Fatalf("built carrier park_last = %v, want the offer's 60", got)
		}
	})

	t.Run("URL change rebuilds and keeps local park_last", func(t *testing.T) {
		p, raw := newOfferProfile(t, map[string]interface{}{"park_last": "300"})
		builds, mu := stubOfferBuild(t)
		offer := []sessionSpec{{Name: "telemost", Type: "telemost", URL: "https://telemost.yandex.ru/j/2", Priority: 100}}
		if err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(*builds) != 1 {
			t.Fatalf("rebuilt %d carriers, want 1", len(*builds))
		}
		if (*builds)[0].url != "https://telemost.yandex.ru/j/2" {
			t.Fatalf("built URL %q, want the offer's", (*builds)[0].url)
		}
		if got := (*builds)[0].params["park_last"]; got != "300" {
			t.Fatalf("rebuilt carrier lost local park_last: %v", (*builds)[0].params)
		}
		if raw.stops.Load() != 1 {
			t.Fatalf("old carrier stopped %d times, want 1", raw.stops.Load())
		}
	})

	t.Run("specEqual after merge avoids restart", func(t *testing.T) {
		p, raw := newOfferProfile(t, map[string]interface{}{"park_last": "300"})
		builds, mu := stubOfferBuild(t)
		offer := []sessionSpec{{Name: "telemost", Type: "telemost", URL: "https://telemost.yandex.ru/j/1", Priority: 100}}
		merged := offer[0]
		merged.Params = mergeLocalParams(p.specs[0].Params, merged.Params)
		if !specEqual(p.specs[0], merged) {
			t.Fatalf("specEqual after merge = false: prev=%+v merged=%+v", p.specs[0], merged)
		}
		if err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		n := len(*builds)
		mu.Unlock()
		if n != 0 {
			t.Fatalf("unchanged carrier restarted: %d builds", n)
		}
		if raw.stops.Load() != 0 {
			t.Fatalf("unchanged carrier stopped %d times", raw.stops.Load())
		}
	})
}
