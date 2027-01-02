package vkteams

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/p1neappleXpress/OpenFlux/internal/olcrtc/names"
	"github.com/p1neappleXpress/OpenFlux/netbind"
	"github.com/p1neappleXpress/OpenFlux/outbound"
)

// Constants of the VK Teams guest wire protocol. They were captured from
// the Myteam web client (VK Calls SDK 2.8.13 embedded) in the olcRTC spike
// of 2026-12-13 and live in olcRTC's internal/auth/vkteams; see NOTICE.md.
const (
	apiBaseDefault = "https://u.myteam.vmailru.net"
	fbBaseDefault  = "https://calls.okcdn.ru"

	rapiVer        = "v150"
	fbAppKey       = "CIAPPDKGDIHBABABA" // fb.do application_key of the VK Calls SDK the Myteam web client embeds
	akesDevID      = "ic1zmlWFTdkiTnkL"  // static public client key (akes_dev_id) inlined in the page HTML
	clientNameVal  = "webVKTeams"
	languageVal    = "ru-RU"
	sessionTimeout = "2592000" // 30 days, the IM session
	protocolVer    = "6"       // the SDK's joinFromMultipleDevices
	capabilities   = "253F"    // the VK_TEAMS feature mask, opaque to us

	statusOK       = 20000
	codeNameNeeded = 40000 // auth/guest: name or scopes field missing
	// callLinkInfo answers by the asking guest's own scope, not by the live
	// room: 40003 for the hash its auth/guest scope names (even when the
	// link is dead), 40300 for any other hash. Only the join tells a gone
	// room (fb.do 1114).
	codeLinkGone   = 40300 // callLinkInfo: a link outside this guest's scope
	codeInfoDenied = 40003 // callLinkInfo: this guest's scope, not its creator; the join still works

	// fb.do error codes the join reads: 1114 answers a link VK does not
	// know (a gone room), 960 a guest VK refuses (VK Calls closed anonymous
	// calls on 2026-12-02; VK Teams guests still work).
	codeLinkUnknown   = 1114
	codeGuestsRefused = 960

	requestLimit   = 8 << 20
	requestTimeout = 20 * time.Second
	reasonLimit    = 64

	contentJSON = "application/json"
	contentForm = "application/x-www-form-urlencoded"

	stageGuest     = "rapi/auth/guest"
	stageStart     = "wim/aim/startSession"
	stageCallToken = "rapi/okcalls/getAuthToken"
	stageLinkInfo  = "rapi/okcalls/callLinkInfo"
	stageLogin     = "auth.anonymLogin"
	stageJoin      = "vchat.joinConversationByLink"
	stageCreate    = "vchat.startConversation"
)

// Static capability blobs copied verbatim from the web client (public
// values, not secrets): the ICQ/BOS capability GUIDs and the event and
// presence field lists the startSession form names.
const (
	assertCaps = "094613584C7F11D18222444553540000,0946135C4C7F11D18222444553540000," +
		"0946135b4c7f11d18222444553540000,0946135E4C7F11D18222444553540000," +
		"AABC2A1AF270424598B36993C6231952,1f99494e76cbc880215d6aeab8e42268," +
		"A20C362CD4944B6EA3D1E77642201FD8,B5ED3E51C7AC4137B5926BC686E7A60D," +
		"094613504c7f11d18222444553540000,094613514c7f11d18222444553540000," +
		"094613564c7f11d18222444553540000,094613503c7f11d18222444553540000"
	interestCaps = "8eec67ce70d041009409a7c1602a5c84,094613504c7f11d18222444553540000," +
		"094613514c7f11d18222444553540000,094613564c7f11d18222444553540000"
	events = "myInfo,presence,buddylist,typing,hiddenChat,hist,mchat,sentIM,imState,dataIM,offlineIM," +
		"userAddedToBuddyList,service,lifestream,apps,permitDeny,diff,webrtcMsg"
	presence = "aimId,displayId,friendly,friendlyName,state,userType,statusMsg,statusTime,ssl,mute," +
		"counterEnabled,abContactName,abPhoneNumber,abPhones,official,quiet,autoAddition," +
		"largeIconId,nick,userState"
	// subscriptions is the one form value the browser percent-encodes
	// beside a/userSn; the server rejects a fully encoded form with
	// "Invalid events=" (spike quirk 3).
	subscriptions = `[{"type":"status"}]`
)

