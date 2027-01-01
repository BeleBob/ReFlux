package mobile

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/p1neappleXpress/OpenFlux/share"
	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/control"
	"github.com/p1neappleXpress/OpenFlux/transport/manager"
	"github.com/p1neappleXpress/OpenFlux/transport/vkteams"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

// buildCarrier builds one raw carrier; tests replace it to exercise hot-swap
// without network carriers.
var buildCarrier = newRawTransport

// sessionSpec is one transport of a Session profile, as the app sends it.
// Names must match the exit's (the CLI names --transports entries after
// their type) because cookie exchange is addressed by name; the Manager
// also matches carriers by document URL and type when they differ.
type sessionSpec struct {
	Name     string                 `json:"name"`
	Type     string                 `json:"type"`
	URL      string                 `json:"url"`
	Priority int                    `json:"priority"`
	Params   map[string]interface{} `json:"params"`
	// Network binds the carrier to one network ("cellular", "wifi"; ""
	// is the default route) through the app's NetworkBinder.
	Network string `json:"network"`
}

// sessionOptions tunes buildSessionWith beyond the specs.
type sessionOptions struct {
	// classic enables the classic layering next to the Session (see
	// transport.Session.SetClassic): a classic profile's client falls back
	// to it, a classic exit serves classic clients. codec is its
	// preferred framing.
	classic bool
	codec   string
	// strict turns the classic fallback a single-carrier Session client
	// gets by default off.
	strict bool
	// secondary builds a second exit's client next to the running tunnel
	// (second_exit.go): it leaves the UI's route, the exit's configuration
	// offers, the captchas and the auth proxy to the main one.
	secondary bool
}

// parseSessionSpecs reads what the app sends: a JSON array of sessionSpec,
// or {"context": ..., "transports": [...]} when the profile carries the
// exit's encryption context explicitly (imported from an openflux:// link).
// The context is picked by transport.KDFContexts, the rule every peer uses;
// alternates are what other builds may have derived instead.
func parseSessionSpecs(specsJSON string) (specs []sessionSpec, context string, alternates []string, err error) {
	var wrapped struct {
		Context    string        `json:"context"`
		Transports []sessionSpec `json:"transports"`
	}
	if err := json.Unmarshal([]byte(specsJSON), &specs); err != nil {
		if err := json.Unmarshal([]byte(specsJSON), &wrapped); err != nil {
			return nil, "", nil, fmt.Errorf("список транспортов: %w", err)
		}
		specs = wrapped.Transports
	}
	if len(specs) == 0 {
		return nil, "", nil, fmt.Errorf("список транспортов пуст")
	}
	seen := make(map[string]int)
	for i := range specs {
		if specs[i].Name == "" {
			seen[specs[i].Type]++
			specs[i].Name = specs[i].Type
			if n := seen[specs[i].Type]; n > 1 {
				specs[i].Name = fmt.Sprintf("%s-%d", specs[i].Type, n)
			}
		}
	}
	context, alternates = transport.KDFContexts(wrapped.Context, "", contextSources(specs))
	return specs, context, alternates, nil
}

func contextSources(specs []sessionSpec) []transport.ContextSource {
	out := make([]transport.ContextSource, len(specs))
	for i, s := range specs {
		url := s.URL
		if s.Type == "direct" {
			url = ""
		}
		out[i] = transport.ContextSource{Type: s.Type, URL: url, Priority: s.Priority}
	}
	return out
}

// buildSession mirrors the CLI client's --negotiate / --transports path, so
// the phone talks to an exit started with the same transports and --url.
// specsJSON is what parseSessionSpecs reads. exit builds the exit node's
// side (the phone as an l4 exit).
func buildSession(specsJSON, secret string, exit bool) (transport.Transport, error) {
	t, _, err := buildSessionWith(specsJSON, secret, exit, sessionOptions{})
	return t, err
}

