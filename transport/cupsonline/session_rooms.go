package cupsonline

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// Since November 2026 cups.online lets only the session that created a room
// into it: anyone else gets 403 "Отсутствуют права доступа на эту страницу".
// The creator's sessionid cookie still works from any address, and with it
// every visit is the same participant. So a room list in the third format
// carries that cookie, and both ends enter the rooms as the creator:
//
//	{"v":3,"rooms":[...],"sid":"<sessionid>","until":<unix seconds>}
//
// until is when the cookie expires (cups.online gives it 14 days and does
// not extend it); whoever manages the rooms replaces the list before then.
// A v3 list always stripes. Builds older than this format fail to parse it
// instead of joining rooms they cannot enter.
//
// Being one participant, the two ends cannot tell their messages apart by
// the sender's user uuid any more, and each hears its own messages echoed.
// On this wire every message's data starts with a 4-byte sender tag (see
// newSenderTag), and a message carrying one's own tag is dropped.
//
// The fourth format put four payload bytes into the top half of each cursor
// number with the low 16 bits clear, for the ±10 000 the server moved a
// cursor by from 2026-12-01. It is dead since 2026-12-08: cups.online now
// keeps every coordinate exact, limits each to 65535 and allows at most 128
// cursors in one change_cursors call; a call with a coordinate over 65535
// or a 129th cursor is answered "ok" and the room is deleted (404 a moment
// later). A v4 wire's first call carried coordinates far above 65535, so it
// burned its rooms and nothing got through.
//
// The fifth format is the wire of those limits: a coordinate is two exact
// bytes (0..65535), 128 cursors make a 512-byte call, and the server keeps
// them exact and in order (see cursorPacking). The rest is v3: the same
// rooms, session, sender tag and framing. Builds from before it fail to
// parse the list rather than join rooms and burn them. Lists of v3 and v4
// are still parsed so the phone can tell they must be replaced.

const sessionRoomsVersion = 5

// sessionLifetime is how long a sessionid lives when its cookie does not
// say (measured 2026-11-08: Max-Age 1209600).
const sessionLifetime = 14 * 24 * time.Hour

type sessionRoomList struct {
	V     int      `json:"v"`
	Rooms []string `json:"rooms"`
	SID   string   `json:"sid"`
	Until int64    `json:"until"`
}

// roomList is a parsed --url: the rooms, whether they are striped and, for
// a session list, the session to enter them with.
type roomList struct {
	ids     []string
	striped bool
	sid     string
	until   time.Time
	// packing is how the payload rides in the cursor integers: the old
	// wire's six exact bytes, or the two exact bytes of a v5 room.
	packing cursorPacking
	// version is the packed list's format: 5 current, 3 and 4 old session
	// lists (whose wire is over the server's cursor limits), 0 a plain list
	// without a session.
	version int
}

// PackRoomList packs rooms entered with session sid into the current
// session list.
func PackRoomList(ids []string, sid string, until time.Time) string {
	return packSessionRooms(ids, sid, until)
}

// packSessionRooms packs a session list in the current format.
func packSessionRooms(ids []string, sid string, until time.Time) string {
	raw, _ := json.Marshal(sessionRoomList{V: sessionRoomsVersion, Rooms: ids, SID: sid, Until: until.Unix()})
	return base64.RawURLEncoding.EncodeToString(raw)
}

// unpackRoomList reads a packed list of any format.
func unpackRoomList(s string) (roomList, error) {
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return roomList{}, err
	}
	var v struct {
		V int `json:"v"`
	}
	// Session lists v3 and later; an older build refuses a format it does
	// not know instead of joining rooms it cannot work in.
	if len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &v) == nil && v.V >= 3 && v.V <= sessionRoomsVersion {
		var l sessionRoomList
		if err := json.Unmarshal(raw, &l); err != nil {
			return roomList{}, err
		}
		if len(l.Rooms) == 0 || l.SID == "" {
			return roomList{}, errors.New("room list: no rooms or no session")
		}
		// Every session list is a striped wire; from v5 a coordinate is
		// two exact bytes. The transport refuses old session lists (see
		// NewCupsonlineTransport), and ParseRoomList reports their version.
		return roomList{ids: l.Rooms, striped: true, sid: l.SID, until: time.Unix(l.Until, 0),
			packing: exactPacking, version: l.V}, nil
	}
	ids, striped, err := transport.UnpackRooms(s)
	if err != nil {
		return roomList{}, err
	}
	packing := legacyPacking
	if striped {
		packing = exactPacking
	}
	return roomList{ids: ids, striped: striped, packing: packing}, nil
}

// RoomList describes a packed room list for whoever manages the rooms.
type RoomList struct {
	Rooms int
	// Until is when the rooms' session expires; zero for a list without one,
	// which cups.online no longer lets anyone but the creator into.
	Until time.Time
	// Version of the packed list: 5 is the current wire (two exact bytes a
	// coordinate), 4 and 3 are old session lists whose calls exceed the
	// server's cursor limits and whose rooms must be replaced, 0 a plain
	// list without a session.
	Version int
}

// ParseRoomList reads a packed room list of any format.
func ParseRoomList(list string) (RoomList, error) {
	l, err := unpackRoomList(list)
	if err != nil {
		return RoomList{}, err
	}
	return RoomList{Rooms: len(l.ids), Until: l.until, Version: l.version}, nil
}

// roomHTTPTimeout bounds one room page or subscription-token request: a
// room that does not answer in this time is retried later instead of
// holding the start for long.
const roomHTTPTimeout = 8 * time.Second

// newHTTPSession is a fresh cookie session for the room pages.
func newHTTPSession() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{
		Jar:     jar,
		Timeout: roomHTTPTimeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		},
	}
}

// sessionFor is a session that enters rooms under baseURL as the holder of
// sid; with no sid, a fresh one.
func sessionFor(baseURL, sid string) *http.Client {
	c := newHTTPSession()
	if sid != "" {
		c.Jar.SetCookies(mustParseURL(baseURL), []*http.Cookie{{Name: "sessionid", Value: sid, Path: "/"}})
	}
	return c
}

// sessionOf is the sessionid a room was entered with and when it expires.
func sessionOf(a *cupsAuth, baseURL string) (sid string, until time.Time) {
	for _, c := range a.httpClient.Jar.Cookies(mustParseURL(baseURL)) {
		if c.Name == "sessionid" {
			sid = c.Value
		}
	}
	until = a.sessionUntil
	if until.IsZero() {
		until = time.Now().Add(sessionLifetime)
	}
	return sid, until
}

// noAccess reports the page cups.online answers a room's visitors other
// than its creator with.
func noAccess(status int, body []byte) bool {
	return status == http.StatusForbidden && bytes.Contains(body, []byte("Отсутствуют права доступа"))
}

// senderTagLen is the size of the sender tag on the session wire (v3 and
// later).
const senderTagLen = 4

// newSenderTag is a random tag whose top bit says the role, so a client's
// tag never equals its exit's.
func newSenderTag(isClient bool) []byte {
	tag := make([]byte, senderTagLen)
	rand.Read(tag)
	v := binary.BigEndian.Uint32(tag) &^ (1 << 31)
	if isClient {
		v |= 1 << 31
	}
	binary.BigEndian.PutUint32(tag, v)
	return tag
}
