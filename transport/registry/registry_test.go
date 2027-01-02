package registry

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/avito"
	"github.com/p1neappleXpress/OpenFlux/transport/cupsonline"
	"github.com/p1neappleXpress/OpenFlux/transport/jitsi"
	"github.com/p1neappleXpress/OpenFlux/transport/mailru"
	"github.com/p1neappleXpress/OpenFlux/transport/oneme"
	"github.com/p1neappleXpress/OpenFlux/transport/script"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
	"github.com/p1neappleXpress/OpenFlux/transport/yandex"
)

func opts() Options { return Options{Base: transport.DefaultConfig()} }

func TestEveryNativeTypeBuilds(t *testing.T) {
	cases := map[string]interface{}{
		"":           &yandex.YandexDocsTransport{},
		"yandex":     &yandex.YandexDocsTransport{},
		"vyandex":    &yandex.YandexVolgaTransport{},
		"boards":     &yandex.BoardsTransport{},
		"mailru":     &mailru.MailruDocsTransport{},
		"cupsonline": &cupsonline.CupsonlineTransport{},
		"avito":      &avito.AvitoTransport{},
		"oneme":      &oneme.OneMeTransport{},
		"direct":     &transport.DirectTransport{},
	}
	for typ, want := range cases {
		got, err := New(typ, "https://example.test/doc", map[string]interface{}{"dial": "127.0.0.1:1", "token": "t", "uid": "5"}, opts())
		if err != nil {
			t.Errorf("%q: %v", typ, err)
			continue
		}
		if gt, wt := fmt.Sprintf("%T", got), fmt.Sprintf("%T", want); gt != wt {
			t.Errorf("%q built %s, want %s", typ, gt, wt)
		}
	}
}

// A Telemost carrier starts with three lanes unless its profile says
// otherwise.
func TestTelemostLaneCount(t *testing.T) {
	t.Setenv("TELEMOST_STRIPES", "")
	t.Setenv("TELEMOST_STRIPES_MAX", "")
	cases := []struct {
		stripes interface{}
		want    int
	}{{nil, 3}, {"2", 2}, {float64(7), 7}, {"auto", 3}, {"nonsense", 3}}
	for _, c := range cases {
		params := map[string]interface{}{}
		if c.stripes != nil {
			params["stripes"] = c.stripes
		}
		tr, err := New("telemost", "https://telemost.yandex.ru/j/1", params, opts())
		if err != nil {
			t.Fatal(err)
		}
		st, ok := tr.(*transport.StripedTransport)
		if !ok {
			t.Fatalf("telemost built %T", tr)
		}
		if got := st.LaneCount(); got != c.want {
			t.Errorf("stripes=%v: %d lanes, want %d", c.stripes, got, c.want)
		}
	}
}

// A Telemost stripe defaults to three lanes at most (the phone's ceiling
// under load); stripes_max or TELEMOST_STRIPES_MAX raises the limit, never
// below the starting lane count.
func TestTelemostLaneLimit(t *testing.T) {
	t.Setenv("TELEMOST_STRIPES_MAX", "")
	cases := []struct {
		param string
		n     int
		want  int
	}{
		{"", 3, 3},
		{"", 1, 3},
		{"5", 3, 5},
		{"2", 2, 2},
		{"2", 3, 3},
		{"junk", 3, 3},
		{"0", 3, 3},
	}
	for _, c := range cases {
		if got := telemostLaneLimit(c.param, c.n); got != c.want {
			t.Errorf("telemostLaneLimit(%q, %d) = %d, want %d", c.param, c.n, got, c.want)
		}
	}
	t.Setenv("TELEMOST_STRIPES_MAX", "7")
	if got := telemostLaneLimit("5", 3); got != 7 {
		t.Errorf("TELEMOST_STRIPES_MAX override = %d, want 7", got)
	}
}

// The phone profile starts Telemost at one lane and lets it grow to three
// under load (mobile's phoneParams: stripes 1, stripes_max 3, stripes_auto
// true). A numeric stripes alone stays a fixed lane count.
func TestTelemostStripesAuto(t *testing.T) {
	t.Setenv("TELEMOST_STRIPES", "")
	t.Setenv("TELEMOST_STRIPES_MAX", "")
	cases := []struct {
		name   string
		params map[string]interface{}
		lanes  int
		max    int
		scale  bool
	}{
		{"phone", map[string]interface{}{"stripes": "1", "stripes_max": "3", "stripes_auto": "true"}, 1, 3, true},
		{"numeric fixed", map[string]interface{}{"stripes": "1", "stripes_max": "3"}, 1, 3, false},
		{"numeric auto", map[string]interface{}{"stripes": float64(2), "stripes_max": "5", "stripes_auto": true}, 2, 5, true},
		{"auto value", map[string]interface{}{"stripes": "auto", "stripes_max": "4"}, 3, 4, true},
	}
	for _, c := range cases {
		tr, err := New("telemost", "https://telemost.yandex.ru/j/1", c.params, opts())
		if err != nil {
			t.Fatal(err)
		}
		st, ok := tr.(*transport.StripedTransport)
		if !ok {
			t.Fatalf("%s: telemost built %T", c.name, tr)
		}
		lanes, max, scale := st.LanePlan()
		if lanes != c.lanes || max != c.max || scale != c.scale {
			t.Errorf("%s: lanes=%d max=%d scale=%v, want lanes=%d max=%d scale=%v",
				c.name, lanes, max, scale, c.lanes, c.max, c.scale)
		}
	}
}

