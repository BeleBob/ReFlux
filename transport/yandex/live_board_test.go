package yandex

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// Live probe of a real whiteboard: what a reader sees without a Session, and
// what a writer leaves behind. It runs only with OPENFLUX_BOARDS_HASH set (a
// board the owner created, guests allowed):
//
//	OPENFLUX_BOARDS_HASH=<hash> go test ./transport/yandex -run TestLiveWhiteboard -v -count=1
//
// It writes two small objects and drops them again at the end.
func TestLiveWhiteboard(t *testing.T) {
	hash := os.Getenv("OPENFLUX_BOARDS_HASH")
	if hash == "" {
		t.Skip("OPENFLUX_BOARDS_HASH is not set")
	}

	// The index: is the board there at all?
	info, err := WhiteboardInfo(hash, 10*time.Second)
	if err != nil {
		t.Fatalf("index: %v", err)
	}
	t.Logf("board %s: %d slide(s), current %q, ws %q", hash[:8], len(info.Slides), info.Current, info.WSHost)

	writer, err := OpenBoardWriter(hash, 20*time.Second)
	if err != nil {
		t.Fatalf("open the board: %v", err)
	}
	defer writer.Close()
	t.Logf("snapshot: %d bytes, objects: %v", len(writer.c.ack), bytes.Contains(writer.c.ack, []byte(`"objects"`)))

	// A reader that joins *after* the write: does it see the object?
	first := []byte("RFB1\x00probe")
	id1, err := writer.Write(first, 10*time.Second)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	defer writer.Drop(id1) //nolint:errcheck // cleanup only
	objects, err := ReadBoardObjects(hash, 20*time.Second)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	found := false
	for _, o := range objects {
		if bytes.Equal(o, first) {
			found = true
		}
	}
	t.Logf("a reader that joined afterwards sees the object: %v (%d object(s) on the slide)", found, len(objects))
	if !found {
		t.Fatal("the written object is not in a later reader's snapshot")
	}

	// A reader that is already subscribed sees a new object as a broadcast.
	observer, err := openBoard(hash, 20*time.Second)
	if err != nil {
		t.Fatalf("open an observer: %v", err)
	}
	defer observer.close()
	second := []byte("RFB1\x00probe2")
	id2, err := writer.Write(second, 10*time.Second)
	if err != nil {
		t.Fatalf("write the second object: %v", err)
	}
	defer writer.Drop(id2) //nolint:errcheck // cleanup only
	seen := observer.waitFor(base64.StdEncoding.EncodeToString(second), 8*time.Second)
	t.Logf("a reader subscribed before the write sees it as a broadcast: %v", seen)

	// A record is not one of ours: the bulletin layer filters by "RFB1".
	foreign := false
	for _, o := range objects {
		if !bytes.HasPrefix(o, []byte("RFB1")) {
			foreign = true
		}
	}
	t.Logf("the snapshot also carries objects that are not records: %v", foreign)
}

// waitFor reads broadcasts until value shows up or the wait runs out.
func (c *boardConn) waitFor(value string, wait time.Duration) bool {
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		_ = c.conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		_, m, err := c.conn.ReadMessage()
		if err != nil {
			return false
		}
		if len(m) == 1 && m[0] == '2' {
			_ = c.sess.writeRaw("3")
			continue
		}
		if bytes.Contains(m, []byte(value)) {
			return true
		}
	}
	return false
}

// jsonPaths lists where key sits in the snapshot's JSON, so a reader knows the
// shape without printing anybody's content. Kept for the report of the live
// probe; the parser above no longer needs it.
func jsonPaths(raw []byte, key string) []string {
	i := strings.IndexByte(string(raw), '[')
	if i < 0 {
		return nil
	}
	var decoded interface{}
	if json.Unmarshal(raw[i:], &decoded) != nil {
		return nil
	}
	var out []string
	var walk func(v interface{}, path string)
	walk = func(v interface{}, path string) {
		switch t := v.(type) {
		case map[string]interface{}:
			for k, item := range t {
				next := path + "." + k
				if k == key {
					out = append(out, next)
				}
				walk(item, next)
			}
		case []interface{}:
			for idx, item := range t {
				walk(item, fmt.Sprintf("%s[%d]", path, idx))
			}
		}
	}
	walk(decoded, "")
	return out
}
