// Package registry is the one place that knows how a transport type becomes a
// transport. The CLI's factory, the CLI's classic and stream paths and the
// phone bridges each used to carry their own switch over the same types, and
// the copies had drifted apart (direct took different parameters on a phone
// and on a computer, a block for script transports had been pasted twice, an
// empty type meant yandex in one and an error in another). Adding a transport,
// or swapping a native one for its JS package, is now one change here.
package registry

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/avito"
	"github.com/p1neappleXpress/OpenFlux/transport/bitrix24"
	"github.com/p1neappleXpress/OpenFlux/transport/cupsonline"
	"github.com/p1neappleXpress/OpenFlux/transport/jitsi"
	"github.com/p1neappleXpress/OpenFlux/transport/mailru"
	"github.com/p1neappleXpress/OpenFlux/transport/oneme"
	"github.com/p1neappleXpress/OpenFlux/transport/script"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
	"github.com/p1neappleXpress/OpenFlux/transport/yandex"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// Options is what differs between the callers; the type, url and params are
// the configuration of the carrier itself.
type Options struct {
	// Base is the transport configuration every carrier starts from.
	Base transport.TransportConfig
	// IsExit is this process's role: a cupsonline client never creates rooms,
	// oneme picks receiver or caller, direct listens or dials.
	IsExit bool
	// LowMemory is for phones (above all the iOS Network Extension): a shorter
	// queue and the slim Volga profile.
	LowMemory bool
	// YandexCookiesFile is the CLI's --yandex-cookies-file: a cookies.txt every
	// vyandex transport starts with.
	YandexCookiesFile string
	// MailruCookiesFile is the CLI's --mailru-cookies-file: the cookies of a
	// signed-in mail.ru account every mailru transport starts with.
	MailruCookiesFile string
	// AvitoCookies is the raw cookie string for code.avito.ru.
	AvitoCookies string
	// StrictDirect makes a direct transport without an address an error (the
	// apps tell the user); without it the CLI's behavior stays: the transport
	// fails when it starts.
	StrictDirect bool
}

// The error texts are still the ones the apps showed before this package
// existed; moving every user-facing word out of the core is a separate step.

// Types are the transport types New accepts, in the order the apps list them.
var Types = []string{"yandex", "vyandex", "boards", "mailru", "cupsonline", "avito", "telemost", "bitrix24", "oneme", "direct", "script", "vkteams", "jitsi"}

// New builds the raw carrier of the given type. params carries what a type
// needs beyond its url: "token"/"uid" (and "exit") for oneme, "dial"/"listen"
// (and "is_exit") for direct, "path"/"pubkey"/"name" plus whatever the script
// itself asked for for script. An empty type is yandex.
func New(typ, url string, params map[string]interface{}, o Options) (transport.Transport, error) {
	if links := typedLinks(url); links != nil {
		return newMixed(links, params, o)
	}
	if urls := groupURLs(url, params); urls != nil {
		return newGroup(typ, urls, params, o)
	}
	base := o.Base
	if o.LowMemory {
		base.MaxQueueSize = 512
	}
	str := func(key string) string {
		v, _ := params[key].(string)
		return v
	}
	switch typ {
	case "", "yandex":
		return yandex.NewYandexDocsTransport(url, base), nil
	case "vyandex":
		var t *yandex.YandexVolgaTransport
		if o.LowMemory {
			t = yandex.NewYandexVolgaTransportWithConfig(url, base, yandex.SlimVolgaConfig())
		} else {
			t = yandex.NewYandexVolgaTransport(url, base)
		}
		if o.YandexCookiesFile != "" {
			if err := t.LoadCookieFile(o.YandexCookiesFile); err != nil {
				return nil, err
			}
		}
		return t, nil
	case "boards":
		return yandex.NewBoardsTransport(url, base), nil
	case "mailru":
		t := mailru.NewMailruDocsTransport(url, base)
		if o.MailruCookiesFile != "" {
			// A file still to come is read once it is there.
			if err := t.LoadCookieFile(o.MailruCookiesFile); errors.Is(err, os.ErrNotExist) {
				utils.Infof("[M-DOCS] %v: documents open without a login until it is there", err)
			} else if err != nil {
				return nil, err
			}
		}
		return t, nil
	case "cupsonline":
		// Stripes over its rooms itself when the room list says so (see
		// transport.PackRooms); an old list keeps the old wire.
		return cupsonline.NewCupsonlineTransport(url, base, !roleParam(params, "exit", o.IsExit)), nil
	case "avito":
		return avito.NewAvitoTransport(url, base, o.AvitoCookies, !roleParam(params, "exit", o.IsExit)), nil
	case "bitrix24":
		return bitrix24.NewBitrix24Transport(url, base, str("cookies"), str("sessid"), str("chat_id")), nil
	case "oneme":
		uid, _ := strconv.ParseInt(str("uid"), 10, 64)
		return oneme.NewOneMeTransport(roleParam(params, "exit", o.IsExit), str("token"), uid, base), nil
	case "telemost":
		return newTelemost(url, params, o), nil
	case "script":
		return newScript(url, params, o)
	case "direct":
		return newDirect(params, o)
	case "vkteams":
		// A VK Teams call room: the carrier joins it as a guest and carries
		// the tunnel inside the call's VP8 video track.
		return vkteams.NewTransport(url, params, o.Base)
	case "jitsi":
		// A Jitsi Meet room: the carrier joins it as a guest and carries the
		// tunnel over the JVB data channel.
		return jitsi.NewTransport(url, params, o.Base)
	case "mixed":
		// A mixed group is recognised by its url ("type:link ..."), above.
		return nil, errors.New("mixed: в url нужны ссылки вида тип:ссылка (cupsonline:... avito:... mailru:...)")
	}
	return nil, fmt.Errorf("unknown transport type %q", typ) // the apps never offer an unknown one
}