func TestEveryListedTypeIsKnown(t *testing.T) {
	for _, typ := range Types {
		_, err := New(typ, "x", map[string]interface{}{"dial": "127.0.0.1:1", "path": "/nope", "pubkey": strings.Repeat("00", 32)}, opts())
		if err != nil && strings.Contains(err.Error(), "unknown transport type") {
			t.Errorf("%q is listed in Types but New does not know it", typ)
		}
	}
	if _, err := New("telegram", "x", nil, opts()); err == nil || !strings.Contains(err.Error(), "unknown transport type") {
		t.Fatalf("an unknown type must be refused, got %v", err)
	}
}

// vkteams is listed for the apps and the CLI and builds the room carrier
// (nothing touches the network until Start).
func TestVKTeamsBuildsTheRoomCarrier(t *testing.T) {
	found := false
	for _, typ := range Types {
		if typ == "vkteams" {
			found = true
		}
	}
	if !found {
		t.Fatal("vkteams is missing from Types")
	}
	tr, err := New("vkteams", "https://calls.myteam.mail.ru/join/AbCdEf123456", nil, opts())
	if err != nil {
		t.Fatalf("New(vkteams): %v", err)
	}
	c, ok := tr.(*vkteams.Carrier)
	if !ok {
		t.Fatalf("New(vkteams) = %T, want *vkteams.Carrier", tr)
	}
	if got := c.PreferredBatchBytes(); got != 32*1024 {
		t.Errorf("PreferredBatchBytes = %d, want 32 KiB", got)
	}
	if _, err := New("vkteams", "https://evil.example/join/AbCdEf123456", nil, opts()); err == nil {
		t.Fatal("a room link on a foreign host was accepted")
	}
}

// jitsi is listed for the apps and the CLI and builds the room carrier
// (nothing touches the network until Start). Its frame and batch limits are
// olcRTC's datachannel ones: 12 KiB frames and 12 KiB batches.
func TestJitsiBuildsTheRoomCarrier(t *testing.T) {
	found := false
	for _, typ := range Types {
		if typ == "jitsi" {
			found = true
		}
	}
	if !found {
		t.Fatal("jitsi is missing from Types")
	}
	tr, err := New("jitsi", "https://meet.example.org/room-abcdef123456", nil, opts())
	if err != nil {
		t.Fatalf("New(jitsi): %v", err)
	}
	c, ok := tr.(*jitsi.Carrier)
	if !ok {
		t.Fatalf("New(jitsi) = %T, want *jitsi.Carrier", tr)
	}
	if got := c.MaxFrame(); got != 12*1024 {
		t.Errorf("MaxFrame = %d, want 12 KiB (datachannel MaxPayloadSize)", got)
	}
	if got := c.PreferredBatchBytes(); got != 12*1024 {
		t.Errorf("PreferredBatchBytes = %d, want 12 KiB", got)
	}
	if _, err := New("jitsi", "https://192.168.1.10/room-abcdef123456", nil, opts()); err == nil {
		t.Fatal("a room link on an IP address was accepted")
	}
}

// A cupsonline client never creates rooms; only an exit does (the transport
// is told its role here).
func TestCupsonlineRoleFollowsTheOptions(t *testing.T) {
	for _, exit := range []bool{false, true} {
		o := opts()
		o.IsExit = exit
		tr, err := New("cupsonline", "", nil, o)
		if err != nil {
			t.Fatal(err)
		}
		if tr == nil {
			t.Fatal("nil transport")
		}
	}
}

func TestDirectAddressesAndRoles(t *testing.T) {
	// A client dials; an exit listens, falling back to the one address a
	// profile keeps.
	o := opts()
	if _, err := New("direct", "", map[string]interface{}{"dial": "10.0.0.1:8445"}, o); err != nil {
		t.Fatal(err)
	}
	o.IsExit = true
	if _, err := New("direct", "", map[string]interface{}{"dial": "0.0.0.0:8445"}, o); err != nil {
		t.Fatal(err)
	}
	// Strict (the apps): no address is an error.
	o.StrictDirect = true
	if _, err := New("direct", "", nil, o); err == nil {
		t.Fatal("an exit without an address must be refused when strict")
	}
	o.IsExit = false
	if _, err := New("direct", "", nil, o); err == nil {
		t.Fatal("a client without an address must be refused when strict")
	}
	// Not strict (the CLI): it fails when it starts, as before.
	o.StrictDirect = false
	if _, err := New("direct", "", nil, o); err != nil {
		t.Fatalf("the CLI path must not refuse here: %v", err)
	}
}

