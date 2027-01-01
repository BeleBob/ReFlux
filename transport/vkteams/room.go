package vkteams

import (
	"errors"
	"net/url"
	"strings"
)

// Room link shapes VK Teams hands out: the calls.myteam.mail.ru/join/<hash>
// invite, the web client page link with its call_id query
// (myteam.mail.ru/webim/vkcalls.html?saas=1&call_id=<hash> or without saas),
// and the bare hash.
const (
	JoinHost   = "calls.myteam.mail.ru"
	WebHost    = "myteam.mail.ru"
	webPath    = "/webim/vkcalls.html"
	joinPrefix = "https://" + JoinHost + "/join/"
)

var (
	ErrRoomURLRequired = errors.New("vkteams: room url required")
	ErrRoomRef         = errors.New("vkteams: room link is not a vkteams calls link")
)

// ParseRoom accepts the three link shapes the service hands out and returns
// the room hash and the canonical join link
// (https://calls.myteam.mail.ru/join/<hash>). Both ends of a tunnel derive
// the carrier's binding token from the canonical string, so it is always
// this form that goes into node.conf, client.json and the apps.
//
// No error quotes the input: a malformed room link is still a credential.
func ParseRoom(raw string) (hash, canonical string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", ErrRoomURLRequired
	}
	if !strings.ContainsAny(raw, "/:.") {
		if !validHash(raw) {
			return "", "", ErrRoomRef
		}
		return raw, joinPrefix + raw, nil
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "", ErrRoomRef
	}
	if u.Scheme != "https" || u.User != nil || u.Port() != "" {
		return "", "", ErrRoomRef
	}
	switch u.Host {
	case JoinHost:
		return parseJoinPath(u)
	case WebHost:
		return parseWebQuery(u)
	default:
		return "", "", ErrRoomRef
	}
}

// NormalizeRoom returns the canonical join link for any accepted room link
// shape (or a bare hash).
func NormalizeRoom(raw string) (string, error) {
	_, canonical, err := ParseRoom(raw)
	return canonical, err
}

// parseJoinPath reads the /join/<hash> invite: no query, no fragment, one
// hash segment.
func parseJoinPath(u *url.URL) (string, string, error) {
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] != "join" || !validHash(parts[1]) || u.RawQuery != "" || u.Fragment != "" {
		return "", "", ErrRoomRef
	}
	return parts[1], joinPrefix + parts[1], nil
}

// parseWebQuery reads the web client page link: the call_id query names the
// room, the saas=1 form included.
func parseWebQuery(u *url.URL) (string, string, error) {
	if u.Path != webPath || u.Fragment != "" {
		return "", "", ErrRoomRef
	}
	hash := u.Query().Get("call_id")
	if !validHash(hash) {
		return "", "", ErrRoomRef
	}
	return hash, joinPrefix + hash, nil
}

// validHash says whether s is a room hash: 6-128 url-safe characters (the
// hashes the service hands out are 56).
func validHash(s string) bool {
	if len(s) < 6 || len(s) > 128 {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}
