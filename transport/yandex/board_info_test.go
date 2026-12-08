package yandex

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// A test server standing in for boards.yandex.ru's /api.
func boardServer(t *testing.T, answer func(w http.ResponseWriter, r *http.Request)) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api" || r.Method != http.MethodPost {
			http.NotFound(w, r)
			return
		}
		answer(w, r)
	}))
	old := boardBase
	boardBase = strings.TrimPrefix(srv.URL, "https://")
	t.Cleanup(func() { boardBase = old })
	// apiRequest hard-codes https, and the test server's certificate is its
	// own: the test client trusts it, the code under test only builds the
	// request.
	oldTransport := http.DefaultTransport
	http.DefaultTransport = srv.Client().Transport
	t.Cleanup(func() { http.DefaultTransport = oldTransport })
	return srv
}

func TestWhiteboardInfoReadsTheSlideAndSocket(t *testing.T) {
	items, _ := json.Marshal([]map[string]string{{"hash": "slide-1", "name": "first"}, {"hash": "slide-2"}})
	boardServer(t, func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Action  string `json:"action"`
			Content string `json:"content"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		if body.Action != "get-whiteboard-info" {
			t.Errorf("action %q", body.Action)
		}
		raw, _ := base64.StdEncoding.DecodeString(body.Content)
		var content map[string]string
		json.Unmarshal(raw, &content)
		if content["hash"] != "abc" {
			t.Errorf("content hash %q", content["hash"])
		}
		json.NewEncoder(w).Encode(map[string]any{
			"presentation": map[string]any{
				"properties": map[string]any{"current_slide": "slide-2"},
				"items":      base64.StdEncoding.EncodeToString(items),
			},
			"socket_servers": []map[string]string{{"ip": "socket33.boards.yandex.ru"}},
		})
	})

	info, err := WhiteboardInfo("abc", 5*time.Second)
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if len(info.Slides) != 2 || info.Slides[0] != "slide-1" || info.Slides[1] != "slide-2" {
		t.Fatalf("slides %v", info.Slides)
	}
	if info.Current != "slide-2" {
		t.Fatalf("current %q", info.Current)
	}
	if info.WSHost != "socket33.boards.yandex.ru" {
		t.Fatalf("ws host %q", info.WSHost)
	}
}

// The server answers a wrong hash with HTTP 200 and an error object: a
// reader must be able to tell "no board" from "an empty board".
func TestWhiteboardInfoTellsNoBoard(t *testing.T) {
	boardServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"error": map[string]any{"code": 200, "description": "hash"},
		})
	})
	if _, err := WhiteboardInfo("wrong", 5*time.Second); !errors.Is(err, ErrNoBoard) {
		t.Fatalf("wrong hash: %v, want ErrNoBoard", err)
	}
}

// A board with no slides is a board: it is not the same as a missing one.
func TestWhiteboardInfoEmptyBoard(t *testing.T) {
	boardServer(t, func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"presentation": map[string]any{
				"properties": map[string]any{"current_slide": "only-slide"},
				"items":      "",
			},
		})
	})
	info, err := WhiteboardInfo("abc", 5*time.Second)
	if err != nil {
		t.Fatalf("info: %v", err)
	}
	if info.Current != "only-slide" || len(info.Slides) != 0 {
		t.Fatalf("info %+v", info)
	}
}

// An empty hash never goes to the network.
func TestWhiteboardInfoNeedsAHash(t *testing.T) {
	if _, err := WhiteboardInfo("", time.Second); !errors.Is(err, ErrNoBoard) {
		t.Fatalf("empty hash: %v", err)
	}
}