// Validation and refusal errors. None of them carries a link or a token;
// wrapped with a stage at call sites.
var (
	ErrNameRequired      = errors.New("vkteams: guest name required")
	ErrLinkForbidden     = errors.New("vkteams: call link outside the guest's scope")
	ErrLinkInfoForbidden = errors.New("vkteams: call link info forbidden")
	ErrAPIRejected       = errors.New("vkteams: api rejected the request")
	ErrIncompleteReply   = errors.New("vkteams: incomplete reply")
	ErrBadStatus         = errors.New("vkteams: http status")
	ErrLinkUnknown       = errors.New("vkteams: the link is unknown")
	ErrGuestsRefused     = errors.New("vkteams: guests refused")
)

// Reason codes for a refused join (Reason returns them): what the server
// should report for a room link that cannot be reached.
const (
	ReasonLinkUnknown   = "link_unknown"   // fb.do 1114: VK does not know the link
	ReasonGuestsRefused = "guests_refused" // fb.do 960: VK refuses guests
	ReasonVKError       = "vk_error"       // any other fb.do or rapi refusal
)

// API is the VK Teams guest API client: the rapi frontend (u.myteam.vmailru.net)
// and the VK Calls SDK's fb.do backend (calls.okcdn.ru). APIBase and FBBase
// default to the production endpoints; tests point them at a fake server.
type API struct {
	APIBase string
	FBBase  string
	HTTP    *http.Client
	// Now is the clock for request ids; nil is time.Now.
	Now func() time.Time
}

// NewAPI builds a client whose HTTP traffic leaves on network (netbind's
// "", "wifi", "cellular", "ethernet") and follows the outbound proxy and
// roots configured on the host.
func NewAPI(network string) *API {
	return &API{
		APIBase: apiBaseDefault,
		FBBase:  fbBaseDefault,
		HTTP: &http.Client{
			Timeout: requestTimeout,
			Transport: outbound.TuneHTTP(&http.Transport{
				DialContext:         netbind.DialerFor(network, 30*time.Second).DialContext,
				MaxIdleConns:        4,
				MaxIdleConnsPerHost: 4,
				IdleConnTimeout:     60 * time.Second,
			}),
		},
	}
}

func (a *API) client() *http.Client {
	if a.HTTP != nil {
		return a.HTTP
	}
	return &http.Client{Timeout: requestTimeout}
}

func (a *API) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *API) apiBase() string {
	if a.APIBase != "" {
		return a.APIBase
	}
	return apiBaseDefault
}

func (a *API) fbBase() string {
	if a.FBBase != "" {
		return a.FBBase
	}
	return fbBaseDefault
}

// reqID is the rapi request id: <random>-<unix seconds>.
func (a *API) reqID() string {
	return randomToken(4) + "-" + strconv.FormatInt(a.now().Unix(), 10)
}

// guestIdentity is the step 1 answer: the fresh guest and its Mail.ru ID
// token. Both are consumed by the flow and never returned to callers.
type guestIdentity struct {
	SN    string
	Token string
}

// Join is what a guest join returns: the signalling endpoint, the join
// token and the ICE servers the carrier connects with. It carries live
// credentials, so callers do not log it.
type Join struct {
	RoomURL        string
	ConversationID string
	ExternalUserID string
	Endpoint       string
	Token          string
	WTEndpoint     string
	DeviceIdx      int
	ClientType     string
	P2PForbidden   bool
	StunServer     json.RawMessage
	TurnServer     json.RawMessage
}

