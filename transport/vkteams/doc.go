// Package vkteams carries tunnel traffic over VK Teams (Myteam) video calls.
//
// A room is a VK Teams call invite: https://calls.myteam.mail.ru/join/<hash>.
// Both ends join it as guests; no VK, Mail.ru or VK Teams account is needed.
// The guest chain, the room link forms and the fb.do error codes live in
// api.go and room.go; they are adapted from olcRTC (Apache-2.0), see
// NOTICE.md.
//
// This package currently holds the API stage only: creating rooms
// (CreateRoom) and the room link handling, used by `reflux vkteams create`
// and the client's document list. The carrier itself (signalling, WebRTC
// media track, VP8 lane) lands in a later stage; registry.New answers
// ErrCarrierNotReady for the type until then.
package vkteams

import "errors"

// Type is the carrier's name in client.json, share links and the registry.
const Type = "vkteams"

// ErrCarrierNotReady is returned by the registry until the carrier is wired:
// rooms exist and can be stored for a client, but a node cannot run the
// carrier yet.
var ErrCarrierNotReady = errors.New("vkteams: carrier is not available in this build yet (room API only)")
