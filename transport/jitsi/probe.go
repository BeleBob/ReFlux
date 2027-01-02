package jitsi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/p1neappleXpress/OpenFlux/internal/olcrtc/engine"
	"github.com/p1neappleXpress/OpenFlux/internal/olcrtc/names"
	"github.com/p1neappleXpress/OpenFlux/netbind"
	"github.com/p1neappleXpress/OpenFlux/outbound"
	jitsieng "github.com/p1neappleXpress/OpenFlux/transport/jitsi/internal/engine"
)

// Probe reasons. Renewal treats Unreachable as a network failure (retried
// later) and the other three as a refusal of the room or the instance.
const (
	// ProbeUnreachable: https://host/config.js could not be fetched.
	ProbeUnreachable = "unreachable"
	// ProbeRefused: the host answered, but not with a Jitsi config.js.
	ProbeRefused = "refused"
	// ProbeJoin: the guest could not join the room over XMPP/Jingle.
	ProbeJoin = "join"
	// ProbeBridge: the guests joined, but the JVB bridge did not open.
	ProbeBridge = "bridge"
)

// ProbeError says which stage of a probe failed.
type ProbeError struct {
	Reason string
	Err    error
}

func (e *ProbeError) Error() string { return "jitsi probe: " + e.Reason + ": " + e.Err.Error() }
func (e *ProbeError) Unwrap() error { return e.Err }

// probeNewSession builds the engine sessions a probe joins with; tests
// replace it.
var probeNewSession = jitsieng.New

// probeConfigCheck is step 1 of Probe; tests replace it so the engine stages
// can be driven without a network.
var probeConfigCheck = func(ctx context.Context, host, network string) error {
	return probeHTTP(ctx, host, network)
}

// probeBridgeWait is how long the two guests may take to get their bridges
// open once both are in the MUC; the whole probe is bounded by the caller's
// context (DefaultProbeTimeout is what the CLI uses). A variable for tests.
var probeBridgeWait = 10 * time.Second

// DefaultProbeTimeout bounds one deep probe from the CLI.
const DefaultProbeTimeout = 25 * time.Second

// Probe checks an instance and a room deeply, not just that they answer:
//
//  1. https://<host>/config.js answers 200 and names a XMPP domain;
//  2. two guests join the room over XMPP/Jingle (the engine's Connect);
//  3. both get their JVB bridge open within probeBridgeWait.
//
// Step 3 is what tells a working instance from one that answers config.js and
// XMPP but cannot hold a conference (Jicofo or JVB broken, guests refused by
// the bridge). A failed probe returns *ProbeError with Reason set to one of
// the Probe* constants.
func Probe(ctx context.Context, roomURL, network string) error {
	host, room, _, err := ParseRoom(roomURL)
	if err != nil {
		return err
	}
	quietJ()
	if err := probeConfigCheck(ctx, host, network); err != nil {
		return err
	}
	sessCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	open := func() (engine.Session, error) {
		return probeNewSession(sessCtx, engine.Config{
			URL:     host,
			Name:    names.GuestName(),
			Extra:   map[string]string{"room": room},
			Network: network,
			OnData:  func([]byte) {},
		})
	}
	a, err := open()
	if err != nil {
		return &ProbeError{Reason: ProbeJoin, Err: err}
	}
	defer func() { _ = a.Close() }()
	b, err := open()
	if err != nil {
		return &ProbeError{Reason: ProbeJoin, Err: err}
	}
	defer func() { _ = b.Close() }()
	for _, s := range []engine.Session{a, b} {
		s.SetShouldReconnect(func() bool { return false })
		go s.WatchConnection(sessCtx)
	}
	errc := make(chan error, 2)
	for _, s := range []engine.Session{a, b} {
		go func(s engine.Session) { errc <- s.Connect(sessCtx) }(s)
	}
	var firstErr error
	for range 2 {
		if err := <-errc; err != nil && firstErr == nil {
			firstErr = err
			cancel()
		}
	}
	if firstErr != nil {
		return &ProbeError{Reason: ProbeJoin, Err: firstErr}
	}
	wait := probeBridgeWait
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left < wait {
			wait = max(left, 0)
		}
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		if a.CanSend() && b.CanSend() {
			return nil
		}
		select {
		case <-ctx.Done():
			return &ProbeError{Reason: ProbeBridge, Err: ctx.Err()}
		case <-deadline.C:
			return &ProbeError{Reason: ProbeBridge, Err: errors.New("the bridge did not open in time")}
		case <-tick.C:
		}
	}
}

// probeHTTP is step 1: the host answers with a Jitsi config.js.
func probeHTTP(ctx context.Context, host, network string) error {
	client := &http.Client{
		Transport: outbound.TuneHTTP(&http.Transport{
			DialContext: netbind.DialerFor(network, 10*time.Second).DialContext,
		}),
	}
	return probeConfigJS(ctx, "https://"+host, client)
}

// probeConfigJS fetches <base>/config.js with the probe's headers and
// requires a Jitsi answer naming its XMPP domain.
func probeConfigJS(ctx context.Context, base string, client *http.Client) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/config.js", nil)
	if err != nil {
		return &ProbeError{Reason: ProbeRefused, Err: err}
	}
	req.Header.Set("User-Agent", probeUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return &ProbeError{Reason: ProbeUnreachable, Err: err}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		return &ProbeError{Reason: ProbeRefused, Err: fmt.Errorf("config.js: HTTP %d", resp.StatusCode)}
	}
	if !jitsiConfigJS.Match(body) {
		return &ProbeError{Reason: ProbeRefused, Err: errors.New("config.js names no XMPP domain")}
	}
	return nil
}

// jitsiConfigJS matches the two ways a Jitsi config.js names its XMPP
// domain: the assignment style ("config.hosts.domain = ...") and the object
// style ("hosts: { domain: ... }", which meet.handyweb.org serves). The
// library's own parser accepts both; so does the probe.
var jitsiConfigJS = regexp.MustCompile(`(?m)^\s*(?:config\.hosts\.)?(?:hosts\.)?domain\s*[:=]`)

// probeUserAgent is the browser identity the engine's config.js discovery
// sends; a WAF that lets that request through should let the probe through.
const probeUserAgent = "Mozilla/5.0 (X11; Linux x86_64; rv:150.0) Gecko/20100101 Firefox/150.0"
