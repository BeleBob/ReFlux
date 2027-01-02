package jitsi

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/internal/olcrtc/engine"
)

func probeReason(t *testing.T, err error) string {
	t.Helper()
	var pe *ProbeError
	if !errors.As(err, &pe) {
		t.Fatalf("error %v is not a *ProbeError", err)
	}
	return pe.Reason
}

func TestProbeConfigJS(t *testing.T) {
	const good = "var config = {};\nconfig.hosts = {};\nconfig.hosts.domain = 'meet.jitsi';\n"
	cases := []struct {
		name   string
		status int
		body   string
		reason string
	}{
		{"jitsi config", 200, good, ""},
		{"forbidden", 403, "<html>no</html>", ProbeRefused},
		{"not jitsi", 200, "<html>hello</html>", ProbeRefused},
		// meet.handyweb.org serves the object style instead of config.hosts.domain.
		{"object style", 200, "var config = {\n  hosts: {\n    domain: 'meet.handyweb.org',\n  },\n};\n", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/config.js" {
					http.NotFound(w, r)
					return
				}
				if got := r.Header.Get("User-Agent"); got != probeUserAgent {
					t.Errorf("User-Agent = %q", got)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			err := probeConfigJS(context.Background(), srv.URL, srv.Client())
			if tc.reason == "" {
				if err != nil {
					t.Fatalf("probeConfigJS: %v", err)
				}
				return
			}
			if got := probeReason(t, err); got != tc.reason {
				t.Errorf("reason = %q, want %q (%v)", got, tc.reason, err)
			}
		})
	}
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Close()
	if err := probeConfigJS(context.Background(), srv.URL, srv.Client()); probeReason(t, err) != ProbeUnreachable {
		t.Errorf("closed server error = %v, want unreachable", err)
	}
}

type probeFixture struct {
	mu       sync.Mutex
	sessions []*fakeEngine
	connect  func(i int, f *fakeEngine) error
	canSend  func(i int, f *fakeEngine) bool
}

func (pf *probeFixture) run(t *testing.T) error {
	t.Helper()
	oldNew, oldCheck, oldWait := probeNewSession, probeConfigCheck, probeBridgeWait
	t.Cleanup(func() { probeNewSession, probeConfigCheck, probeBridgeWait = oldNew, oldCheck, oldWait })
	probeConfigCheck = func(context.Context, string, string) error { return nil }
	probeBridgeWait = 40 * time.Millisecond
	probeNewSession = func(_ context.Context, cfg engine.Config) (engine.Session, error) {
		f := &fakeEngine{cfg: cfg}
		pf.mu.Lock()
		i := len(pf.sessions) + 1
		pf.sessions = append(pf.sessions, f)
		pf.mu.Unlock()
		if pf.connect != nil {
			f.connectErr = pf.connect(i, f)
		}
		if pf.canSend != nil && pf.canSend(i, f) {
			f.canSend.Store(true)
		}
		return f, nil
	}
	return Probe(context.Background(), "https://meet.example.org/room-abcdef123456", "")
}

func TestProbeJoinsAndWaitsForTheBridge(t *testing.T) {
	pf := &probeFixture{canSend: func(int, *fakeEngine) bool { return true }}
	if err := pf.run(t); err != nil {
		t.Fatalf("Probe: %v", err)
	}
	pf.mu.Lock()
	defer pf.mu.Unlock()
	if len(pf.sessions) != 2 {
		t.Fatalf("sessions = %d, want 2", len(pf.sessions))
	}
	for i, f := range pf.sessions {
		if f.connect.Load() != 1 || f.closes.Load() != 1 {
			t.Errorf("session %d: connect %d, close %d, want 1 each", i+1, f.connect.Load(), f.closes.Load())
		}
		if f.cfg.URL != "meet.example.org" || f.cfg.Extra["room"] != "room-abcdef123456" {
			t.Errorf("session %d cfg = %+v", i+1, f.cfg)
		}
		if f.cfg.Name == "" || f.cfg.OnData == nil {
			t.Errorf("session %d cfg lacks name or OnData", i+1)
		}
	}
}

func TestProbeJoinRefused(t *testing.T) {
	pf := &probeFixture{connect: func(i int, f *fakeEngine) error {
		if i == 1 {
			return errors.New("guests refused")
		}
		return nil
	}}
	err := pf.run(t)
	if err == nil {
		t.Fatal("Probe accepted a refused join")
	}
	if got := probeReason(t, err); got != ProbeJoin {
		t.Errorf("reason = %q, want %q (%v)", got, ProbeJoin, err)
	}
	if !strings.Contains(err.Error(), "guests refused") {
		t.Errorf("error lost the cause: %v", err)
	}
}

func TestProbeBridgeNeverOpens(t *testing.T) {
	pf := &probeFixture{canSend: func(int, *fakeEngine) bool { return false }}
	err := pf.run(t)
	if err == nil {
		t.Fatal("Probe passed without a bridge")
	}
	if got := probeReason(t, err); got != ProbeBridge {
		t.Errorf("reason = %q, want %q (%v)", got, ProbeBridge, err)
	}
}

func TestProbeNeedsBothBridges(t *testing.T) {
	pf := &probeFixture{canSend: func(i int, _ *fakeEngine) bool { return i == 1 }}
	if err := pf.run(t); err == nil || probeReason(t, err) != ProbeBridge {
		t.Fatalf("Probe = %v, want bridge failure when only one side opens", err)
	}
}

func TestProbeBadRoomLink(t *testing.T) {
	if err := Probe(context.Background(), "http://meet.example.org/room-abcdef123456", ""); !errors.Is(err, ErrRoomLink) {
		t.Errorf("Probe(http link) = %v, want ErrRoomLink", err)
	}
}
