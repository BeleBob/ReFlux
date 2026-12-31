package yandex

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The join request used to wait 15 s; starts are parallel now, so it is only
// this carrier's worst-case delay, and it must be 5 s. A fake API that never
// answers must time out at the configured bound, not hang.
func TestTelemostConnectionInfoTimeout(t *testing.T) {
	if telemostHTTPTimeout != 5*time.Second {
		t.Fatalf("default telemost HTTP timeout = %v, want 5s", telemostHTTPTimeout)
	}
	savedTimeout, savedAPI := telemostHTTPTimeout, telemostAPI
	t.Cleanup(func() { telemostHTTPTimeout, telemostAPI = savedTimeout, savedAPI })
	telemostHTTPTimeout = 100 * time.Millisecond

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	telemostAPI = srv.URL
	t.Cleanup(srv.Close)

	tr := &TelemostTransport{
		conferenceURL:    "https://telemost.yandex.ru/j/4242",
		clientInstanceID: "instance-1",
		idempotencyKey:   "key-1",
	}
	started := time.Now()
	err := tr.getConnectionInfo()
	if err == nil {
		t.Fatal("a silent API returned no error")
	}
	if took := time.Since(started); took > 2*time.Second {
		t.Fatalf("getConnectionInfo waited %v, want about %v", took, telemostHTTPTimeout)
	}
}

// A 500 from the conference API is an error, not a half-filled session.
func TestTelemostConnectionInfoServerError(t *testing.T) {
	savedAPI := telemostAPI
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "upstream failed", http.StatusInternalServerError)
	}))
	telemostAPI = srv.URL
	t.Cleanup(srv.Close)
	t.Cleanup(func() { telemostAPI = savedAPI })

	tr := &TelemostTransport{
		conferenceURL:    "https://telemost.yandex.ru/j/4242",
		clientInstanceID: "instance-1",
		idempotencyKey:   "key-1",
	}
	err := tr.getConnectionInfo()
	if err == nil {
		t.Fatal("HTTP 500: getConnectionInfo returned no error")
	}
	if !strings.Contains(err.Error(), "status 500") {
		t.Fatalf("error = %v, want the 500 status reported", err)
	}
	if tr.mediaServerURL != "" {
		t.Fatalf("mediaServerURL = %q after a 500", tr.mediaServerURL)
	}
}
