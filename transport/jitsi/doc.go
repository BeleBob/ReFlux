// Package jitsi carries tunnel traffic over a Jitsi Meet room's data channel.
//
// A room needs no account: both ends join the instance as guests by the room
// link https://<host>/<room>, Jicofo introduces them and the Jitsi
// Videobridge relays bytes between their endpoints as EndpointMessage
// payloads (the engine's OLR1 framing). The carrier is a port of olcRTC's
// jitsi engine and datachannel semantics (see NOTICE.md): the engine lives
// in internal/engine, the room link rules in room.go, the probe in probe.go.
//
// One room serves one exit node and one client. Public instances carry about
// 5 Mbit/s per room, so the carrier is a standby carrier next to Telemost
// and cups.online (priority 50, see cmd/reflux/jitsi.go). Like Telemost and
// vkteams it runs over WebRTC UDP and does not work under --inbound=tun.
package jitsi

// Type is the carrier's name in client.json, share links and the registry.
const Type = "jitsi"
