# Attribution: olcRTC (Apache-2.0), j (ZARAZAEX ANY DO License)

The code in this package is adapted from **olcRTC**, the transport engine of
Ghostlane:

- repository: https://github.com/ghostlane-project/olcrtc
- branch: `proofkit`
- commit: `cf51dfab67eaeb9a43b960be043fc1b7f9d87a48` (v0.23.0, 2026-12-31)
- licence: Apache License 2.0 — a copy is in [`third_party/olcrtc/LICENSE`](../../third_party/olcrtc/LICENSE),
  and the upstream `NOTICE` is reproduced verbatim in [`third_party/olcrtc/NOTICE`](../../third_party/olcrtc/NOTICE)

Apache-2.0 is compatible with this project's GPL-3.0 licence; the original
copyright notices and the upstream `NOTICE` are kept, and the changes made here
are listed below.

The engine uses the XMPP/Jingle/Colibri client **`github.com/zarazaex69/j`
v0.0.1** (the library olcRTC itself depends on; see
[`third_party/zarazaex-j/LICENSE`](../../third_party/zarazaex-j/LICENSE):
the ZARAZAEX ANY DO License grants use, modification and relicensing without
attribution). It pulls in **`github.com/coder/websocket` v1.8.14** as an
indirect dependency (ISC licence, [`third_party/coder-websocket/LICENSE.txt`](../../third_party/coder-websocket/LICENSE.txt)).
Both are compatible with GPL-3.0. The `j` import is kept inside
`transport/jitsi/internal/engine` only.

## Ported or adapted

- `internal/engine/jitsi/*` → `transport/jitsi/internal/engine/*` (+ its
  `testdata/ktalk_frames.json` and tests): the Jitsi engine — XMPP MUC join,
  Jingle session setup, the colibri-ws and SCTP bridges for the JVB data
  channel (OLR1 EndpointMessage framing), config.js discovery with the
  docker-jitsi-meet fallback, rtcp/rtp keepalives, turnhosts (`turns:443`
  rotation), the per-leg relay window, epochs, presence watch, OLR2
  sequencing (Kontur Talk), credential refresh and log withholding.
  Changes: `protect.Lookup` and `engine.PionSession` are replaced by ReFlux's
  netbind network name (`engine.Config.Network`): the library's HTTP client
  is built on `outbound.TuneHTTP` and `netbind.DialerFor` (as in
  `transport/vkteams/api.go`), and the pion setting engine calls
  `engine.NewPionSettings` with `Network` (ReFlux's `internal/olcrtc/engine`
  has no resolver/DTLS-profile fields); `internal/testhooks` is ReFlux's
  release stub (`internal/olcrtc/testhooks`, no environment hooks); the
  `auth/ktalk` constants the tests used are local test constants (the Kontur
  Talk provider is not ported yet). The `xtaci/smux`-driven six-pull test is
  driven by a small in-test windowed multiplexer (`testmux_test.go`) instead,
  since ReFlux does not depend on smux.
- `internal/relaywin/*` → `internal/olcrtc/relaywin/*` (+ tests): the
  end-to-end relay window shared with other carriers ported from olcRTC.
- `internal/transport/datachannel/transport.go` (217 lines) is **not** ported
  as a package: ReFlux's own Session and batching sit above the carrier. Its
  semantics live in `carrier.go`: `MaxFrame` = 12 KiB (its `MaxPayloadSize`,
  the raw frame under the bridge's base64-encoded 16 KiB EndpointMessage),
  `PreferredBatchBytes` = 12 KiB, and the 5 ms `WriteInterval` between small
  frames (enforced in `paceSmall`), which keeps a burst of new connections
  from overflowing the bridge's 50-message queue.
- The carrier itself (`carrier.go`, `room.go`, `probe.go`, `quiet.go`,
  `doc.go`) is new ReFlux code, modelled on `transport/vkteams/carrier.go`.
  `quiet.go` filters the `j` library's room-name log lines out of the
  standard logger (a room URL is the channel's KDF context).
- `internal/auth/jitsi` is not ported: a room link needs no HTTP call, the
  parse/normalise rules live in `room.go` (the same rule as
  `provision/transports.go`).

## Not taken from olcRTC

ReFlux keeps its own transport interface, session, batching, encryption
(AES-256-GCM), framing and tests; olcRTC's OLC2 crypto, smux, SOCKS5 listener,
protect (Android VpnService protector, resolver ring, route probe), cipher
client and server layers, tunnel/handshake/control streams, configuration and
failover code are not used. Neither is olcRTC's guest name dictionary:
`names` draws from ReFlux's own list (`internal/olcrtc/names`).
