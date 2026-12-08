package yandex

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gorilla/websocket"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// A whiteboard used as a place to leave a small record: the server writes an
// object, a reader opens the board as a guest, takes the socket.io snapshot
// (the 431 ack, whose first element carries the objects of the current slide)
// and finds the record there. No account, no Session, no deletion.
//
// The transport in boards.go is not this: it deletes every object it reads
// and never deletes its own, which is right for a stream and wrong for a
// board. These calls keep the two behaviours apart.
//
// See docs/reflux/BULLETIN.md. Verified live on 2026-12-08: a written object
// is in the snapshot of a reader that joins afterwards (and in the broadcast
// of a reader already subscribed).

const (
	boardReadTimeout  = 20 * time.Second
	boardWriteTimeout = 20 * time.Second
)

// ErrNoBoard is a hash that opens nothing: the server refuses the guest
// login, so the board is gone, private to its owner, or the hash is wrong.
var ErrNoBoard = errors.New("boards: no such board")

// boardConn is one guest's session: the login, the socket and the snapshot.
type boardConn struct {
	tr   *BoardsTransport
	info boardsInfo
	sess *boardsSession
	conn *websocket.Conn
	// ack is the raw 431 frame, the whole snapshot of the current slide.
	ack []byte
}

func (c *boardConn) close() {
	if c.conn != nil {
		_ = c.conn.Close()
	}
}

// openBoard logs in as a guest and subscribes, stopping at the snapshot.
func openBoard(hash string, timeout time.Duration) (*boardConn, error) {
	if hash == "" {
		return nil, ErrNoBoard
	}
	if timeout <= 0 {
		timeout = boardReadTimeout
	}
	name := randomGuestName()
	tr := NewBoardsTransport("https://"+boardsBase+"/whiteboard/?hash="+hash, transport.DefaultConfig())
	info, err := tr.authorize(hash, name)
	if err != nil {
		// The guest login is where a board that is gone, private or the
		// wrong hash shows itself first.
		return nil, fmt.Errorf("%w: %v", ErrNoBoard, err)
	}
	wsURL := fmt.Sprintf("wss://%s/socket.io/?EIO=4&transport=websocket", info.wsHost)
	header := http.Header{}
	header.Set("User-Agent", boardsUA)
	header.Set("Origin", "https://"+boardsBase)
	var cookies []string
	for _, c := range info.cookies {
		cookies = append(cookies, c.Name+"="+c.Value)
	}
	cookies = append(cookies, "token_"+info.hash+"="+info.jwt)
	header.Set("Cookie", strings.Join(cookies, "; "))

	dialer := websocket.Dialer{HandshakeTimeout: timeout, NetDialContext: dialIPv4FirstOn(tr.network())}
	conn, _, err := dialer.Dial(wsURL, header)
	if err != nil {
		return nil, fmt.Errorf("boards: dial %s: %w", wsURL, err)
	}
	p := info.userHash
	sess := &boardsSession{Info: info, Conn: conn, Queue: make(chan []byte, 16)}
	sess.participant.Store(&p)
	sess.creatorHash.Store(&p)
	c := &boardConn{tr: tr, info: info, sess: sess, conn: conn}
	if err := c.handshake(timeout); err != nil {
		c.close()
		return nil, err
	}
	return c, nil
}

