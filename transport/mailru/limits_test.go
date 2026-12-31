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

func withMessageLimits(t *testing.T, rotate, cap int64) {
	t.Helper()
	oldRotate, oldCap := rotateAfterMsgs, connMaxMsgs
	rotateAfterMsgs, connMaxMsgs = rotate, cap
	t.Cleanup(func() { rotateAfterMsgs, connMaxMsgs = oldRotate, oldCap })
}

func withWriteInterval(t *testing.T, d time.Duration) {
	t.Helper()
	old := writeInterval
	writeInterval = d
	t.Cleanup(func() { writeInterval = old })
}

// messageCapServer is a document server that relays at most relayed Socket.IO
// events per connection and cuts a connection on the next one, as Mail.ru does
// since November 2026. It counts the 42 events and data cursors of every
// connection and records whether each connection left the document.
type messageCapServer struct {
	*httptest.Server
	relayed   int
	authDelay time.Duration

	mu    sync.Mutex
	conns []*messageCapConn
	cuts  int
}

type messageCapConn struct {
	events  int
	cursors int
	left    bool
	times   []time.Time
}

func newMessageCapServer(t *testing.T, relayed int, authDelay time.Duration) *messageCapServer {
	t.Helper()
	ms := &messageCapServer{relayed: relayed, authDelay: authDelay}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v4/r7/edit", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"token": "tok",
			"api":   ms.URL,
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
		rc := &messageCapConn{}
		ms.mu.Lock()
		ms.conns = append(ms.conns, rc)
		ms.mu.Unlock()
		c.WriteMessage(websocket.TextMessage, []byte(`0{"sid":"eio1","upgrades":[],"pingInterval":25000,"pingTimeout":20000}`))
		for {
			_, m, err := c.ReadMessage()
			if err != nil {
				return
			}
			text := string(m)
			if strings.HasPrefix(text, "40{") {
				c.WriteMessage(websocket.TextMessage, []byte(`40{"sid":"ns1"}`))
			}
			if strings.HasPrefix(text, "42") {
				ms.mu.Lock()
				rc.events++
				if rc.events > ms.relayed {
					ms.cuts++
					ms.mu.Unlock()
					_ = c.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(4004, "access deny"), time.Now().Add(time.Second))
					return
				}
				isData := strings.Contains(text, `"type":"cursor"`) && !strings.Contains(text, keepAlivePayload)
				if isData {
					rc.cursors++
					rc.times = append(rc.times, time.Now())
				}
				if strings.Contains(text, `"type":"close"`) {
					rc.left = true
				}
				ms.mu.Unlock()
				if strings.Contains(text, `"type":"auth"`) {
					if ms.authDelay > 0 {
						time.Sleep(ms.authDelay)
					}
					c.WriteMessage(websocket.TextMessage, []byte(`42["message",{"type":"auth","result":1}]`))
				}
			}
		}
	})
	ms.Server = httptest.NewServer(mux)
	return ms
}

func (ms *messageCapServer) snapshot() ([]messageCapConn, int) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	out := make([]messageCapConn, len(ms.conns))
	for i, c := range ms.conns {
		out[i] = *c
		out[i].times = append([]time.Time(nil), c.times...)
	}
	return out, ms.cuts
}

