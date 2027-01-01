package mobile

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/control"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
)

// A spec whose carrier this build does not have yet (vkteams answers
// vkteams.ErrCarrierNotReady while its carrier lands in a later stage) is
// skipped with a log line: the rest of the profile runs instead of the
// session failing. A profile with nothing but unready carriers is a clear
// error.
func TestBuildSessionSkipsCarrierNotReady(t *testing.T) {
	const (
		secret = "mobile session test secret"
		room   = "https://calls.myteam.mail.ru/join/AbCdEf123456"
	)
	clientWire, _ := newSwapPair()
	origBuild := buildCarrier
	t.Cleanup(func() { buildCarrier = origBuild })
	buildCarrier = func(typ, url string, params map[string]interface{}, config transport.TransportConfig, exit bool) (transport.Transport, error) {
		if typ == "vkteams" {
			return nil, vkteams.ErrCarrierNotReady
		}
		return clientWire, nil
	}

	only := fmt.Sprintf(`[{"name":"vkteams","type":"vkteams","url":%q,"priority":50}]`, room)
	if _, _, err := buildSessionWith(only, secret, false, sessionOptions{strict: true}); err == nil || !strings.Contains(err.Error(), "нет ни одного транспорта") {
		t.Fatalf("all-unready profile: %v, want the no-usable-transport error", err)
	}

	specs := fmt.Sprintf(`[{"name":"mailru","type":"mailru","url":"https://cloud.example/m","priority":100},{"name":"vkteams","type":"vkteams","url":%q,"priority":50}]`, room)
	phone, sess, err := buildSessionWith(specs, secret, false, sessionOptions{strict: true})
	if err != nil {
		t.Fatalf("buildSessionWith with an unready spec: %v", err)
	}
	t.Cleanup(func() {
		_ = phone.Stop()
		Stop()
	})
	if got := sess.Transports(); len(got) != 1 || got[0] != "mailru" {
		t.Fatalf("session transports = %v, want [mailru] (the vkteams spec skipped)", got)
	}
}

// A ConfigOffer that adds a carrier this build does not have (vkteams
// ErrCarrierNotReady) is applied without the unready carrier: the live
// session keeps its carriers, the saved profile leaves it out, and an offer
// with nothing this build can run is an error that leaves the session alone.
func TestConfigOfferSkipsCarrierNotReady(t *testing.T) {
	const (
		secret = "mobile session test secret"
		ctx    = "https://doc.example/context"
		room   = "https://calls.myteam.mail.ru/join/AbCdEf123456"
	)
	oldClient, oldExit := newSwapPair()
	origBuild := buildCarrier
	t.Cleanup(func() { buildCarrier = origBuild })
	buildCarrier = func(typ, url string, params map[string]interface{}, config transport.TransportConfig, exit bool) (transport.Transport, error) {
		if exit {
			return nil, fmt.Errorf("unexpected exit build for %s", url)
		}
		if typ == "vkteams" {
			return nil, vkteams.ErrCarrierNotReady
		}
		if url == "https://doc.example/old" {
			return oldClient, nil
		}
		return nil, fmt.Errorf("unexpected carrier %s %s", typ, url)
	}

	params := transport.PeerParameters{
		Capabilities:  transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}
	exitSess, err := transport.NewSession(params, true)
	if err != nil {
		t.Fatal(err)
	}
	if err := exitSess.AddTransport("old", oldExit, secret, ctx, 100); err != nil {
		t.Fatal(err)
	}
	if err := exitSess.Start(); err != nil {
		t.Fatal(err)
	}
	defer exitSess.Stop()

	specs := fmt.Sprintf(`{"context":%q,"transports":[
		{"name":"old","type":"yandex","url":"https://doc.example/old","priority":100}]}`, ctx)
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
	})
	waitUntil(t, "the initial carrier heard", func() bool {
		return len(clientSess.LiveTransports()) == 1
	})

	offer := share.Config{
		Name: "unready offer", Negotiate: true, Secret: secret, Context: ctx,
		Transports: []share.Transport{
			{Type: "yandex", Name: "old", URL: "https://doc.example/old", Priority: 100},
			{Type: "vkteams", Name: "vkteams", URL: room, Priority: 50},
		},
	}
	link, err := share.MakeLink(offer)
	if err != nil {
		t.Fatal(err)
	}
	body, err := (&control.ConfigOffer{Link: link, Version: 2}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	var res configOfferResult
	if err := json.Unmarshal([]byte(ApplyConfigOffer(string(body))), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "applied" {
		t.Fatalf("offer with an unready carrier: %+v, want applied", res)
	}
	if got := clientSess.Transports(); len(got) != 1 || got[0] != "old" {
		t.Fatalf("session transports after the offer = %v, want [old]", got)
	}
	if strings.Contains(res.Specs, "vkteams") {
		t.Errorf("saved profile keeps the unready carrier: %s", res.Specs)
	}
	parsed, parsedCtx, _, err := parseSessionSpecs(res.Specs)
	if err != nil || parsedCtx != ctx || len(parsed) != 1 || parsed[0].Name != "old" {
		t.Errorf("saved profile = %+v (ctx %q), err %v", parsed, parsedCtx, err)
	}

	// An offer where nothing is usable is refused and the live session is
	// left as it was.
	bad := share.Config{
		Name: "unready only", Negotiate: true, Secret: secret, Context: ctx,
		Transports: []share.Transport{{Type: "vkteams", Name: "vkteams", URL: room, Priority: 50}},
	}
	link, err = share.MakeLink(bad)
	if err != nil {
		t.Fatal(err)
	}
	body, err = (&control.ConfigOffer{Link: link, Version: 3}).Encode()
	if err != nil {
		t.Fatal(err)
	}
	res = configOfferResult{}
	if err := json.Unmarshal([]byte(ApplyConfigOffer(string(body))), &res); err != nil {
		t.Fatal(err)
	}
	if res.Status != "error" {
		t.Fatalf("all-unready offer: %+v, want error", res)
	}
	if got := clientSess.Transports(); len(got) != 1 || got[0] != "old" {
		t.Fatalf("session transports after the refused offer = %v, want [old]", got)
	}
}