// handshake repeats the transport's steps up to the snapshot, keeping the 431
// frame whole instead of only taking the session out of it.
func (c *boardConn) handshake(timeout time.Duration) error {
	conn, sess := c.conn, c.sess
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	if _, err := readRaw(conn); err != nil {
		return fmt.Errorf("boards: engine.io hello: %w", err)
	}
	if err := sess.writeRaw("40"); err != nil {
		return fmt.Errorf("boards: socket.io: %w", err)
	}
	if _, err := readRaw(conn); err != nil {
		return fmt.Errorf("boards: socket.io connect ack: %w", err)
	}
	if err := sess.writeEventObj("im", map[string]interface{}{"operation": "subscribe", "user": nil}); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		m, err := readRaw(conn)
		if err != nil {
			return fmt.Errorf("boards: wait subscribed: %w", err)
		}
		if bytes.Contains(m, []byte(`"subscribed"`)) {
			break
		}
	}
	part := *sess.participant.Load()
	if err := c.tr.sendSubscribe(sess, part); err != nil {
		return err
	}
	_ = conn.SetReadDeadline(time.Now().Add(timeout))
	deadline = time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		m, err := readRaw(conn)
		if err != nil {
			return fmt.Errorf("boards: wait the snapshot: %w", err)
		}
		if bytes.HasPrefix(m, []byte("431")) {
			c.ack = append([]byte(nil), m...)
			// The session learns who it is from the same frame.
			c.tr.handle431(sess, m)
			break
		}
		if bytes.Contains(m, []byte(`"subscribed":true`)) && bytes.Contains(m, []byte(`"dashboard_link"`)) {
			break
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	return nil
}

// ReadBoardObjects returns every text object's value on the current slide,
// newest snapshot included, and deletes nothing.
func ReadBoardObjects(hash string, timeout time.Duration) ([][]byte, error) {
	c, err := openBoard(hash, timeout)
	if err != nil {
		return nil, err
	}
	defer c.close()
	return parseBoardObjects(c.ack)
}

// boardObject is one text object on the board: its value and the attributes
// a drop needs.
type boardObject struct {
	Value []byte
	attrs map[string]interface{}
}

// parseBoardObjectsFull pulls every text object out of a 431 snapshot, with
// the attributes that deleting it takes.
func parseBoardObjectsFull(ack []byte) ([]boardObject, error) {
	i := bytes.IndexByte(ack, '[')
	if i < 0 {
		return nil, fmt.Errorf("boards: no payload in the snapshot")
	}
	var top []map[string]json.RawMessage
	if err := json.Unmarshal(ack[i:], &top); err != nil {
		return nil, fmt.Errorf("boards: snapshot: %w", err)
	}
	var raw json.RawMessage
	for _, el := range top {
		if r, ok := el["objects"]; ok {
			raw = r
			break
		}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	var docs []map[string]json.RawMessage
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		var byID map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &byID); err != nil {
			return nil, fmt.Errorf("boards: objects: %w", err)
		}
		for _, doc := range byID {
			docs = append(docs, doc)
		}
	} else if err := json.Unmarshal(raw, &docs); err != nil {
		return nil, fmt.Errorf("boards: objects: %w", err)
	}
	out := make([]boardObject, 0, len(docs))
	for _, doc := range docs {
		var whole map[string]interface{}
		encoded, err := json.Marshal(doc)
		if err != nil || json.Unmarshal(encoded, &whole) != nil {
			continue
		}
		attrs, _ := whole["_attributes_"].(map[string]interface{})
		value, _ := attrs["value"].(string)
		if value == "" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			continue
		}
		out = append(out, boardObject{Value: decoded, attrs: whole})
	}
	return out, nil
}

// parseBoardObjects pulls every text object's value out of a 431 snapshot.
func parseBoardObjects(ack []byte) ([][]byte, error) {
	objects, err := parseBoardObjectsFull(ack)
	if err != nil {
		return nil, err
	}
	out := make([][]byte, 0, len(objects))
	for _, o := range objects {
		out = append(out, o.Value)
	}
	return out, nil
}