// buildSessionWith is buildSession that also returns the Session, for
// callers that need per-transport state.
func buildSessionWith(specsJSON, secret string, exit bool, opt sessionOptions) (transport.Transport, *transport.Session, error) {
	specs, context, alternates, err := parseSessionSpecs(specsJSON)
	if err != nil {
		return nil, nil, err
	}
	if utils.SecretChars(secret) < utils.MinSecretChars {
		return nil, nil, fmt.Errorf("для режима Session нужен ключ шифрования не короче %d символов", utils.MinSecretChars)
	}

	// Like the CLI: an l4 exit terminates flows in gVisor and has no raw
	// ICMP errors to relay; a client does.
	caps := transport.CapabilityIPv4 | transport.CapabilityTCP | transport.CapabilityUDP
	if !exit {
		caps |= transport.CapabilityICMPErrors
	}
	sess, err := transport.NewSession(transport.PeerParameters{
		Capabilities:  caps,
		MaxPacketSize: transport.MaxNegotiatedPacket,
	}, exit)
	if err != nil {
		return nil, nil, err
	}
	// A spec whose carrier this build does not have yet (registry.New
	// answers vkteams.ErrCarrierNotReady while the vkteams carrier lands in
	// its own stage) is skipped with a log line: the rest of the profile
	// runs instead of the whole session failing.
	built := make([]sessionSpec, 0, len(specs))
	config := transport.DefaultConfig()
	keys := make(map[string]string)
	types := make(map[string]string)
	m := manager.New(sess, nil, secret, context)
	type builtCarrier struct {
		spec     sessionSpec
		raw      transport.Transport
		provider bool
	}
	var carriers []builtCarrier
	for _, spec := range specs {
		specConfig := config
		specConfig.Network = spec.Network
		raw, err := buildCarrier(spec.Type, spec.URL, spec.Params, specConfig, exit)
		if errors.Is(err, vkteams.ErrCarrierNotReady) {
			appendLog(fmt.Sprintf("[ANDROID] Session: транспорт %s (%s) пропущен: %v", spec.Name, spec.Type, err))
			continue
		}
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", spec.Name, err)
		}
		provider, _ := raw.(manager.CookieProvider)
		built = append(built, spec)
		carriers = append(carriers, builtCarrier{spec: spec, raw: raw, provider: provider != nil})
	}
	if len(built) == 0 {
		return nil, nil, fmt.Errorf("в профиле нет ни одного транспорта, доступного этой сборке")
	}
	specs = built

	// A single-carrier client falls back to the classic layering while the
	// exit does not answer the handshake (an exit that predates Session or
	// runs classic) and upgrades once it does. A classic exit also serves
	// classic clients.
	switch {
	case opt.classic:
		sess.SetClassic(opt.codec)
	case !exit && !opt.strict && len(specs) == 1:
		sess.SetClassic(transport.CodecBatched)
	}
	sess.SetAlternateContexts(alternates)
	appendLog(fmt.Sprintf("[ANDROID] Session: контекст шифрования sha256 %s (запасных: %d)",
		utils.Sha256Short([]byte(context)), len(alternates)))

	for _, bc := range carriers {
		spec, raw := bc.spec, bc.raw
		types[spec.Name] = spec.Type
		if exit {
			addExitRoom(spec.Name, raw)
			// A cupsonline exit learns its rooms at start; older classic
			// clients derived their key from that list.
			if r, ok := raw.(interface{ OnRoomList(func(string)) }); ok {
				r.OnRoomList(func(packed string) {
					if packed != "" {
						sess.SetAlternateContexts([]string{packed})
					}
				})
			}
		}
		if err := sess.AddTransport(spec.Name, raw, secret, context, spec.Priority); err != nil {
			return nil, nil, err
		}
		provider, _ := raw.(manager.CookieProvider)
		if err := m.Add(spec.Name, spec.Type, raw, spec.Priority, provider); err != nil {
			return nil, nil, err
		}
		if spec.Type != "direct" && spec.Type != "oneme" {
			m.SetURL(spec.Name, spec.URL)
		}
		if bc.provider {
			keys[spec.Name] = spec.Type + " " + spec.URL
			if spec.Type == "script" {
				// What a script's setup page was given is kept like cookies; two scripts may share a URL.
				name, _ := spec.Params["name"].(string)
				keys[spec.Name] = "script:" + name + " " + spec.URL
			}
		}
		appendLog(fmt.Sprintf("[ANDROID] Session: транспорт %s (%s), приоритет %d", spec.Name, spec.Type, spec.Priority))
	}
	sess.SetControlHandler(m.DispatchControl)
	if opt.secondary {
		applyInitialCookies(m, specs)
		appendLog("[ANDROID] Второй канал: шифрование AES-256-GCM, согласование с нодой")
		return m, sess, nil
	}
	if !exit {
		m.SetControlCallback(receiveExitControl)
	}
	setSessionRoute(sess, types)
	applyInitialCookies(m, specs)
	if exit {
		// The exit relays its own checks to the client itself (AuthRequired);
		// the phone's UI can still pass them locally.
		attachSessionCaptcha(m, keys, nil)
		appendLog("[ANDROID] Session: шифрование AES-256-GCM, ожидание клиента")
		return m, sess, nil
	}

	// The side stack for exit checks shares the tunnel; a PortDemux hands
	// it the replies to its ports and everything else to the regular path.
	demux := transport.NewPortDemux(m, authProxyPortLo, authProxyPortHi)
	proxy := &authProxy{demux: demux}
	setAuthProxy(proxy)
	attachSessionCaptcha(m, keys, proxy)
	setClientSession(m, types)
	setConfigProfile(&configProfile{
		specsJSON: specsJSON, specs: specs, secret: secret, context: context,
		alternates: alternates, classic: opt.classic, codec: opt.codec, strict: opt.strict,
		m: m, sess: sess, types: types, keys: keys, proxy: proxy,
	})
	appendLog("[ANDROID] Session: шифрование AES-256-GCM, согласование с нодой")
	return demux, sess, nil
}

