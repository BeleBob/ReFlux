# Attribution: olcRTC (Apache-2.0)

The code in this package is adapted from **olcRTC**, the transport engine of
Ghostlane:

- repository: https://github.com/ghostlane-project/olcrtc
- branch: `proofkit`
- commit: `cf51dfab67eaeb9a43b960be043fc1b7f9d87a48` (v0.23.0, 2026-12-31)
- licence: Apache License 2.0 — a copy is in [`third_party/olcrtc/LICENSE`](../../third_party/olcrtc/LICENSE),
  and the upstream `NOTICE` is reproduced verbatim in [`third_party/olcrtc/NOTICE`](../../third_party/olcrtc/NOTICE)
- the wire protocol was captured and documented by the olcRTC team in
  `docs/spikes/vkteams/README.md` (2026-12-13 spike)

Apache-2.0 is compatible with this project's GPL-3.0 licence; the original
copyright notices and the upstream `NOTICE` are kept, and the changes made here
are listed below.

## Ported or adapted

- `internal/auth/vkteams/vkteams.go` → `transport/vkteams/api.go`,
  `transport/vkteams/room.go`: the guest authentication chain (rapi
  `auth/guest`, `wim/aim/startSession`, `rapi/okcalls/getAuthToken`,
  `rapi/okcalls/callLinkInfo`, fb.do `auth.anonymLogin`,
  `vchat.joinConversationByLink`), the room link forms and their canonical
  join form, the fb.do error mapping (1114 `link_unknown`, 960
  `guests_refused`) and the request-id/device-id helpers.
  Changes: exported API (`ParseRoom`, `NormalizeRoom`, `API`, `CreateRoom`,
  `Join`, `Reason`), HTTP client built on ReFlux's `outbound.TuneHTTP` and
  `netbind` instead of olcRTC's `protect`, no engine credentials in this
  stage, room creation added (`vchat.startConversation` with
  `createJoinLink`).

Planned to be adapted in the carrier stage (not in this package yet, listed
here so the attribution stays complete when they land):

- `internal/engine/vkcalls/*`, `internal/engine/{pion,iceservers,dtls,reconnect,video}*.go`
- `internal/transport/vp8channel/*`

## Not taken from olcRTC

ReFlux keeps its own transport interface, session, batching, encryption
(AES-256-GCM), framing and tests; olcRTC's OLC2 crypto, smux, SOCKS5 listener,
`protect` and configuration/failover code are not used. Neither is olcRTC's
guest name dictionary: `names.go` draws from ReFlux's own list of ordinary
Russian first names.