// newTelemost builds the Telemost carrier: a Yandex Telemost conference whose
// SFU relays the tunnel as video. One Telemost stream tops out near 2 MB/s,
// so the carrier always runs as a striped group of lanes (participants of the
// same conference). params:
//
//	"stripes"      "auto" (the default): start at telemostLanes and add lanes
//	               while they stay saturated; or a numeric lane count
//	"stripes_auto" numeric "stripes" is the starting lane count and the
//	               stripe still adds lanes under load up to "stripes_max"
//	"stripes_max"  upper bound for auto growth (default telemostMaxLanes)
//	"cookies"      Yandex cookie header, only needed to create a conference
//
// Both ends of a tunnel stripe, so the two must be this build or later.
func newTelemost(url string, params map[string]interface{}, o Options) transport.Transport {
	str := func(key string) string {
		switch v := params[key].(type) {
		case string:
			return v
		case float64:
			return strconv.Itoa(int(v))
		case int:
			return strconv.Itoa(v)
		}
		return ""
	}
	n, auto := telemostLanes, true
	st := str("stripes")
	if e := os.Getenv("TELEMOST_STRIPES"); e != "" { // debugging override
		st = e
	}
	if v, err := strconv.Atoi(st); err == nil && v >= 1 {
		n, auto = v, false
	}
	if roleParam(params, "stripes_auto", false) {
		auto = true
	}
	maxLanes := telemostLaneLimit(str("stripes_max"), n)
	g := yandex.NewTelemostGroup(str("cookies"), url, n, o.IsExit, o.Base)
	if v, err := strconv.Atoi(str("idle_park")); err == nil {
		if v < 0 {
			v = 0
		}
		g.SetIdlePark(time.Duration(v) * time.Second)
	}
	if v, err := strconv.Atoi(str("park_last")); err == nil {
		if v < 0 {
			v = 0
		}
		g.SetParkLast(time.Duration(v) * time.Second)
	}
	stripe := transport.NewStripedTransportAuto(g.Lanes(), g, maxLanes, auto)
	// A lane that drops joins the room again as a new participant in its
	// place (TelemostGroup.rejoin), so the stripe never closes itself when
	// every lane is down: in a Session nobody would start it again.
	g.SetSwapHook(stripe.SwapLane)
	return stripe
}

// telemostLaneLimit is the auto-growth cap: the stripes_max parameter, the
// TELEMOST_STRIPES_MAX environment override, or the default telemostMaxLanes;
// never below the starting lane count n.
func telemostLaneLimit(param string, n int) int {
	maxLanes, _ := strconv.Atoi(param)
	if e, err := strconv.Atoi(os.Getenv("TELEMOST_STRIPES_MAX")); err == nil {
		maxLanes = e
	}
	if maxLanes < 1 {
		maxLanes = telemostMaxLanes
	}
	if maxLanes < n {
		maxLanes = n
	}
	return maxLanes
}

