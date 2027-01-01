package mailru

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// MAILRU_KEEPALIVE_SEC overrides the quiet connection's keep-alive interval;
// unset or invalid values keep the configured one, and nothing changes by
// default.
func TestKeepAliveIntervalFromEnv(t *testing.T) {
	const def = 30 * time.Second
	t.Setenv("MAILRU_KEEPALIVE_SEC", "")
	if got := keepAliveInterval(def); got != def {
		t.Fatalf("default interval is %v, want %v", got, def)
	}
	t.Setenv("MAILRU_KEEPALIVE_SEC", "12")
	if got := keepAliveInterval(def); got != 12*time.Second {
		t.Fatalf("MAILRU_KEEPALIVE_SEC=12 gives %v, want 12s", got)
	}
	t.Setenv("MAILRU_KEEPALIVE_SEC", "0.25")
	if got := keepAliveInterval(def); got != 250*time.Millisecond {
		t.Fatalf("MAILRU_KEEPALIVE_SEC=0.25 gives %v, want 250ms", got)
	}
	for _, bad := range []string{"bad", "0", "-5"} {
		t.Setenv("MAILRU_KEEPALIVE_SEC", bad)
		if got := keepAliveInterval(def); got != def {
			t.Errorf("MAILRU_KEEPALIVE_SEC=%q gives %v, want the configured interval %v", bad, got, def)
		}
	}
}

// keepAliveServer is a document server that lets connections in and counts
// the keep-alive cursors it receives.
type keepAliveServer struct {
	*httptest.Server
	mu sync.Mutex
	ka int
}

func newKeepAliveServer(t *testing.T) *keepAliveServer {
	t.Helper()
	s := &keepAliveServer{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/r7/edit", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"token": "tok",
			"api":   s.URL,
			"document": map[string]any{
				"key": "KEY1", "fileType": "docx", "url": "http://doc", "title": "t.docx",
				"permissions": map[string]any{"edit": true},
			},
			"editorConfig": map[string]any{
				"callbackUrl": "http://cb",
				"user":        map[string]any{"id": "anon1"},
			},
		})
	})
	mux.HandleFunc("/doc/KEY1/c/", func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		c, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		c.WriteMessage(websocket.TextMessage, []byte(`0{"sid":"eio1","upgrades":[],"pingInterval":25000,"pingTimeout":20000}`))
		for {
			_, m, err := c.ReadMessage()
			if err != nil {
				return
			}
			if strings.HasPrefix(string(m), "40{") {
				c.WriteMessage(websocket.TextMessage, []byte(`40{"sid":"ns1"}`))
			}
			if strings.Contains(string(m), `"cursor":"`+keepAliveCursor+`"`) {
				s.mu.Lock()
				s.ka++
				s.mu.Unlock()
			}
		}
	})
	s.Server = httptest.NewServer(mux)
	return s
}

func (s *keepAliveServer) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ka
}

// A quiet connection keeps sending keep-alives: at MAILRU_KEEPALIVE_SEC
// when set, else at the configured interval.
func TestKeepAliveIntervalWithAndWithoutEnv(t *testing.T) {
	withMessageLimits(t, 0, 0)
	withWriteInterval(t, 0)
	srv := newKeepAliveServer(t)
	defer srv.Close()
	defer func(u string) { editAPIURL = u }(editAPIURL)
	editAPIURL = srv.URL + "/api/v4/r7/edit"

	run := func(t *testing.T, env string, cfgInterval time.Duration, want int) {
		t.Helper()
		t.Setenv("MAILRU_KEEPALIVE_SEC", env)
		cfg := transport.DefaultConfig()
		cfg.KeepAliveInterval = cfgInterval
		tr := NewMailruDocsTransport("AbCdEfGh1/IjKlMnOp2", cfg)
		if err := tr.Start(); err != nil {
			t.Fatal(err)
		}
		defer tr.Stop()
		deadline := time.Now().Add(3 * time.Second)
		for !tr.IsConnected() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !tr.IsConnected() {
			t.Fatal("not connected")
		}
		base := srv.count()
		time.Sleep(500 * time.Millisecond)
		if got := srv.count() - base; got < want {
			t.Errorf("%d keep-alives in 500ms, want at least %d", got, want)
		}
	}
	t.Run("env overrides a long configured interval", func(t *testing.T) {
		run(t, "0.05", time.Hour, 3)
	})
	t.Run("configured interval without the env", func(t *testing.T) {
		run(t, "", 80*time.Millisecond, 3)
	})
}

// A keep-alive stays a Socket.IO event under MAILRU_KEEPALIVE_SEC: it still
// counts towards the connection's message allowance, so the transport
// rotates before the server's cap instead of being cut.
func TestKeepAliveEnvCountsTowardsMessageCap(t *testing.T) {
	withAllowance(t, 1000, 1000)
	withWriteInterval(t, 0)
	withMessageLimits(t, 3, 8)
	oldAfter, oldRetire := rotateAfter, retireAfter
	t.Cleanup(func() { rotateAfter, retireAfter = oldAfter, oldRetire })
	rotateAfter = 1 << 30 // only the message count rotates here
	retireAfter = 50 * time.Millisecond
	t.Setenv("MAILRU_KEEPALIVE_SEC", "0.03")

	const relayed = 12
	ms := newMessageCapServer(t, relayed, 20*time.Millisecond)
	defer ms.Close()
	defer func(u string) { editAPIURL = u }(editAPIURL)
	editAPIURL = ms.URL + "/api/v4/r7/edit"

	cfg := transport.DefaultConfig()
	cfg.KeepAliveInterval = time.Hour // only the env drives keep-alives
	tr := NewMailruDocsTransport("AbCdEfGh1/IjKlMnOp2", cfg)
	if err := tr.Start(); err != nil {
		t.Fatal(err)
	}
	defer tr.Stop()
	deadline := time.Now().Add(3 * time.Second)
	for !tr.IsConnected() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !tr.IsConnected() {
		t.Fatal("not connected")
	}

	// No data is sent: keep-alives alone must rotate the connection before
	// the server's cap (each connection carries its auth event plus a couple
	// of keep-alives, and rotateAfterMsgs starts the next one).
	deadline = time.Now().Add(5 * time.Second)
	var conns []messageCapConn
	for time.Now().Before(deadline) {
		conns, _ = ms.snapshot()
		left := 0
		for _, c := range conns {
			if c.left {
				left++
			}
		}
		if len(conns) >= 3 && left >= 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	conns, cuts := ms.snapshot()
	left := 0
	for i, c := range conns {
		if c.events > relayed {
			t.Errorf("connection %d sent %d events, server relays only %d", i+1, c.events, relayed)
		}
		if c.left {
			left++
			if c.events < 3 {
				t.Errorf("connection %d sent %d events before rotating; its keep-alives did not count", i+1, c.events)
			}
		} else if c.events < 1 {
			t.Errorf("connection %d sent %d events", i+1, c.events)
		}
	}
	if cuts != 0 {
		t.Fatalf("the server cut %d connection(s) at the message cap", cuts)
	}
	if len(conns) < 3 || left < 2 {
		t.Fatalf("%d connections (%d left), want at least 3 rotated by keep-alives", len(conns), left)
	}
}