// configOfferResult is what ApplyConfigOffer returns as JSON. Status is:
//   - "applied": the live Session took the offer; specs/secret/link/version
//     are the profile the app should save;
//   - "restart": the offer needs a full restart (key, KDF context or mode
//     changed, or no live Session); specs/secret/link/version are the new
//     profile for the app to start;
//   - "none": no offer was pending;
//   - "error": the offer could not be parsed or applied.
type configOfferResult struct {
	Status  string `json:"status"`
	Reason  string `json:"reason,omitempty"`
	Specs   string `json:"specs,omitempty"`
	Secret  string `json:"secret,omitempty"`
	Link    string `json:"link,omitempty"`
	Version int64  `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (r configOfferResult) json() string {
	b, _ := json.Marshal(r)
	return string(b)
}

var configOfferApply sync.Mutex

// ApplyConfigOffer applies the exit's ConfigOffer to the running Session.
// offerJSON is the JSON PendingConfigOffer returned, or a reflux:// /
// openflux:// link; empty takes the pending offer. When only carrier
// documents changed (their URLs, params or priorities), the affected carriers
// are rebuilt and hot-swapped through the Session and the Manager while the
// other carriers keep carrying traffic; the new profile is stored in the core
// and returned in the result for the app to save. A changed key, KDF context
// or mode, or a Session that is not connected, answers status "restart" with
// the new profile so the app does the old full restart.
func ApplyConfigOffer(offerJSON string) string {
	configOfferApply.Lock()
	defer configOfferApply.Unlock()

	raw := strings.TrimSpace(offerJSON)
	if raw == "" {
		raw = PendingConfigOffer()
	}
	if raw == "" {
		return configOfferResult{Status: "none"}.json()
	}
	o := control.ConfigOffer{Link: raw}
	if strings.HasPrefix(raw, "{") {
		var err error
		o, err = control.DecodeConfigOffer([]byte(raw))
		if err != nil {
			return configOfferResult{Status: "error", Error: err.Error()}.json()
		}
	}
	link := o.Link
	if strings.HasPrefix(link, "reflux://") {
		link = "openflux://" + strings.TrimPrefix(link, "reflux://")
	}
	cfg, err := share.Decode(link)
	if err != nil {
		return configOfferResult{Status: "error", Error: err.Error()}.json()
	}
	newSpecsJSON := sessionSpecsOf(cfg)
	newSpecs, offerCtx, alternates, err := parseSessionSpecs(newSpecsJSON)
	if err != nil {
		return configOfferResult{Status: "error", Error: err.Error()}.json()
	}
	restart := func(reason string) string {
		return configOfferResult{
			Status: "restart", Reason: reason, Specs: newSpecsJSON,
			Secret: cfg.Secret, Link: o.Link, Version: o.Version,
		}.json()
	}

	p := currentConfigProfile()
	if p == nil || p.m == nil || p.sess == nil || !p.m.IsConnected() {
		return restart("not_connected")
	}
	if cfg.Mode != "" {
		return restart("mode_changed")
	}
	if cfg.Secret != p.secret {
		return restart("key_changed")
	}
	if offerCtx != p.context {
		return restart("context_changed")
	}
	curCodec := p.codec
	if curCodec == "" {
		curCodec = transport.CodecBatched
	}
	offerCodec := cfg.Codec
	if offerCodec == "" {
		offerCodec = transport.CodecBatched
	}
	// A classic profile (classicTransport) gets classic links (Negotiate
	// false); a Session profile gets Session links (Negotiate true). A
	// different mode or framing needs the old full restart.
	if offerCodec != curCodec || p.classic == cfg.Negotiate {
		return restart("mode_changed")
	}

	appliedSpecs, err := applyConfigSpecs(p, newSpecs, newSpecsJSON, alternates)
	if err != nil {
		return configOfferResult{
			Status: "error", Error: err.Error(), Specs: newSpecsJSON,
			Secret: cfg.Secret, Link: o.Link, Version: o.Version,
		}.json()
	}
	return configOfferResult{
		Status: "applied", Specs: appliedSpecs, Secret: cfg.Secret,
		Link: o.Link, Version: o.Version,
	}.json()
}

// mergeLocalParams keeps local carrier parameters (set by the app, not by
// the exit's link, such as Telemost park_last) when an offer describes the
// same carrier without them. A parameter the offer names stays the offer's.
func mergeLocalParams(prev, next map[string]interface{}) map[string]interface{} {
	if len(prev) == 0 {
		return next
	}
	if next == nil {
		next = make(map[string]interface{}, len(prev))
	}
	for k, v := range prev {
		if _, ok := next[k]; !ok {
			next[k] = v
		}
	}
	return next
}

// specEqual compares two carriers of a profile.
func specEqual(a, b sessionSpec) bool {
	if a.Name != b.Name || a.Type != b.Type || a.URL != b.URL ||
		a.Priority != b.Priority || a.Network != b.Network {
		return false
	}
	ja, _ := json.Marshal(a.Params)
	jb, _ := json.Marshal(b.Params)
	return string(ja) == string(jb)
}

// cookieKeyFor is the cookie store key of a carrier, as buildSessionWith
// names it for Manager.UseCookieStore.
func cookieKeyFor(s sessionSpec) string {
	if s.Type == "script" {
		name, _ := s.Params["name"].(string)
		return "script:" + name + " " + s.URL
	}
	return s.Type + " " + s.URL
}

// applyConfigSpecs rebuilds the changed or new carriers first, then swaps
// them into the Session and Manager, removes carriers no longer offered, and
// saves the profile in memory. Carriers whose spec did not change keep
// running untouched. A spec whose carrier this build does not have yet
// (vkteams.ErrCarrierNotReady) is skipped with a log line and left out of the
// saved profile, so one unknown carrier in an offer never breaks the live
// session. It returns the specs JSON the profile was saved with.
func applyConfigSpecs(p *configProfile, specs []sessionSpec, specsJSON string, alternates []string) (string, error) {
	old := make(map[string]sessionSpec, len(p.specs))
	for _, s := range p.specs {
		old[s.Name] = s
	}
	next := make(map[string]sessionSpec, len(specs))
	for _, s := range specs {
		if _, dup := next[s.Name]; dup {
			return specsJSON, fmt.Errorf("transport %q repeated in the offer", s.Name)
		}
		next[s.Name] = s
	}

	type carrierBuild struct {
		spec     sessionSpec
		raw      transport.Transport
		provider bool
		replace  bool
	}
	var todo []carrierBuild
	kept := make([]sessionSpec, 0, len(specs))
	for _, s := range specs {
		prev, ok := old[s.Name]
		if ok {
			s.Params = mergeLocalParams(prev.Params, s.Params)
		}
		if ok && specEqual(prev, s) {
			kept = append(kept, s)
			continue
		}
		config := transport.DefaultConfig()
		config.Network = s.Network
		raw, err := buildCarrier(s.Type, s.URL, s.Params, config, false)
		if errors.Is(err, vkteams.ErrCarrierNotReady) {
			appendLog(fmt.Sprintf("[CONFIG] транспорт %s (%s) пропущен: %v", s.Name, s.Type, err))
			continue
		}
		if err != nil {
			for _, b := range todo {
				_ = b.raw.Stop()
			}
			return specsJSON, fmt.Errorf("%s: %w", s.Name, err)
		}
		_, hasProvider := raw.(manager.CookieProvider)
		todo = append(todo, carrierBuild{spec: s, raw: raw, provider: hasProvider, replace: ok})
		kept = append(kept, s)
	}
	if len(kept) == 0 {
		for _, b := range todo {
			_ = b.raw.Stop()
		}
		return specsJSON, fmt.Errorf("в предложении нет ни одного транспорта, доступного этой сборке")
	}
	if len(kept) != len(specs) {
		next = make(map[string]sessionSpec, len(kept))
		for _, s := range kept {
			next[s.Name] = s
		}
		b, jerr := json.Marshal(struct {
			Context    string        `json:"context"`
			Transports []sessionSpec `json:"transports"`
		}{p.context, kept})
		if jerr == nil {
			specsJSON = string(b)
		}
	}

	for _, b := range todo {
		s := b.spec
		if b.replace {
			if err := p.m.ReloadWithEntry(s.Name, s.Type, s.URL, s.Priority, func() (transport.Transport, error) {
				return b.raw, nil
			}); err != nil {
				_ = b.raw.Stop()
				return specsJSON, fmt.Errorf("%s: %w", s.Name, err)
			}
			continue
		}
		if err := p.sess.AddTransportPostStart(s.Name, b.raw, p.secret, p.context, s.Priority); err != nil {
			_ = b.raw.Stop()
			return specsJSON, fmt.Errorf("%s: %w", s.Name, err)
		}
		provider, _ := b.raw.(manager.CookieProvider)
		if err := p.m.Add(s.Name, s.Type, b.raw, s.Priority, provider); err != nil {
			_ = p.sess.RemoveTransport(s.Name)
			return specsJSON, fmt.Errorf("%s: %w", s.Name, err)
		}
		if s.Type != "direct" && s.Type != "oneme" {
			p.m.SetURL(s.Name, s.URL)
		}
	}

	for _, s := range p.specs {
		if _, keep := next[s.Name]; keep {
			continue
		}
		if err := p.m.Remove(s.Name); err != nil {
			_ = p.sess.RemoveTransport(s.Name)
		}
	}

	changed := make(map[string]bool, len(todo))
	for _, b := range todo {
		changed[b.spec.Name] = b.provider
	}
	newTypes := make(map[string]string, len(kept))
	newKeys := make(map[string]string, len(p.keys))
	for _, s := range kept {
		newTypes[s.Name] = s.Type
		if prov, isChanged := changed[s.Name]; isChanged {
			if prov {
				newKeys[s.Name] = cookieKeyFor(s)
			}
			continue
		}
		if key, ok := p.keys[s.Name]; ok {
			newKeys[s.Name] = key
		}
	}

	captcha.mu.Lock()
	store := captcha.store
	for k := range p.keys {
		delete(p.keys, k)
	}
	for k, v := range newKeys {
		p.keys[k] = v
	}
	captcha.mu.Unlock()
	if store != nil {
		for _, s := range kept {
			if key, ok := newKeys[s.Name]; ok {
				if err := p.m.UseCookieStore(store, s.Name, key); err != nil {
					appendLog(fmt.Sprintf("[CONFIG] %s: сохранённые cookies не применились: %v", s.Name, err))
				}
			}
		}
	}

	p.specs = kept
	p.specsJSON = specsJSON
	p.alternates = alternates
	p.types = newTypes
	setSessionRoute(p.sess, newTypes)
	setClientSession(p.m, newTypes)
	appendLog(fmt.Sprintf("[CONFIG] профиль обновлён на живом канале: %d транспорт(ов)", len(kept)))
	return specsJSON, nil
}