// CreateRoom creates a new VK Teams conversation as a guest and returns its
// canonical join link. No account, cookies or VK login are used: a guest
// identity may create a conversation with an invite link
// (vchat.startConversation with createJoinLink), and other guests can then
// join that link.
func (a *API) CreateRoom(ctx context.Context) (string, error) {
	guest, err := a.guestAuth(ctx, names.GuestName(), randomToken(8))
	if err != nil {
		return "", err
	}
	aimsID, err := a.startSession(ctx, guest)
	if err != nil {
		return "", err
	}
	okToken, err := a.callToken(ctx, aimsID)
	if err != nil {
		return "", err
	}
	sessionKey, _, err := a.anonymLogin(ctx, okToken, guest.SN)
	if err != nil {
		return "", err
	}
	form := url.Values{}
	form.Set("conversationId", uuidV4())
	form.Set("isVideo", "false")
	form.Set("protocolVersion", protocolVer)
	form.Set("createJoinLink", "true")
	var reply struct {
		JoinLink      string `json:"join_link"`
		JoinLinkCamel string `json:"joinLink"`
		Link          string `json:"link"`
		URL           string `json:"url"`
	}
	if err := a.fbPost(ctx, stageCreate, form, sessionKey, &reply); err != nil {
		return "", err
	}
	raw := firstNonEmpty(reply.JoinLink, reply.JoinLinkCamel, reply.Link, reply.URL)
	if raw == "" {
		return "", fmt.Errorf("%w: %s: no join link", ErrIncompleteReply, stageCreate)
	}
	canonical, err := NormalizeRoom(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %s: bad join link", ErrIncompleteReply, stageCreate)
	}
	return canonical, nil
}

// Join runs the guest authentication chain for the room link and joins the
// conversation as an anonymous guest. name is the display name; empty picks
// a random ordinary name.
func (a *API) Join(ctx context.Context, rawRoom, name string) (Join, error) {
	hash, canonical, err := ParseRoom(rawRoom)
	if err != nil {
		return Join{}, err
	}
	if name == "" {
		name = names.GuestName()
	}
	guest, err := a.guestAuth(ctx, name, hash)
	if err != nil {
		return Join{}, err
	}
	aimsID, err := a.startSession(ctx, guest)
	if err != nil {
		return Join{}, err
	}
	okToken, err := a.callToken(ctx, aimsID)
	if err != nil {
		return Join{}, err
	}
	// Step 4, the web client's link check. 40003 (ErrLinkInfoForbidden) is
	// the normal answer for a guest that is not the link's creator and says
	// nothing about the room; the join below tells whether the link exists.
	if _, lerr := a.linkInfo(ctx, aimsID, hash); lerr != nil && !errors.Is(lerr, ErrLinkInfoForbidden) {
		return Join{}, lerr
	}
	sessionKey, externalID, err := a.anonymLogin(ctx, okToken, guest.SN)
	if err != nil {
		return Join{}, err
	}
	reply, err := a.joinByLink(ctx, okToken, sessionKey, hash)
	if err != nil {
		return Join{}, err
	}
	if reply.Endpoint == "" {
		return Join{}, fmt.Errorf("%w: %s: no endpoint", ErrIncompleteReply, stageJoin)
	}
	return Join{
		RoomURL:        canonical,
		ConversationID: reply.ID,
		ExternalUserID: externalID,
		Endpoint:       reply.Endpoint,
		Token:          reply.Token,
		WTEndpoint:     reply.WTEndpoint,
		DeviceIdx:      intOf(reply.DeviceIdx),
		ClientType:     reply.ClientType,
		P2PForbidden:   reply.P2PForbid != nil && *reply.P2PForbid,
		StunServer:     reply.StunServer,
		TurnServer:     reply.TurnServer,
	}, nil
}

// rapiEnvelope is the rapi frontend's answer envelope: status.code 20000
// passes, anything else is a refusal named by the stage.
type rapiEnvelope struct {
	Status struct {
		Code   int    `json:"code"`
		Reason string `json:"reason"`
	} `json:"status"`
	Results json.RawMessage `json:"results"`
}