// Since November 2026 the document server relays only a fixed number of
// messages per connection (12, then cuts the 13th with 4004). With the byte
// quota out of the picture, a connection must hand over from rotateAfterMsgs
// and hold data at connMaxMsgs until the fresh connection takes over, so no
// message is lost and the server never cuts a connection.
func TestConnectionRotatesBeforeTheServerMessageCap(t *testing.T) {
	withAllowance(t, 1000, 1000)
	withWriteInterval(t, 0)
	withMessageLimits(t, 5, 11)
	oldAfter, oldRetire := rotateAfter, retireAfter
	t.Cleanup(func() { rotateAfter, retireAfter = oldAfter, oldRetire })
	rotateAfter = 1 << 30 // only the message count rotates here
	retireAfter = 50 * time.Millisecond

	const relayed = 12
	ms := newMessageCapServer(t, relayed, 50*time.Millisecond)
	defer ms.Close()
	defer func(u string) { editAPIURL = u }(editAPIURL)
	editAPIURL = ms.URL + "/api/v4/r7/edit"

	tr := NewMailruDocsTransport("AbCdEfGh1/IjKlMnOp2", transport.DefaultConfig())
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

	// 30 frames are more than two connections can carry under the cap.
	const frames = 30
	dropped := false
	for i := 0; i < frames; i++ {
		if err := tr.Send(make([]byte, 1000)); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		dropped = dropped || !tr.IsConnected()
	}
	deadline = time.Now().Add(5 * time.Second)
	var conns []messageCapConn
	for time.Now().Before(deadline) {
		conns, _ = ms.snapshot()
		total := 0
		allLeft := len(conns) > 0
		for i, c := range conns {
			total += c.cursors
			if i < len(conns)-1 && !c.left {
				allLeft = false
			}
		}
		if total == frames && allLeft {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	conns, cuts := ms.snapshot()
	total := 0
	for _, c := range conns {
		total += c.cursors
	}
	if total != frames {
		t.Fatalf("%d of %d frames arrived", total, frames)
	}
	if cuts != 0 {
		t.Fatalf("the server cut %d connection(s) at the message cap", cuts)
	}
	if dropped {
		t.Error("the transport went disconnected while a connection handed over")
	}
	if len(conns) < 3 {
		t.Fatalf("%d connections for %d frames, want at least 3", len(conns), frames)
	}
	for i, c := range conns {
		if c.events > relayed {
			t.Errorf("connection %d sent %d events, server relays only %d", i+1, c.events, relayed)
		}
		if i < len(conns)-1 && !c.left {
			t.Errorf("connection %d was replaced but did not leave the document", i+1)
		}
	}
	if conns[len(conns)-1].left {
		t.Error("the connection in use left the document")
	}
}

// WaitSend must not let a batch close while the connection is at its message
// cap: the writer would hold it until a fresh connection takes over.
func TestWaitSendWaitsWhileAtTheMessageCap(t *testing.T) {
	withMessageLimits(t, 8, 2)
	tr := NewMailruDocsTransport("Vuri/test", transport.DefaultConfig())
	s := &DocSession{budget: budget{rate: 0}}
	s.sentMsgs.Store(2)
	s.rotating.Store(true) // a rotation is already under way
	tr.session = s
	tr.SetConnected(true)

	done := make(chan bool, 1)
	go func() { done <- tr.WaitSend(nil) }()
	select {
	case <-done:
		t.Fatal("WaitSend returned while the connection was at the message cap")
	case <-time.After(60 * time.Millisecond):
	}

	tr.Mu.Lock()
	tr.session = &DocSession{budget: budget{rate: 0}}
	tr.Mu.Unlock()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("WaitSend gave up")
		}
	case <-time.After(time.Second):
		t.Fatal("WaitSend did not return after a fresh connection took over")
	}
}

// Data cursors keep the server's write interval apart, so a fresh connection
// with a full allowance is not spent in a burst before its successor comes up.
func TestDataCursorsArePaced(t *testing.T) {
	withAllowance(t, 1000, 1000)
	withMessageLimits(t, 0, 0)
	withWriteInterval(t, 80*time.Millisecond)
	oldAfter := rotateAfter
	t.Cleanup(func() { rotateAfter = oldAfter })
	rotateAfter = 1 << 30

	ms := newMessageCapServer(t, 1000, 0)
	defer ms.Close()
	defer func(u string) { editAPIURL = u }(editAPIURL)
	editAPIURL = ms.URL + "/api/v4/r7/edit"

	tr := NewMailruDocsTransport("AbCdEfGh1/IjKlMnOp2", transport.DefaultConfig())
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

	const frames = 3
	for i := 0; i < frames; i++ {
		if err := tr.Send([]byte{byte(i)}); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
	}
	deadline = time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		conns, _ := ms.snapshot()
		if len(conns) > 0 && len(conns[0].times) == frames {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	conns, _ := ms.snapshot()
	if len(conns) == 0 {
		t.Fatal("no connection opened")
	}
	if len(conns) != 1 || len(conns[0].times) != frames {
		t.Fatalf("got %d connections with %d data cursors, want 1 with %d", len(conns), len(conns[0].times), frames)
	}
	for i := 1; i < len(conns[0].times); i++ {
		if gap := conns[0].times[i].Sub(conns[0].times[i-1]); gap < 60*time.Millisecond {
			t.Errorf("cursors %d and %d went out %v apart, want about %v", i, i+1, gap, 80*time.Millisecond)
		}
	}
}

// The shipped mail.ru limits: 5 messages a second (the server's own
// allowance), rotation after 5 events so the successor is in place while
// the old connection still has room under the 11-event cap, and 11 events
// before a connection holds data, under the 12 the server relays.
func TestDefaultMessageAndRateLimits(t *testing.T) {
	if sendRate != 5.0 {
		t.Errorf("sendRate = %v, want 5 messages/s", sendRate)
	}
	if sendBurst > 50.0 {
		t.Errorf("sendBurst = %v, want under the server's burst of about 50", sendBurst)
	}
	if writeInterval != 200*time.Millisecond {
		t.Errorf("writeInterval = %v, want 200ms (5/s)", writeInterval)
	}
	if rotateAfterMsgs != 5 {
		t.Errorf("rotateAfterMsgs = %d, want 5", rotateAfterMsgs)
	}
	if connMaxMsgs != 11 {
		t.Errorf("connMaxMsgs = %d, want 11 under the server's 12", connMaxMsgs)
	}
	if rotateAfterMsgs >= connMaxMsgs {
		t.Errorf("rotateAfterMsgs = %d does not leave room under connMaxMsgs = %d", rotateAfterMsgs, connMaxMsgs)
	}
	lim := currentLimits()
	if lim.rate != 5.0 || lim.writeInterval != 200*time.Millisecond ||
		lim.rotateAfterMsgs != 5 || lim.connMaxMsgs != 11 {
		t.Errorf("currentLimits = %+v", lim)
	}
}