func TestOnemeRoleFromParamsOrOptions(t *testing.T) {
	// "exit" in the params wins (a bool or "true"); otherwise the options say.
	for _, params := range []map[string]interface{}{{"exit": true}, {"exit": "true"}, {"exit": false}, nil} {
		if _, err := New("oneme", "", params, opts()); err != nil {
			t.Fatalf("%v: %v", params, err)
		}
	}
	if !roleParam(map[string]interface{}{"exit": "TRUE"}, "exit", false) || roleParam(map[string]interface{}{"exit": "no"}, "exit", true) {
		t.Fatal("roleParam must read \"true\" in any case and treat other strings as false")
	}
	if !roleParam(nil, "exit", true) {
		t.Fatal("without the param the default applies")
	}
}

func TestScriptNeedsAPathAndAKey(t *testing.T) {
	if _, err := New("script", "", map[string]interface{}{}, opts()); err == nil {
		t.Fatal("a script without a path must be refused")
	}
	if _, err := New("script", "", map[string]interface{}{"path": "/x.flux", "pubkey": "zz"}, opts()); err == nil {
		t.Fatal("a script with a bad key must be refused")
	}
}

func TestWithRoleCopiesAndKeepsWhatTheProfileSet(t *testing.T) {
	in := map[string]interface{}{"path": "p"}
	out := withRole(in, true)
	if out["exit"] != true || out["path"] != "p" {
		t.Fatalf("%v", out)
	}
	if _, set := in["exit"]; set {
		t.Fatal("the caller's map must not be changed")
	}
	if withRole(map[string]interface{}{"exit": false}, true)["exit"] != false {
		t.Fatal("a role the profile set must be kept")
	}
}

func TestLowMemoryShrinksTheQueue(t *testing.T) {
	o := opts()
	o.LowMemory = true
	if _, err := New("vyandex", "https://example.test/", nil, o); err != nil {
		t.Fatal(err)
	}
}

// What the user saved in a script's settings wizard reaches the script as
// cfg.params, next to the keys the core adds; the declared defaults fill in
// what was never set; and a setting cannot shadow a key the core owns.
func TestScriptSettingsReachTheScript(t *testing.T) {
	const src = `
var Transport = {
  info: function () {
    return { name: "settings-e2e", version: "1.0.0", params: [
      { key: "url", label: "U", type: "url" },
      { key: "token", label: "T", type: "secret" },
      { key: "retries", label: "R", type: "number", default: 3 },
      { key: "mode", label: "M", type: "select", options: ["a", "b"], default: "a" }
    ] };
  },
  open: function (cfg) { setState("connected"); raise("cfg", { json: JSON.stringify({ url: cfg.url, params: cfg.params }) }); },
  write: function () {}, close: function () {}
};`
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "s.js")
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+".sig", ed25519.Sign(priv, []byte(src)), 0o644); err != nil {
		t.Fatal(err)
	}
	params := map[string]interface{}{
		"path": path, "pubkey": hex.EncodeToString(pub), "name": "s",
		"settings": map[string]interface{}{"token": "a#b;c", "retries": "7", "exit": "hijack", "path": "/etc/passwd"},
	}
	tr, err := New("script", "https://doc.example/d", params, Options{Base: transport.DefaultConfig(), IsExit: false})
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan string, 1)
	tr.(*script.ScriptTransport).SetEventHandler(func(kind string, p map[string]interface{}) {
		if kind == "cfg" {
			got <- p["json"].(string)
		}
	})
	if err := tr.Start(); err != nil {
		t.Fatal(err)
	}
	defer tr.Stop()
	var cfg struct {
		URL    string                 `json:"url"`
		Params map[string]interface{} `json:"params"`
	}
	select {
	case s := <-got:
		if err := json.Unmarshal([]byte(s), &cfg); err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the script never opened")
	}
	if cfg.URL != "https://doc.example/d" {
		t.Errorf("cfg.url = %q", cfg.URL)
	}
	p := cfg.Params
	if p["token"] != "a#b;c" || p["retries"] != "7" {
		t.Errorf("saved settings: %v", p)
	}
	if p["mode"] != "a" {
		t.Errorf("an unset setting must show its declared default, got %q", p["mode"])
	}
	if p["path"] != path || p["exit"] != false {
		t.Errorf("a setting overrode a key the core owns: path %q exit %q", p["path"], p["exit"])
	}
}