// guestAuth runs step 1: the fresh guest identity scoped to the link. The
// name and the scopes field are required (40000 without them); the scope
// value itself is not checked now, only later against link info.
func (a *API) guestAuth(ctx context.Context, name, hash string) (guestIdentity, error) {
	var guest guestIdentity
	body, err := json.Marshal(map[string]any{
		"reqId": a.reqID(),
		"params": map[string]any{
			"name":   name,
			"scopes": []string{"calls/" + hash},
		},
	})
	if err != nil {
		return guest, fmt.Errorf("vkteams: %s: %w", stageGuest, err)
	}
	env, err := a.rapiPost(ctx, stageGuest, body)
	if err != nil {
		return guest, err
	}
	if err := rapiStatus(env, stageGuest, map[int]error{codeNameNeeded: ErrNameRequired}); err != nil {
		return guest, err
	}
	var results struct {
		SN    string `json:"sn"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(env.Results, &results); err != nil || results.SN == "" || results.Token == "" {
		return guest, fmt.Errorf("%w: %s: no sn or token", ErrIncompleteReply, stageGuest)
	}
	return guestIdentity{SN: results.SN, Token: results.Token}, nil
}

// startSession runs step 2: the ICQ/BOS IM session that carries the aimsid.
// The form body is hand-rolled browser-exact: the server rejects a fully
// percent-encoded one with "Invalid events=" (spike quirk 3), so only a,
// userSn and subscriptions are encoded, the commas, quotes and braces of
// the other lists stay literal.
func (a *API) startSession(ctx context.Context, guest guestIdentity) (string, error) {
	form := strings.Join([]string{
		"ts=" + strconv.FormatInt(a.now().Unix(), 10),
		"a=" + url.QueryEscape(guest.Token),
		"userSn=" + url.QueryEscape(guest.SN),
		"k=" + akesDevID,
		"view=online",
		"clientName=" + clientNameVal,
		"language=" + languageVal,
		"deviceId=" + randomToken(16),
		"sessionTimeout=" + sessionTimeout,
		"assertCaps=" + assertCaps,
		"interestCaps=" + interestCaps,
		"subscriptions=" + url.QueryEscape(subscriptions),
		"events=" + events,
		"includePresenceFields=" + presence,
	}, "&")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		a.apiBase()+"/api/"+rapiVer+"/"+stageStart, strings.NewReader(form))
	if err != nil {
		return "", fmt.Errorf("vkteams: %s: %w", stageStart, err)
	}
	req.Header.Set("Content-Type", contentForm)
	body, err := a.readBody(req, stageStart)
	if err != nil {
		return "", err
	}
	var reply struct {
		Response struct {
			Data struct {
				AimSID string `json:"aimsid"`
			} `json:"data"`
		} `json:"response"`
	}
	if err := json.Unmarshal(body, &reply); err != nil || reply.Response.Data.AimSID == "" {
		return "", fmt.Errorf("%w: %s: no aimsid", ErrIncompleteReply, stageStart)
	}
	return reply.Response.Data.AimSID, nil
}

// callToken runs step 3: the okcalls token the fb.do calls spend as
// anonymToken.
func (a *API) callToken(ctx context.Context, aimsID string) (string, error) {
	body, err := json.Marshal(map[string]any{"reqId": a.reqID(), "aimsid": aimsID})
	if err != nil {
		return "", fmt.Errorf("vkteams: %s: %w", stageCallToken, err)
	}
	env, err := a.rapiPost(ctx, stageCallToken, body)
	if err != nil {
		return "", err
	}
	if err := rapiStatus(env, stageCallToken, nil); err != nil {
		return "", err
	}
	var results struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(env.Results, &results); err != nil || results.Token == "" {
		return "", fmt.Errorf("%w: %s: no token", ErrIncompleteReply, stageCallToken)
	}
	return results.Token, nil
}

// linkInfo runs step 4, the web client's link check. It answers by the
// guest's own scope: 40003 (ErrLinkInfoForbidden, non-fatal) for the hash
// its auth scope names, 40300 (ErrLinkForbidden) for any other hash. A
// gone room is not told here; the join is.
func (a *API) linkInfo(ctx context.Context, aimsID, hash string) (string, error) {
	body, err := json.Marshal(map[string]any{
		"reqId":  a.reqID(),
		"aimsid": aimsID,
		"params": map[string]any{"joinLink": hash},
	})
	if err != nil {
		return "", fmt.Errorf("vkteams: %s: %w", stageLinkInfo, err)
	}
	env, err := a.rapiPost(ctx, stageLinkInfo, body)
	if err != nil {
		return "", err
	}
	if err := rapiStatus(env, stageLinkInfo, map[int]error{
		codeLinkGone:   ErrLinkForbidden,
		codeInfoDenied: ErrLinkInfoForbidden,
	}); err != nil {
		return "", err
	}
	var results struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(env.Results, &results); err != nil {
		return "", fmt.Errorf("%w: %s: no id", ErrIncompleteReply, stageLinkInfo)
	}
	return results.ID, nil
}

// anonymLogin runs step 5: the SDK anonymous login on fb.do. It answers the
// name the guest shows as on the WS.
func (a *API) anonymLogin(ctx context.Context, okToken, sn string) (sessionKey, externalUserID string, err error) {
	sessionData, err := json.Marshal(map[string]any{
		"version":        3,
		"device_id":      uuidV4(),
		"client_version": 1.1,
		"client_type":    "SDK_JS",
		"auth_token":     okToken,
	})
	if err != nil {
		return "", "", fmt.Errorf("vkteams: %s: %w", stageLogin, err)
	}
	var reply struct {
		SessionKey     string `json:"session_key"`
		ExternalUserID string `json:"external_user_id"`
	}
	form := url.Values{}
	form.Set("session_data", string(sessionData))
	if err := a.fbPost(ctx, stageLogin, form, "", &reply); err != nil {
		return "", "", err
	}
	if reply.SessionKey == "" {
		return "", "", fmt.Errorf("%w: %s: no session_key", ErrIncompleteReply, stageLogin)
	}
	if reply.ExternalUserID == "" {
		reply.ExternalUserID = sn // the reply names the guest; the sn is that identity
	}
	return reply.SessionKey, reply.ExternalUserID, nil
}

// joinReply is the step 6 answer: the same shape the VK Calls SDK returns
// for the VK_TEAMS client profile.
type joinReply struct {
	Endpoint   string          `json:"endpoint"`
	WTEndpoint string          `json:"wt_endpoint"`
	Token      string          `json:"token"`
	ID         string          `json:"id"`
	DeviceIdx  any             `json:"device_idx"`
	ClientType string          `json:"client_type"`
	P2PForbid  *bool           `json:"p2p_forbidden"`
	StunServer json.RawMessage `json:"stun_server"`
	TurnServer json.RawMessage `json:"turn_server"`
}

// joinByLink runs step 6: the join that mints the signalling endpoint and
// its token.
func (a *API) joinByLink(ctx context.Context, okToken, sessionKey, hash string) (joinReply, error) {
	var join joinReply
	form := url.Values{}
	form.Set("joinLink", hash)
	form.Set("isVideo", "false")
	form.Set("protocolVersion", protocolVer)
	form.Set("capabilities", capabilities)
	form.Set("anonymToken", okToken)
	if err := a.fbPost(ctx, stageJoin, form, sessionKey, &join); err != nil {
		return join, err
	}
	return join, nil
}

// rapiPost sends one rapi request with its JSON body and returns the
// envelope; the caller judges the status code at its own stage.
func (a *API) rapiPost(ctx context.Context, path string, payload []byte) (rapiEnvelope, error) {
	var env rapiEnvelope
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		a.apiBase()+"/api/"+rapiVer+"/"+path, bytes.NewReader(payload))
	if err != nil {
		return env, fmt.Errorf("vkteams: %s: %w", path, err)
	}
	req.Header.Set("Content-Type", contentJSON)
	body, err := a.readBody(req, path)
	if err != nil {
		return env, err
	}
	if err := json.Unmarshal(body, &env); err != nil {
		return env, fmt.Errorf("%w: %s: invalid json", ErrIncompleteReply, path)
	}
	return env, nil
}

// fbPost posts one form-encoded fb.do method (with the guest's session_key
// when there is one) and decodes the JSON answer.
func (a *API) fbPost(ctx context.Context, method string, form url.Values, sessionKey string, out any) error {
	form.Set("method", method)
	form.Set("format", "JSON")
	form.Set("application_key", fbAppKey)
	if sessionKey != "" {
		form.Set("session_key", sessionKey)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		a.fbBase()+"/fb.do", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("vkteams: %s: %w", method, err)
	}
	req.Header.Set("Content-Type", contentForm)
	body, err := a.readBody(req, method)
	if err != nil {
		return err
	}
	// An fb.do error answers HTTP 200 with error_code (error_msg is never
	// read: the service writes it, and it may echo a request field).
	var fbErr struct {
		Code int `json:"error_code"`
	}
	if json.Unmarshal(body, &fbErr) == nil && fbErr.Code != 0 {
		return fbRefusal(method, fbErr.Code)
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: %s: invalid json", ErrIncompleteReply, method)
	}
	return nil
}

// readBody sends the request and bounds the answer. An unexpected status
// names the call and the number only; the answer is never quoted, since a
// body can carry a token.
func (a *API) readBody(req *http.Request, stage string) ([]byte, error) {
	resp, err := a.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("vkteams: %s: %w", stage, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, requestLimit))
	if err != nil {
		return nil, fmt.Errorf("vkteams: %s: %w", stage, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %s answered %d", ErrBadStatus, stage, resp.StatusCode)
	}
	return body, nil
}

// refusalError is a join VK refused: at a rapi step (its status code) or at
// fb.do (its error_code). It names the step, the code and, from a rapi
// status, the service's reason phrase when that is plain words; never a
// body, a link or a token.
type refusalError struct {
	sentinel error
	stage    string
	code     int
	note     string
	fb       bool
}

func (e *refusalError) Error() string {
	if e.fb {
		return fmt.Sprintf("%v: %s answered fb.do error %d", e.sentinel, e.stage, e.code)
	}
	return strings.TrimSpace(fmt.Sprintf("%v: %s answered %d %s", e.sentinel, e.stage, e.code, e.note))
}

func (e *refusalError) Unwrap() error { return e.sentinel }

// Reason is the bounded code reported for the refusal.
func (e *refusalError) Reason() string {
	switch {
	case e.fb && e.code == codeLinkUnknown:
		return ReasonLinkUnknown
	case e.fb && e.code == codeGuestsRefused:
		return ReasonGuestsRefused
	default:
		return ReasonVKError
	}
}

// Reason returns the bounded reason code for a refusal (link_unknown,
// guests_refused or vk_error), or "" for a network failure, timeout or an
// answer that could not be read.
func Reason(err error) string {
	var re *refusalError
	if errors.As(err, &re) {
		return re.Reason()
	}
	return ""
}

// fbRefusal is the refusal an fb.do error_code makes.
func fbRefusal(method string, code int) *refusalError {
	sentinel := ErrAPIRejected
	switch code {
	case codeLinkUnknown:
		sentinel = ErrLinkUnknown
	case codeGuestsRefused:
		sentinel = ErrGuestsRefused
	}
	return &refusalError{sentinel: sentinel, stage: method, code: code, fb: true}
}

// rapiStatus judges a rapi envelope's status code: 20000 passes, a mapped
// code returns its sentinel, anything else is a generic rejection.
func rapiStatus(env rapiEnvelope, stage string, mapped map[int]error) error {
	if env.Status.Code == statusOK {
		return nil
	}
	sentinel, ok := mapped[env.Status.Code]
	if !ok {
		sentinel = ErrAPIRejected
	}
	return &refusalError{sentinel: sentinel, stage: stage, code: env.Status.Code, note: plainReason(env.Status.Reason)}
}

// plainReason is the service's reason phrase when it is plain words,
// bounded; anything else (digits, punctuation, a quoted field) is dropped,
// since a phrase that echoes a request field could carry a link.
func plainReason(s string) string {
	if len(s) > reasonLimit {
		return ""
	}
	for _, r := range s {
		if r != ' ' && (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return ""
		}
	}
	return s
}

func intOf(v any) int {
	switch t := v.(type) {
	case float64:
		return int(t)
	case string:
		n, _ := strconv.Atoi(t)
		return n
	}
	return 0
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
