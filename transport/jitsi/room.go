package jitsi

import (
	"errors"
	"net"
	"net/url"
	"strings"
)

var (
	// ErrRoomURLRequired is a room link that is empty.
	ErrRoomURLRequired = errors.New("jitsi: room url required")
	// ErrRoomLink is anything that is not a Jitsi room link
	// (https://<host>/<room>). It never quotes the input.
	ErrRoomLink = errors.New("jitsi: room link must be https://<host>/<room>")
)

// The room and host shapes the carrier accepts, after normalisation:
//
//	host: DNS labels, at least two, lower case, no port, no IP literal
//	room: 6-128 lower-case letters, digits, '-' and '_', starting with a
//	      letter or digit
//
// The same rule is the canonical form stored in client.json, node.conf and
// the app's link; provision/transports.go checks a link by normalising it
// with NormalizeRoom, so there is one rule, not two.
const (
	roomMinLen = 6
	roomMaxLen = 128
	hostMaxLen = 253
)

// ParseRoom accepts a room link in any case and with a trailing slash, and
// returns the host, the room and the canonical link
// (https://<host>/<room>, both lower case). Its errors never quote input.
func ParseRoom(raw string) (host, room, canonical string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", ErrRoomURLRequired
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Port() != "" || u.RawQuery != "" || u.Fragment != "" || u.Opaque != "" {
		return "", "", "", ErrRoomLink
	}
	host = strings.ToLower(u.Hostname())
	if host == "" || !validHost(host) {
		return "", "", "", ErrRoomLink
	}
	path := strings.TrimRight(u.Path, "/")
	if !strings.HasPrefix(path, "/") {
		return "", "", "", ErrRoomLink
	}
	room = strings.ToLower(strings.TrimPrefix(path, "/"))
	if !validRoom(room) || strings.Contains(room, "/") {
		return "", "", "", ErrRoomLink
	}
	return host, room, "https://" + host + "/" + room, nil
}

// NormalizeRoom returns the canonical room link for raw. A link that is not
// already canonical (upper case, a trailing slash) normalises to a different
// string; callers that store links compare it with the input.
func NormalizeRoom(raw string) (string, error) {
	_, _, canonical, err := ParseRoom(raw)
	return canonical, err
}

// validHost says whether s is a lower-case DNS name with at least two
// labels and no IPv4 literal.
func validHost(s string) bool {
	if s == "" || len(s) > hostMaxLen || strings.Contains(s, ":") || net.ParseIP(s) != nil {
		return false
	}
	labels := strings.Split(s, ".")
	if len(labels) < 2 {
		return false
	}
	for _, l := range labels {
		if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
			return false
		}
		for i := 0; i < len(l); i++ {
			c := l[i]
			if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' {
				continue
			}
			return false
		}
	}
	if labels[len(labels)-1] == "" {
		return false
	}
	return true
}

// validRoom says whether s is a lower-case room name: 6 to 128 characters,
// letters, digits, '-' and '_', starting with a letter or a digit.
func validRoom(s string) bool {
	if len(s) < roomMinLen || len(s) > roomMaxLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		case (c == '-' || c == '_') && i > 0:
		default:
			return false
		}
	}
	return true
}