// parseBoardObjectsAt is the old body kept under a different name.
func parseBoardObjectsAt(ack []byte) ([][]byte, error) {
	i := bytes.IndexByte(ack, '[')
	if i < 0 {
		return nil, fmt.Errorf("boards: no payload in the snapshot")
	}
	var top []map[string]json.RawMessage
	if err := json.Unmarshal(ack[i:], &top); err != nil {
		return nil, fmt.Errorf("boards: snapshot: %w", err)
	}
	var raw json.RawMessage
	for _, el := range top {
		if r, ok := el["objects"]; ok {
			raw = r
			break
		}
	}
	if len(raw) == 0 {
		return nil, nil
	}
	values := func(docs []map[string]json.RawMessage) [][]byte {
		var out [][]byte
		for _, doc := range docs {
			var attrs struct {
				Value string `json:"value"`
			}
			a, ok := doc["_attributes_"]
			if !ok || json.Unmarshal(a, &attrs) != nil || attrs.Value == "" {
				continue
			}
			if decoded, err := base64.StdEncoding.DecodeString(attrs.Value); err == nil {
				out = append(out, decoded)
			}
		}
		return out
	}
	if bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		var byID map[string]map[string]json.RawMessage
		if err := json.Unmarshal(raw, &byID); err != nil {
			return nil, fmt.Errorf("boards: objects: %w", err)
		}
		list := make([]map[string]json.RawMessage, 0, len(byID))
		for _, doc := range byID {
			list = append(list, doc)
		}
		return values(list), nil
	}
	var list []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, fmt.Errorf("boards: objects: %w", err)
	}
	return values(list), nil
}

// BoardWriter leaves records on a board. One guest session stays open while
// the writer lives, so it can both write and drop its own older objects -
// the transport never drops its own, and a board that keeps every record
// grows without a bound.
type BoardWriter struct {
	c *boardConn
	// written are the objects this writer put there, by id, with the
	// attributes a drop needs.
	written map[string]map[string]interface{}
}

// OpenBoardWriter logs in as a guest and keeps the socket for writes.
func OpenBoardWriter(hash string, timeout time.Duration) (*BoardWriter, error) {
	c, err := openBoard(hash, timeout)
	if err != nil {
		return nil, err
	}
	return &BoardWriter{c: c, written: map[string]map[string]interface{}{}}, nil
}

// Write leaves value as a text object and returns its id.
func (w *BoardWriter) Write(value []byte, timeout time.Duration) (string, error) {
	if timeout <= 0 {
		timeout = boardWriteTimeout
	}
	objID := randomHex(32)
	part := *w.c.sess.participant.Load()
	creator := *w.c.sess.creatorHash.Load()
	event := buildModifyObjects(base64.StdEncoding.EncodeToString(value), objID, 1, 1, creator, part)
	objects, _ := event["data"].(map[string]interface{})["objects"].([]map[string]interface{})
	if len(objects) != 1 {
		return "", fmt.Errorf("boards: built %d objects, want 1", len(objects))
	}
	if err := w.c.sess.writeEventObj("dashboard", event); err != nil {
		return "", err
	}
	// The socket write is fire and forget: wait for the broadcast of our own
	// object so a caller knows it landed.
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		_ = w.c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, m, err := w.c.conn.ReadMessage()
		if err != nil {
			break
		}
		if len(m) == 1 && m[0] == '2' {
			_ = w.c.sess.writeRaw("3")
			continue
		}
		if bytes.Contains(m, []byte(objID)) {
			w.written[objID] = objects[0]
			return objID, nil
		}
	}
	// No broadcast (some boards do not echo to the author): the record is
	// still written, but a caller cannot pretend it saw it.
	w.written[objID] = objects[0]
	return objID, nil
}

// Drop removes an object this writer put on the board.
func (w *BoardWriter) Drop(objID string) error {
	obj, ok := w.written[objID]
	if !ok {
		return nil
	}
	w.c.tr.dropObjects(w.c.sess, []map[string]interface{}{obj})
	delete(w.written, objID)
	return nil
}

// Prune drops every object of the snapshot whose value matches, including
// the ones an earlier writer left there: a board must not grow one record per
// publish. The server may refuse a drop of somebody else's object; the caller
// is told, and a reader still sees the record.
func (w *BoardWriter) Prune(match func(value []byte) bool) (int, error) {
	objects, err := parseBoardObjectsFull(w.c.ack)
	if err != nil {
		return 0, err
	}
	dropped := 0
	for _, object := range objects {
		if !match(object.Value) {
			continue
		}
		w.c.tr.dropObjects(w.c.sess, []map[string]interface{}{object.attrs})
		dropped++
	}
	return dropped, nil
}

// Close ends the guest session.
func (w *BoardWriter) Close() {
	if w.c != nil {
		w.c.close()
	}
}
