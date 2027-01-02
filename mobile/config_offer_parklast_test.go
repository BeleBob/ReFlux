package mobile

import (
	"encoding/json"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/p1neappleXpress/OpenFlux/share"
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

func offerSpecsParams(t *testing.T, specsJSON string) map[string]interface{} {
	t.Helper()
	specs, _, _, err := parseSessionSpecs(specsJSON)
	if err != nil {
		t.Fatalf("returned specs JSON %q: %v", specsJSON, err)
	}
	if len(specs) != 1 {
		t.Fatalf("returned specs JSON has %d carriers, want 1: %s", len(specs), specsJSON)
	}
	return specs[0].Params
}

// A ConfigOffer without park_last keeps the local park_last both in the
// saved profile and in the specs JSON returned for the app; a URL change
// rebuilds the carrier with it; an offer that names park_last wins; an
// unchanged carrier after the merge is not restarted.
func TestApplyConfigSpecsParkLastOffer(t *testing.T) {
	t.Run("offer without park_last keeps local value", func(t *testing.T) {
		p, _ := newOfferProfile(t, map[string]interface{}{"park_last": "300", "idle_park": "300"})
		builds, mu := stubOfferBuild(t)
		offer := []sessionSpec{{Name: "telemost", Type: "telemost", URL: "https://telemost.yandex.ru/j/1", Priority: 100}}
		returned, err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.specs[0].Params["park_last"]; got != "300" {
			t.Fatalf("local park_last lost from the saved profile: %v", p.specs[0].Params)
		}
		if got := offerSpecsParams(t, returned)["park_last"]; got != "300" {
			t.Fatalf("local park_last lost from the returned specs JSON: %s", returned)
		}
		if got := p.specsJSON; got != returned {
			t.Fatalf("p.specsJSON %q differs from the returned specs %q", got, returned)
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
		returned, err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.specs[0].Params["park_last"]; got != "60" {
			t.Fatalf("saved park_last = %v, want the offer's 60", got)
		}
		if got := offerSpecsParams(t, returned)["park_last"]; got != "60" {
			t.Fatalf("returned park_last = %v, want the offer's 60: %s", got, returned)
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
		returned, err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := p.specs[0].Params["park_last"]; got != "300" {
			t.Fatalf("saved profile lost park_last on URL change: %v", p.specs[0].Params)
		}
		if got := p.specs[0].URL; got != "https://telemost.yandex.ru/j/2" {
			t.Fatalf("saved URL %q, want the offer's", got)
		}
		if got := offerSpecsParams(t, returned)["park_last"]; got != "300" {
			t.Fatalf("returned specs lost park_last on URL change: %s", returned)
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
		returned, err := applyConfigSpecs(p, offer, `{"transports":[]}`, nil)
		if err != nil {
			t.Fatal(err)
		}
		if got := offerSpecsParams(t, returned)["park_last"]; got != "300" {
			t.Fatalf("returned specs lost park_last: %s", returned)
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

// A build error in applyConfigSpecs leaves the saved profile untouched and
// returns the input specs JSON for the error result.
func TestApplyConfigSpecsBuildErrorKeepsProfile(t *testing.T) {
	orig := buildCarrier
	t.Cleanup(func() { buildCarrier = orig })
	buildCarrier = func(string, string, map[string]interface{}, transport.TransportConfig, bool) (transport.Transport, error) {
		return nil, fmt.Errorf("build failed")
	}
	p, _ := newOfferProfile(t, map[string]interface{}{"park_last": "300"})
	before := p.specs[0]
	offer := []sessionSpec{{Name: "telemost", Type: "telemost", URL: "https://telemost.yandex.ru/j/2", Priority: 100}}
	const input = `{"transports":[{"name":"telemost"}]}`
	returned, err := applyConfigSpecs(p, offer, input, nil)
	if err == nil {
		t.Fatal("build failure did not return an error")
	}
	if p.specs[0].URL != before.URL || p.specs[0].Params["park_last"] != "300" {
		t.Fatalf("profile changed after a failed offer: %+v", p.specs[0])
	}
	if returned != input {
		t.Fatalf("returned specs %q on error, want input %q", returned, input)
	}
}

// End to end through ApplyConfigOffer on a live Session: the applied result
// carries the merged local park_last (the contract "returned for the app to
// save"), an unchanged carrier is not restarted, and the restart/error
// branches answer as documented without touching the live profile.
func TestApplyConfigOfferParkLastContract(t *testing.T) {
	const (
		secret = "mobile session test secret"
		ctx    = "https://telemost.yandex.ru/j/ctx"
		base   = "https://telemost.yandex.ru/j/1"
	)
	clientW, exitW := newSwapPair()
	var builds atomic.Int32
	origBuild := buildCarrier
	t.Cleanup(func() { buildCarrier = origBuild })
	buildCarrier = func(typ, url string, params map[string]interface{}, _ transport.TransportConfig, exit bool) (transport.Transport, error) {
		if exit {
			return nil, fmt.Errorf("unexpected exit build")
		}
		builds.Add(1)
		return clientW, nil
	}
	params := transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}
	exitSess, err := transport.NewSession(params, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := exitSess.AddTransport("telemost", exitW, secret, ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := exitSess.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = exitSess.Stop() })

	// A single-carrier share link omits the priority, so the running
	// profile uses the same default (0) for this unchanged-offer check.
	specsJSON := fmt.Sprintf(`{"context":%q,"transports":[
		{"name":"telemost","type":"telemost","url":%q,"params":{"park_last":"300"}}]}`, ctx, base)
	phone, clientSess, err := buildSessionWith(specsJSON, secret, false, sessionOptions{strict: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := phone.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = phone.Stop()
		clearRoute()
		setConfigProfile(nil)
		setClientSession(nil, nil)
	})
	waitUntil(t, "the client Session to connect", clientSess.IsConnected)
	if got := builds.Load(); got != 1 {
		t.Fatalf("initial builds = %d, want 1", got)
	}

	// Applied offer without park_last: returned Specs and the saved profile
	// carry the local park_last; the unchanged carrier is not rebuilt.
	offerCfg := share.Config{
		Name: "offer", Negotiate: true, Secret: secret, Context: ctx,
		Transports: []share.Transport{{Type: "telemost", Name: "telemost", URL: base, Priority: 100}},
	}
	offerLink, err := share.MakeLink(offerCfg)
	if err != nil {
		t.Fatal(err)
	}
	var res configOfferResult
	if err := json.Unmarshal([]byte(ApplyConfigOffer(offerLink)), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "applied" {
		t.Fatalf("offer result = %+v, want applied", res)
	}
	if got := offerSpecsParams(t, res.Specs)["park_last"]; got != "300" {
		t.Fatalf("applied result Specs lost park_last: %s", res.Specs)
	}
	p := currentConfigProfile()
	if p == nil || len(p.specs) != 1 || p.specs[0].Params["park_last"] != "300" {
		t.Fatalf("saved profile lost park_last: %+v", p)
	}
	if p.specs[0].Params["park_last"] != offerSpecsParams(t, p.specsJSON)["park_last"] {
		t.Fatalf("p.specsJSON lost park_last: %s", p.specsJSON)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("unchanged carrier rebuilt: builds = %d, want 1", got)
	}

	// Restart branch: a changed key answers restart with the offer's specs
	// and leaves the live profile alone.
	keyCfg := offerCfg
	keyCfg.Secret = "another long session secret"
	keyLink, err := share.MakeLink(keyCfg)
	if err != nil {
		t.Fatal(err)
	}
	res = configOfferResult{}
	if err := json.Unmarshal([]byte(ApplyConfigOffer(keyLink)), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "restart" || res.Reason != "key_changed" || res.Specs == "" {
		t.Fatalf("changed key result = %+v, want restart key_changed with specs", res)
	}
	if offerSpecsParams(t, res.Specs)["park_last"] != nil {
		t.Fatalf("restart result should carry the offer's specs, got %s", res.Specs)
	}
	if got := currentConfigProfile().specs[0].Params["park_last"]; got != "300" {
		t.Fatalf("live profile changed on restart: %v", got)
	}

	// Error branch: a broken link answers error with no error text empty,
	// and leaves the profile and builds alone.
	res = configOfferResult{}
	if err := json.Unmarshal([]byte(ApplyConfigOffer("not a link")), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "error" || res.Error == "" {
		t.Fatalf("broken link result = %+v, want error", res)
	}
	if got := currentConfigProfile().specs[0].Params["park_last"]; got != "300" {
		t.Fatalf("live profile changed on error: %v", got)
	}
	if got := builds.Load(); got != 1 {
		t.Fatalf("carrier rebuilt on error: builds = %d, want 1", got)
	}

	// Restart when no live profile is connected.
	saved := currentConfigProfile()
	setConfigProfile(nil)
	t.Cleanup(func() { setConfigProfile(saved) })
	res = configOfferResult{}
	if err := json.Unmarshal([]byte(ApplyConfigOffer(offerLink)), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "restart" || res.Reason != "not_connected" || res.Specs == "" {
		t.Fatalf("no profile result = %+v, want restart not_connected with specs", res)
	}
}
