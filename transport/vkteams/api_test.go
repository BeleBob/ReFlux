package vkteams

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"
)

const (
	testHash      = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789-_AbCdEfGhIjKl" // 56 url-safe chars
	testCanonical = "https://calls.myteam.mail.ru/join/" + testHash
	// Distinctive values so a leak into an error or a log is caught.
	testGuestToken = "id+token/with=padding"
	testOKToken    = "$uumk-SECRETTOKEN-0123456789"
	testSessionKey = "skey-SECRET-1"
	testIDToken    = "idt-SECRET-1"
)

func writeTestJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// fakeFlow is a fake rapi + fb.do backend. Fields change what an endpoint
// answers; every request is recorded for assertions.
type fakeFlow struct {
	t *testing.T

	authCode      int
	authReason    string
	linkInfoCode  int
	linkInfoID    string
	joinErrCode   int
	joinReply     map[string]any
	omitAimSID    bool
	omitSessionID bool
	guestSN       string
	guestToken    string
	okToken       string
	sessionKey    string
	extID         string
	createdLink   string

	calls        []string
	guestName    string
	guestScopes  []string
	startBody    string
	linkInfoHash string
	joinForm     url.Values
	createForm   url.Values
	sessionData  map[string]any
}

func newFakeFlow(t *testing.T) (*fakeFlow, *API) {
	t.Helper()
	f := &fakeFlow{
		t:            t,
		authCode:     statusOK,
		linkInfoCode: codeInfoDenied,
		linkInfoID:   "conv-1",
		guestSN:      "abc123@guest",
		guestToken:   testGuestToken,
		okToken:      testOKToken,
		sessionKey:   testSessionKey,
		extID:        "ext-1",
		createdLink:  testHash,
		joinReply: map[string]any{
			"endpoint":      "wss://videowebrtc.okcdn.ru/ws2?token=ws-SECRET",
			"wt_endpoint":   "https://videowebrtc.okcdn.ru:23456/wt?token=SECRET",
			"token":         "ws-SECRET",
			"id":            "conv-9",
			"device_idx":    0,
			"client_type":   "VK_TEAMS",
			"p2p_forbidden": false,
			"stun_server":   map[string]any{"urls": []string{"stun:193.203.43.16:19302"}},
			"turn_server":   map[string]any{"urls": []string{"turn:193.203.43.16:19302"}, "username": "1:2", "credential": "c"},
		},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	api := &API{
		APIBase: srv.URL,
		FBBase:  srv.URL,
		HTTP:    srv.Client(),
		Now:     func() time.Time { return time.Unix(1700000000, 0) },
	}
	return f, api
}

func (f *fakeFlow) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.t.Helper()
	switch r.URL.Path {
	case "/api/v150/rapi/auth/guest":
		f.calls = append(f.calls, stageGuest)
		var body struct {
			ReqID  string `json:"reqId"`
			Params struct {
				Name   string   `json:"name"`
				Scopes []string `json:"scopes"`
			} `json:"params"`
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			f.t.Errorf("auth/guest body: %v", err)
		}
		if body.ReqID == "" {
			f.t.Error("auth/guest: empty reqId")
		}
		f.guestName, f.guestScopes = body.Params.Name, body.Params.Scopes
		if f.authCode != statusOK {
			writeTestJSON(w, map[string]any{"status": map[string]any{"code": f.authCode, "reason": f.authReason}})
			return
		}
		writeTestJSON(w, map[string]any{
			"status": map[string]any{"code": statusOK},
			"results": map[string]any{
				"sn":    f.guestSN,
				"token": f.guestToken,
			},
		})
	case "/api/v150/wim/aim/startSession":
		f.calls = append(f.calls, stageStart)
		raw, _ := io.ReadAll(r.Body)
		f.startBody = string(raw)
		if f.omitAimSID {
			writeTestJSON(w, map[string]any{"response": map[string]any{"data": map[string]any{}}})
			return
		}
		writeTestJSON(w, map[string]any{"response": map[string]any{"data": map[string]any{"aimsid": "aim-1"}}})
	case "/api/v150/rapi/okcalls/getAuthToken":
		f.calls = append(f.calls, stageCallToken)
		writeTestJSON(w, map[string]any{"status": map[string]any{"code": statusOK}, "results": map[string]any{"token": f.okToken}})
	case "/api/v150/rapi/okcalls/callLinkInfo":
		f.calls = append(f.calls, stageLinkInfo)
		var body struct {
			Params struct {
				JoinLink string `json:"joinLink"`
			} `json:"params"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		f.linkInfoHash = body.Params.JoinLink
		if f.linkInfoCode != statusOK {
			writeTestJSON(w, map[string]any{"status": map[string]any{"code": f.linkInfoCode, "reason": "Method forbidden"}})
			return
		}
		writeTestJSON(w, map[string]any{"status": map[string]any{"code": statusOK}, "results": map[string]any{"id": f.linkInfoID}})
	case "/fb.do":
		if err := r.ParseForm(); err != nil {
			f.t.Errorf("fb.do form: %v", err)
		}
		method := r.PostForm.Get("method")
		f.calls = append(f.calls, "fb:"+method)
		if r.PostForm.Get("format") != "JSON" || r.PostForm.Get("application_key") != fbAppKey {
			f.t.Errorf("fb.do %s: format=%q key=%q", method, r.PostForm.Get("format"), r.PostForm.Get("application_key"))
		}
		switch method {
		case stageLogin:
			var sd map[string]any
			if err := json.Unmarshal([]byte(r.PostForm.Get("session_data")), &sd); err != nil {
				f.t.Errorf("session_data: %v", err)
			}
			f.sessionData = sd
			if f.omitSessionID {
				writeTestJSON(w, map[string]any{"uid": 1})
				return
			}
			writeTestJSON(w, map[string]any{"uid": 1, "session_key": f.sessionKey, "external_user_id": f.extID})
		case stageCreate:
			f.createForm = r.PostForm
			writeTestJSON(w, map[string]any{"join_link": f.createdLink, "id": "conv-new"})
		case stageJoin:
			f.joinForm = r.PostForm
			if f.joinErrCode != 0 {
				writeTestJSON(w, map[string]any{"error_code": f.joinErrCode, "error_msg": "SECRET service message " + testOKToken})
				return
			}
			writeTestJSON(w, f.joinReply)
		default:
			f.t.Errorf("unexpected fb.do method %q", method)
			http.Error(w, "unexpected", http.StatusInternalServerError)
		}
	default:
		f.t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
		http.Error(w, "unexpected", http.StatusNotFound)
	}
}

func TestCreateRoom(t *testing.T) {
	f, api := newFakeFlow(t)
	room, err := api.CreateRoom(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if room != testCanonical {
		t.Errorf("room = %q, want %q", room, testCanonical)
	}
	wantCalls := []string{stageGuest, stageStart, stageCallToken, "fb:" + stageLogin, "fb:" + stageCreate}
	if strings.Join(f.calls, ",") != strings.Join(wantCalls, ",") {
		t.Errorf("calls = %v, want %v", f.calls, wantCalls)
	}
	if f.guestName == "" {
		t.Error("auth/guest sent an empty guest name")
	}
	if len(f.guestScopes) != 1 || !strings.HasPrefix(f.guestScopes[0], "calls/") || len(f.guestScopes[0]) <= len("calls/") {
		t.Errorf("auth/guest scopes = %v, want one calls/<hash>", f.guestScopes)
	}
	// anonymLogin spends the okcalls token with the SDK's anonymous login.
	if f.sessionData["auth_token"] != testOKToken || f.sessionData["client_type"] != "SDK_JS" || f.sessionData["version"] != float64(3) {
		t.Errorf("session_data = %v", f.sessionData)
	}
	if id, _ := f.sessionData["device_id"].(string); !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(id) {
		t.Errorf("device_id = %q, want a v4 uuid", id)
	}
	// startConversation asks for a join link as a guest.
	if f.createForm.Get("createJoinLink") != "true" || f.createForm.Get("isVideo") != "false" ||
		f.createForm.Get("protocolVersion") != "6" || f.createForm.Get("session_key") != testSessionKey {
		t.Errorf("startConversation form = %v", f.createForm)
	}
	if !regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`).MatchString(f.createForm.Get("conversationId")) {
		t.Errorf("conversationId = %q, want a v4 uuid", f.createForm.Get("conversationId"))
	}
}

func TestCreateRoomJoinLinkURL(t *testing.T) {
	f, api := newFakeFlow(t)
	f.createdLink = testCanonical
	room, err := api.CreateRoom(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if room != testCanonical {
		t.Errorf("room = %q, want %q", room, testCanonical)
	}
}

func TestStartSessionFormIsBrowserExact(t *testing.T) {
	f, api := newFakeFlow(t)
	if _, err := api.CreateRoom(context.Background()); err != nil {
		t.Fatal(err)
	}
	body := f.startBody
	if !strings.Contains(body, "a="+url.QueryEscape(testGuestToken)) {
		t.Errorf("a= is not percent-encoded: %s", body)
	}
	if !strings.Contains(body, "userSn="+url.QueryEscape("abc123@guest")) {
		t.Errorf("userSn= is not percent-encoded: %s", body)
	}
	if strings.Contains(body, "%2C") {
		t.Errorf("commas were percent-encoded; the server rejects that with Invalid events=: %s", body)
	}
	for _, want := range []string{
		"events=myInfo,presence,", "assertCaps=094613584C7F11D18222444553540000,",
		"includePresenceFields=aimId,displayId,", "subscriptions=%5B%7B%22type%22",
		"k=" + akesDevID, "sessionTimeout=2592000",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("startSession body lacks %q", want)
		}
	}
	if strings.Contains(body, "includePresenceFields=aimId%2C") {
		t.Error("includePresenceFields was percent-encoded")
	}
}

func TestJoinChain(t *testing.T) {
	f, api := newFakeFlow(t)
	join, err := api.Join(context.Background(), testCanonical, "")
	if err != nil {
		t.Fatal(err)
	}
	wantCalls := []string{stageGuest, stageStart, stageCallToken, stageLinkInfo, "fb:" + stageLogin, "fb:" + stageJoin}
	if strings.Join(f.calls, ",") != strings.Join(wantCalls, ",") {
		t.Errorf("calls = %v, want %v", f.calls, wantCalls)
	}
	if len(f.guestScopes) != 1 || f.guestScopes[0] != "calls/"+testHash {
		t.Errorf("auth/guest scopes = %v, want calls/%s", f.guestScopes, testHash)
	}
	if f.guestName == "" {
		t.Error("empty guest name")
	}
	if f.linkInfoHash != testHash {
		t.Errorf("callLinkInfo joinLink = %q, want %q", f.linkInfoHash, testHash)
	}
	if got := f.joinForm.Get("joinLink"); got != testHash {
		t.Errorf("joinLink = %q", got)
	}
	if f.joinForm.Get("isVideo") != "false" || f.joinForm.Get("protocolVersion") != "6" ||
		f.joinForm.Get("capabilities") != "253F" || f.joinForm.Get("anonymToken") != testOKToken ||
		f.joinForm.Get("session_key") != testSessionKey {
		t.Errorf("join form = %v", f.joinForm)
	}
	if join.RoomURL != testCanonical || join.ConversationID != "conv-9" || join.ExternalUserID != "ext-1" {
		t.Errorf("join identity = %+v", join)
	}
	if join.Endpoint == "" || join.Token != "ws-SECRET" || join.ClientType != "VK_TEAMS" || join.DeviceIdx != 0 || join.P2PForbidden {
		t.Errorf("join reply = %+v", join)
	}
	var stun, turn map[string]any
	if err := json.Unmarshal(join.StunServer, &stun); err != nil || stun["urls"] == nil {
		t.Errorf("stun_server = %s (%v)", join.StunServer, err)
	}
	if err := json.Unmarshal(join.TurnServer, &turn); err != nil || turn["credential"] != "c" || turn["username"] != "1:2" {
		t.Errorf("turn_server = %s (%v)", join.TurnServer, err)
	}
}

func TestJoinFallsBackToGuestSNAsExternalUser(t *testing.T) {
	f, api := newFakeFlow(t)
	f.extID = ""
	join, err := api.Join(context.Background(), testHash, "Иван")
	if err != nil {
		t.Fatal(err)
	}
	if join.ExternalUserID != "abc123@guest" {
		t.Errorf("external user id = %q, want the guest sn", join.ExternalUserID)
	}
	if f.guestName != "Иван" {
		t.Errorf("guest name = %q, want the given one", f.guestName)
	}
}

func TestLinkInfoForbiddenIsFatal(t *testing.T) {
	f, api := newFakeFlow(t)
	f.linkInfoCode = codeLinkGone
	_, err := api.Join(context.Background(), testCanonical, "")
	if !errors.Is(err, ErrLinkForbidden) {
		t.Fatalf("err = %v, want ErrLinkForbidden", err)
	}
	for _, c := range f.calls {
		if c == "fb:"+stageJoin {
			t.Error("join ran after a forbidden link info")
		}
	}
}

func TestRefusalsAndReasons(t *testing.T) {
	t.Run("auth name needed", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.authCode = codeNameNeeded
		f.authReason = "Name required"
		_, err := api.CreateRoom(context.Background())
		if !errors.Is(err, ErrNameRequired) {
			t.Fatalf("err = %v, want ErrNameRequired", err)
		}
		if Reason(err) != ReasonVKError {
			t.Errorf("Reason = %q, want vk_error", Reason(err))
		}
		if strings.Contains(err.Error(), testGuestToken) || strings.Contains(err.Error(), testHash) {
			t.Errorf("error leaks room or token: %v", err)
		}
	})
	t.Run("rapi plain reason", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.authCode = 12345
		f.authReason = "Method forbidden"
		_, err := api.CreateRoom(context.Background())
		if !errors.Is(err, ErrAPIRejected) || !strings.Contains(err.Error(), "Method forbidden") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("rapi reason with punctuation is dropped", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.authCode = 12345
		f.authReason = "bad /secret/link"
		_, err := api.CreateRoom(context.Background())
		if err == nil || strings.Contains(err.Error(), "/secret/link") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("link unknown", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.linkInfoCode = statusOK
		f.joinErrCode = codeLinkUnknown
		_, err := api.Join(context.Background(), testCanonical, "")
		if !errors.Is(err, ErrLinkUnknown) {
			t.Fatalf("err = %v, want ErrLinkUnknown", err)
		}
		if Reason(err) != ReasonLinkUnknown {
			t.Errorf("Reason = %q, want link_unknown", Reason(err))
		}
		if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), testHash) {
			t.Errorf("error leaks secrets: %v", err)
		}
	})
	t.Run("guests refused", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.linkInfoCode = statusOK
		f.joinErrCode = codeGuestsRefused
		_, err := api.Join(context.Background(), testCanonical, "")
		if !errors.Is(err, ErrGuestsRefused) || Reason(err) != ReasonGuestsRefused {
			t.Fatalf("err = %v (reason %q)", err, Reason(err))
		}
	})
	t.Run("other fb error", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.linkInfoCode = statusOK
		f.joinErrCode = 77
		_, err := api.Join(context.Background(), testCanonical, "")
		if !errors.Is(err, ErrAPIRejected) || Reason(err) != ReasonVKError {
			t.Fatalf("err = %v (reason %q)", err, Reason(err))
		}
	})
	t.Run("http status", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "boom "+testOKToken, http.StatusBadGateway)
		}))
		defer srv.Close()
		api := &API{APIBase: srv.URL, FBBase: srv.URL, HTTP: srv.Client()}
		_, err := api.CreateRoom(context.Background())
		if !errors.Is(err, ErrBadStatus) {
			t.Fatalf("err = %v, want ErrBadStatus", err)
		}
		if strings.Contains(err.Error(), testOKToken) || strings.Contains(err.Error(), "boom") {
			t.Errorf("error quotes the body: %v", err)
		}
		if Reason(err) != "" {
			t.Errorf("Reason = %q, want empty for a transport-level failure", Reason(err))
		}
	})
	t.Run("incomplete reply", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.omitAimSID = true
		_, err := api.CreateRoom(context.Background())
		if !errors.Is(err, ErrIncompleteReply) {
			t.Fatalf("err = %v, want ErrIncompleteReply", err)
		}
	})
	t.Run("network error has no reason", func(t *testing.T) {
		api := &API{
			APIBase: "http://127.0.0.1:1",
			FBBase:  "http://127.0.0.1:1",
			HTTP:    &http.Client{Timeout: 2 * time.Second},
		}
		_, err := api.CreateRoom(context.Background())
		if err == nil {
			t.Fatal("expected a network error")
		}
		if Reason(err) != "" {
			t.Errorf("Reason = %q, want empty", Reason(err))
		}
	})
	t.Run("empty endpoint", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.linkInfoCode = statusOK
		f.joinReply = map[string]any{"token": "x"}
		_, err := api.Join(context.Background(), testCanonical, "")
		if !errors.Is(err, ErrIncompleteReply) {
			t.Fatalf("err = %v, want ErrIncompleteReply", err)
		}
	})
	t.Run("empty session key", func(t *testing.T) {
		f, api := newFakeFlow(t)
		f.omitSessionID = true
		_, err := api.Join(context.Background(), testCanonical, "")
		if !errors.Is(err, ErrIncompleteReply) {
			t.Fatalf("err = %v, want ErrIncompleteReply", err)
		}
	})
}

func TestJoinRejectsBadRoom(t *testing.T) {
	f, api := newFakeFlow(t)
	if _, err := api.Join(context.Background(), "https://evil.example/room", ""); !errors.Is(err, ErrRoomRef) {
		t.Fatalf("err = %v, want ErrRoomRef", err)
	}
	if len(f.calls) != 0 {
		t.Errorf("bad room made requests: %v", f.calls)
	}
}
