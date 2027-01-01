// Package vkteams carries tunnel traffic over VK Teams (Myteam) video calls.
//
// A room is a VK Teams call invite: https://calls.myteam.mail.ru/join/<hash>.
// Both ends join it as guests; no VK, Mail.ru or VK Teams account is needed.
// The guest chain, the room link forms and the fb.do error codes live in
// api.go and room.go; they are adapted from olcRTC (Apache-2.0), see
// NOTICE.md.
//
// The carrier itself (carrier.go) implements OpenFlux's transport.Transport:
// the guest join yields the signalling endpoint and ICE servers, the ported
// VK Calls engine (internal/engine/vkcalls) connects to the call's SFU over
// WebRTC, and the ported VP8/KCP channel (internal/transport/vp8channel)
// carries the byte stream inside the published and received video tracks.
package vkteams

// Type is the carrier's name in client.json, share links and the registry.
const Type = "vkteams"
