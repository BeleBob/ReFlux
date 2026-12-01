package yandex

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestExtractUserIDFromCookie pins what the conference API receives in X-Uid:
// the numeric account id inside Session_id, not the session. Sending the
// session is answered with 401, and a create request without the header with
// 400, so both bugs look like "the API refuses to create a meeting".
func TestExtractUserIDFromCookie(t *testing.T) {
	cases := []struct {
		name    string
		cookies string
		want    string
	}{
		{
			name:    "session with uid",
			cookies: "yandexuid=1; Session_id=9:1700000000.5.0.abcd|4242424242.-1.20000.0|1:1700000000.9.9.x; i=x",
			want:    "4242424242",
		},
		{
			name:    "single segment after the pipe",
			cookies: "Session_id=3:1700000000.5.0|4242424242.-1.20000.0",
			want:    "4242424242",
		},
		{
			name:    "leading non-numeric segment",
			cookies: "Session_id=aaaa.bbbb|4242424242.-1.20000.0",
			want:    "4242424242",
		},
		{name: "no session", cookies: "yandexuid=1; i=x", want: ""},
		{name: "session without a pipe", cookies: "Session_id=3:1700000000.5.0.plain", want: ""},
		{name: "empty uid", cookies: "Session_id=3:1700000000.5.0|.-1.20000.0", want: ""},
		{name: "non-numeric uid", cookies: "Session_id=3:1700000000.5.0|abc.-1", want: ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractUserIDFromCookie(tc.cookies); got != tc.want {
				t.Errorf("extractUserIDFromCookie(%q) = %q, want %q", tc.cookies, got, tc.want)
			}
		})
	}
}

// TestTelemostCreateSendsNumericUID drives the real create request (POST
// /conferences, the path taken when no conference URL is configured) against
// a fake API and checks the headers the API validates.
func TestTelemostCreateSendsNumericUID(t *testing.T) {
	const cookies = "yandexuid=1; Session_id=9:1700000000.5.0.abcd|4242424242.-1.20000.0|1:1700000000.9.9.x"
	var gotMethod, gotPath, gotUID, gotInstanceID, gotIdempotencyKey string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath = r.Method, r.URL.Path
		gotUID = r.Header.Get("X-Uid")
		gotInstanceID = r.Header.Get("Client-Instance-Id")
		gotIdempotencyKey = r.Header.Get("idempotency-key")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"uri":                  "https://telemost.yandex.ru/j/42424242424242",
			"room_id":              "room",
			"peer_id":              "peer",
			"credentials":          "c",
			"client_configuration": map[string]interface{}{"media_server_url": "ws://127.0.0.1:1"},
		})
	}))
	defer srv.Close()
	saved := telemostAPI
	telemostAPI = srv.URL
	t.Cleanup(func() { telemostAPI = saved })

	tr := &TelemostTransport{
		cookies:          cookies,
		clientInstanceID: "instance-1",
		idempotencyKey:   "key-1",
	}
	tr.userID = extractUserIDFromCookie(tr.cookies)
	if tr.userID == "" {
		t.Fatal("no user id extracted from the cookies")
	}
	if err := tr.getConnectionInfo(); err != nil {
		t.Fatalf("getConnectionInfo: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Errorf("method = %q, want POST", gotMethod)
	}
	if gotPath != "/conferences" {
		t.Errorf("path = %q, want /conferences", gotPath)
	}
	if gotUID != "4242424242" {
		t.Errorf("X-Uid = %q, want the numeric uid 4242424242", gotUID)
	}
	if gotInstanceID != "instance-1" {
		t.Errorf("Client-Instance-Id = %q, want instance-1", gotInstanceID)
	}
	if gotIdempotencyKey != "key-1" {
		t.Errorf("idempotency-key = %q, want key-1", gotIdempotencyKey)
	}
	if tr.roomID != "room" {
		t.Errorf("roomID = %q, want room", tr.roomID)
	}
}
