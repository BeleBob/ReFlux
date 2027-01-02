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

- `internal/engine/vkcalls/*`
  → `transport/vkteams/internal/engine/vkcalls/...`: the VK Calls signalling client
  (ws2 commands, SDP/ICE exchange, producer negotiation and renegotiation,
  participant/registry places, allocation and layout commands, stall watch,
  signalling-only guest recruit to flip a fresh room to SERVER topology),
  the pion peer connection engine (offer view, media engine, publish and
  subscribe, reconnect supervisor) and its tests' small pieces.
  Changes: DTLS ClientHello mimicry (`dtls.go`), `net.ice_local_ip` and
  `net.ice_udp_ports` (`icelocal.go`, `iceports.go`) are not ported; the
  engine takes the netbind network name instead of olcRTC's resolver (see
  `internal/olcrtc/protect` below); `engine.NewPionSettings` installs the
  protected net and the candidate settings directly; `vp8channel.New` takes
  an already-opened engine session (ReFlux opens it from the guest join) and
  the carrier forgets the offline pieces with a write deadline on the hangup.

- `internal/engine/{engine,pion,iceservers,reconnect,video,shared,interceptors,relaylog}.go`
  → `internal/olcrtc/engine/...`: the engine base shared by the carriers
  ported from olcRTC (the same files serve the vkteams engine and any later
  carrier). Moved unchanged from `transport/vkteams/internal/engine` in the
  refactor that made the base reusable.
- `internal/transport/vp8channel/*`, `internal/transport/common/{session,lifecycle,track,red,binding,common,ratelimit}.go`,
  `internal/transport/{transport,traffic,peer_lifecycle}.go`
  → `transport/vkteams/internal/transport/...`: the VP8/KCP media channel
  (epoch header and binding token, KCP data and control planes, batching,
  pacing and frame caps, RTP reader/writer with RED unwrapping, reorder and
  vp8 frame assembly, outbound queues, publish limiter) and the parts of
  `common` and `transport` it uses. VP9 dressing (`carrier.go`) is kept with
  the code it lives in. Changes: the transport contracts are trimmed to what
  the media layer uses; single-peer epoch handling is symmetric for ReFlux's
  two equal endpoints (no upper-layer crypto handshake calls `ConfirmPeer`:
  the first well-formed frame latches the peer epoch, a frame from a new
  epoch after the restart grace restarts the planes and follows it; broadcast
  control frames are accepted until the peer epoch is latched). Tests from
  olcRTC are adapted for the wire, batching, RTP assembly, pacing and KCP
  corruption cases, plus ReFlux tests for the symmetric latch and the
  in-memory two-peer path.
- `internal/protect` is **not** copied: the ported code's socket calls go to
  ReFlux's own `internal/olcrtc/protect` and `internal/olcrtc/logger`
  (written here), which wrap `netbind` (process and per-network socket
  binding, tunnel interface filter), `outbound` (proxy and extra roots) and
  `utils` logging. `internal/hostprofile`, `internal/runtime` and
  `internal/roomhint` are small ReFlux stubs (default buffer profile, no ICE
  hint in room links).

## Not taken from olcRTC

ReFlux keeps its own transport interface, session, batching, encryption
(AES-256-GCM), framing and tests; olcRTC's OLC2 crypto, smux, SOCKS5 listener,
`protect` (Android VpnService protector, resolver ring, route probe), client
and server layers, tunnel/handshake/control streams, host profiles, DTLS
mimicry and configuration/failover code are not used. Neither is olcRTC's
guest name dictionary: `names.go` draws from ReFlux's own list of ordinary
Russian first names (`internal/olcrtc/names`).