// A Telemost carrier starts with telemostLanes lanes and adds one whenever
// they stay saturated, up to telemostMaxLanes by default (stripes_max or
// TELEMOST_STRIPES_MAX raise it); one stream carries up to about 2 MB/s.
// Whichever side adds a lane, the other mirrors it, so the two sides of a
// tunnel pair lane for lane. Three is what a phone keeps under load and what
// the single-core exit node can afford: every lane costs it CPU even when
// idle.
const (
	telemostLanes    = 3
	telemostMaxLanes = 3
)

// roleParam reads a role flag a profile may carry as a bool or as "true".
func roleParam(params map[string]interface{}, key string, def bool) bool {
	switch v := params[key].(type) {
	case bool:
		return v
	case string:
		return strings.EqualFold(v, "true")
	}
	return def
}

func newDirect(params map[string]interface{}, o Options) (transport.Transport, error) {
	str := func(key string) string {
		v, _ := params[key].(string)
		return v
	}
	dcfg := transport.DefaultDirectConfig()
	dcfg.IsExit = roleParam(params, "is_exit", o.IsExit)
	dial, listen := str("dial"), str("listen")
	if dcfg.IsExit && listen == "" {
		listen = dial // a profile keeps one address per transport
	}
	dcfg.DialAddr, dcfg.ListenAddr = dial, listen
	if o.StrictDirect {
		if dcfg.IsExit && listen == "" {
			return nil, errors.New("direct: не указан адрес для прослушивания (host:port)")
		}
		if !dcfg.IsExit && dial == "" {
			return nil, errors.New("direct: не указан адрес ноды (host:port)")
		}
	}
	return transport.NewDirectTransport(o.Base, dcfg), nil
}

// newScript builds a JS (goja) script transport. params carries the on-disk
// script ("path" to <name>.flux or <name>.js, its signature verified against
// the pinned "pubkey") plus whatever the script's own info().params asked the
// operator for. script.New verifies the signature before the script is ever
// evaluated, so a swapped file on disk fails closed here, not at connect. The
// core adds the role it knows and the script cannot (see withRole).
func newScript(url string, params map[string]interface{}, o Options) (transport.Transport, error) {
	str := func(key string) string {
		v, _ := params[key].(string)
		return v
	}
	path := str("path")
	if path == "" {
		return nil, errors.New("script: не указан путь к скрипту")
	}
	pub, err := script.DecodePublicKeyHex(str("pubkey"))
	if err != nil {
		return nil, fmt.Errorf("script: ключ автора: %w", err)
	}
	name := str("name")
	if name == "" {
		name = "script"
	}
	base := o.Base
	if o.LowMemory {
		base.MaxQueueSize = 512
	}
	return script.New(name, path, pub, url, withRole(withSettings(params), o.IsExit), base)
}

// coreParams are the script params the core owns: a setting cannot shadow them.
var coreParams = map[string]bool{"path": true, "pubkey": true, "name": true, "exit": true, "settings": true}

// withSettings flattens params["settings"] (the values the user saved in the
// script's settings wizard; the .conf carries them as one encoded line, see
// DecodeSettings) into the params the script sees as cfg.params, next to the
// ones the core adds. A setting never overrides a core-owned key.
func withSettings(params map[string]interface{}) map[string]interface{} {
	settings, ok := params["settings"].(map[string]interface{})
	if !ok {
		return params
	}
	out := make(map[string]interface{}, len(params)+len(settings))
	for k, v := range params {
		if k != "settings" {
			out[k] = v
		}
	}
	for k, v := range settings {
		if !coreParams[k] {
			out[k] = v
		}
	}
	return out
}

// withRole copies a script transport's params and adds the role the core
// knows and the script cannot: "exit" (a cupsonline exit creates rooms, a
// client never does; oneme picks caller or receiver). A value the profile
// already set is kept.
func withRole(params map[string]interface{}, isExit bool) map[string]interface{} {
	out := make(map[string]interface{}, len(params)+1)
	for k, v := range params {
		out[k] = v
	}
	if _, set := out["exit"]; !set {
		out["exit"] = isExit
	}
	return out
}
