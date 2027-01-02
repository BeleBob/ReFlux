// Package mobile exposes the OpenFlux packet transport to Android through
// gomobile. Android owns the TUN file descriptor; this package only transports
// complete IPv4 packets through the configured Yandex document.
package mobile

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
	"github.com/p1neappleXpress/OpenFlux/transport/registry"
	"github.com/p1neappleXpress/OpenFlux/utils"
)

var client = packetClient{}

// debugLevel is what Start/StartSession/StartExit/StartProxy set the core's
// logger to on their next connect. Defaults to utils.LevelDebug, the fixed
// level every embedding app got before SetDebugLevel existed.
var debugLevel atomic.Int32

func init() {
	debugLevel.Store(int32(utils.LevelDebug))
}

// SetDebugLevel sets the level Start/StartSession/StartExit/StartProxy put
// the core's logger at on their next connect: 0 off, 1 packet movement
// (-d), 2 operational logs including session/crypto/KDF context (-dd), 3
// packet and frame hexdumps (-ddd). Matches the CLI's --debug=N; call
// before connecting, it only takes effect on the next Start*.
func SetDebugLevel(n int) {
	debugLevel.Store(int32(n))
}

type packetClient struct {
	mu        sync.Mutex
	running   bool
	transport transport.Transport
	// tunnelProxy is the loopback SOCKS5 proxy over the Session tunnel
	// (TunnelProxyAddr), created on first use and closed by Stop.
	tunnelProxy *tunnelProxy
	// gen counts starts and stops: a start that Stop overtook while it
	// was in Start stops its own transport.
	gen     uint64
	packets [][]byte
	logs    []logLine
	// arrived is signalled when a packet is queued, for ReadTimeout.
	arrived chan struct{}
}

// lowMemory selects the phone resource profile for the carriers of the
// next start (see SetLowMemory).
var lowMemory atomic.Bool

// SetLowMemory picks the resource profile for the next Start*: on, the
// carriers use small queues and buffers (Volga's slim profile) - what an
// iOS Network Extension (50 MB for the whole process) needs. The wire
// format is the same either way.
func SetLowMemory(on bool) {
	lowMemory.Store(on)
}

// keptLogs is how many pending log lines the app may read (ReadLogs);
// older ones are dropped. The list is cut back to it only once it has
// doubled, so a line costs O(1): cutting on every line past keptLogs copied
// the whole list each time, under the lock the packets to the device take,
// and with packet logs on (hundreds of lines a second) that held them up.
const keptLogs = 500

// logLine is a pending log line with the time it was written: the app
// reads the lines in batches - not at all while its service is stopped -
// and stamping them when read put a stop at the time of the next start.
type logLine struct {
	at   time.Time
	text string
}

func appendLog(message string) {
	now := time.Now()
	client.mu.Lock()
	defer client.mu.Unlock()
	client.logs = append(client.logs, logLine{now, message})
	if len(client.logs) > 2*keptLogs {
		client.logs = append([]logLine(nil), client.logs[len(client.logs)-keptLogs:]...)
	}
}

// takeLogs returns and clears the newest keptLogs pending lines.
func takeLogs() []logLine {
	client.mu.Lock()
	defer client.mu.Unlock()
	lines := client.logs
	if len(lines) > keptLogs {
		lines = lines[len(lines)-keptLogs:]
	}
	client.logs = nil
	return lines
}

// Start connects the packet transport in classic single-transport mode.
// transportType is "yandex" (default when empty), "vyandex", "boards",
// "mailru", "cupsonline" or "oneme". documentURL is required for all but
// "oneme", which instead needs maxToken (and optionally maxUid). codec is
// "batched" (default, zstd+coalescing, matches the CLI's --codec=batched) or
// "legacy" (per-packet LZ4; both peers must agree). It returns an empty
// string on success and a user-readable error on failure.
func Start(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid string) string {
	return StartWithParams(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid, "")
}

// StartWithParams is Start with carrier parameters given as a JSON object
// (for example {"park_last":"300"}). Explicit parameters override the phone
// defaults; an empty string leaves them as before.
func StartWithParams(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid, paramsJSON string) string {
	if msg := validateClassic(transportType, documentURL, encryptionSecret, false); msg != "" {
		return msg
	}
	extra, err := parseCarrierParams(paramsJSON)
	if err != nil {
		return err.Error()
	}
	return startPacket(func() (transport.Transport, error) {
		return classicTransport(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid, extra, false)
	})
}

// parseCarrierParams reads the optional carrier parameters of a classic
// profile; empty or "{}" means none.
func parseCarrierParams(paramsJSON string) (map[string]interface{}, error) {
	if strings.TrimSpace(paramsJSON) == "" {
		return nil, nil
	}
	var out map[string]interface{}
	if err := json.Unmarshal([]byte(paramsJSON), &out); err != nil {
		return nil, fmt.Errorf("параметры транспорта: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// mergeCarrierParams puts explicit profile params over the carrier's base
// params.
func mergeCarrierParams(params, extra map[string]interface{}) {
	for k, v := range extra {
		params[k] = v
	}
}

// StartSession connects the packet transport in Session mode (the CLI's
// --negotiate / --transports): several transports at once with failover,
// see buildSession for specsJSON.
func StartSession(specsJSON, encryptionSecret string) string {
	return startPacket(func() (transport.Transport, error) {
		return buildSession(specsJSON, encryptionSecret, false)
	})
}

func startPacket(build func() (transport.Transport, error)) string {
	client.mu.Lock()
	if client.running {
		client.mu.Unlock()
		return ""
	}
	client.running = true
	client.gen++
	gen := client.gen
	client.packets = nil
	client.logs = nil
	if client.arrived == nil {
		client.arrived = make(chan struct{}, 1)
	}
	client.mu.Unlock()

	utils.SetLevel(int(debugLevel.Load()))
	utils.SetLogSink(appendLog)

	fail := func(err error) string {
		appendLog(fmt.Sprintf("[ERROR] Ошибка запуска: %v", err))
		client.mu.Lock()
		current := client.gen == gen
		if current {
			client.running = false
		}
		client.mu.Unlock()
		if !current {
			// Stopped meanwhile: the captcha and proxy are the next start's.
			return err.Error()
		}
		detachCaptcha()
		setAuthProxy(nil)
		return err.Error()
	}
	trans, err := build()
	if err != nil {
		return fail(err)
	}
	// With routing on, the router takes the direct connections aside and
	// learns sites from DNS answers (routing.go). Its lists are read while
	// the carriers start: the 1.7 MB file takes a few hundred milliseconds
	// and must not hold the transport's start back.
	routerReady := make(chan *packetRouter, 1)
	go func() {
		if r := newRouter(); r != nil {
			pr := newPacketRouter(r, routingUpstream(), queuePacket)
			pr.primaryUp = IsConnected
			routerReady <- pr
			return
		}
		routerReady <- nil
	}()
	trans.Receive(func(data []byte) {
		packet := append([]byte(nil), data...)
		// The router of this start, or one a second exit set up later.
		if r := active.Load(); r != nil {
			packet = r.inbound(packet)
		}
		queuePacket(packet)
	})
	if err := trans.Start(); err != nil {
		go func() {
			if pr := <-routerReady; pr != nil {
				pr.close()
			}
		}()
		return fail(err)
	}

	pr := <-routerReady
	client.mu.Lock()
	if client.gen != gen {
		// Stop came while the carriers were starting; nobody would stop
		// this transport later.
		client.mu.Unlock()
		if pr != nil {
			pr.close()
		}
		_ = trans.Stop()
		return errStartStopped
	}
	if pr != nil {
		active.Store(pr)
	}
	client.transport = trans
	client.mu.Unlock()
	return ""
}

// errStartStopped is what a start returns when Stop came before it finished.
const errStartStopped = "Запуск прерван: транспорт остановлен"

// queuePacket hands a packet to the device (Read).
func queuePacket(packet []byte) {
	maxQueue := transport.DefaultConfig().MaxQueueSize
	client.mu.Lock()
	if !client.running {
		client.mu.Unlock()
		return
	}
	if len(client.packets) >= maxQueue {
		client.packets = client.packets[1:]
	}
	client.packets = append(client.packets, packet)
	arrived := client.arrived
	client.mu.Unlock()
	select {
	case arrived <- struct{}{}:
	default:
	}
}

// validateClassic checks a classic profile before it starts. exit is the
// phone as the exit node: a cups.online or Avito exit started without a room
// list creates its rooms, and ExitShareLink hands their list to clients.
func validateClassic(transportType, documentURL, encryptionSecret string, exit bool) string {
	if transportType != "oneme" && documentURL == "" && !(exit && createsRooms(transportType)) {
		return "Ссылка на документ не указана"
	}
	if encryptionSecret != "" && utils.SecretChars(encryptionSecret) < utils.MinSecretChars {
		return fmt.Sprintf("Ключ шифрования должен содержать не менее %d символов", utils.MinSecretChars)
	}
	return ""
}

// classicTransport builds a classic single-transport profile (the CLI's
// --transport=X). exit selects the exit node's side (the phone as the exit).
//
// With a key it is a Session with the classic layering next to it, as the
// CLI does: the client speaks classic until the exit answers the Session
// handshake, then switches (so a classic profile works against every node,
// old and new); a classic exit serves both kinds of client. Without a key
// only classic is possible. Either way the codec is the preferred framing,
// not a requirement: both are accepted and the other one is tried when the
// peer stays silent.
func classicTransport(transportType, documentURL, encryptionSecret, codec, maxToken, maxUid string, extra map[string]interface{}, exit bool) (transport.Transport, error) {
	if transportType == "" {
		transportType = "yandex"
	}
	appendLog(fmt.Sprintf("[ANDROID] Запуск транспорта %s", transportType))
	params := classicParams(transportType, documentURL, maxToken, maxUid)
	mergeCarrierParams(params, extra)
	if encryptionSecret != "" {
		specs, err := json.Marshal([]sessionSpec{{
			Name: transportType, Type: transportType, URL: documentURL, Priority: 100, Params: params,
		}})
		if err != nil {
			return nil, err
		}
		t, _, err := buildSessionWith(string(specs), encryptionSecret, exit, sessionOptions{classic: true, codec: codec})
		return t, err
	}

	config := transport.DefaultConfig()
	inner, err := newRawTransport(transportType, documentURL, params, config, exit)
	if err != nil {
		return nil, err
	}
	attachCaptcha(transportType, documentURL, inner)
	setClassicRoute(transportType)
	if exit {
		addExitRoom(transportType, inner)
	}
	// The codec sits under the (absent) encryption layer; see
	// transport.CodecTransport for how the framing is agreed on.
	inner = transport.NewCodecTransport(inner, codec, !exit)
	appendLog("[ANDROID] Шифрование транспорта отключено (ключ не задан): узел с ключом с этим профилем не заговорит")
	return inner, nil
}

// classicParams are the carrier parameters of a classic profile: the MAX
// token and uid, or for direct the address, dialled by a client and
// listened on by an exit.
func classicParams(transportType, documentURL, maxToken, maxUid string) map[string]interface{} {
	params := map[string]interface{}{"token": maxToken, "uid": maxUid}
	if transportType == "direct" {
		params["dial"] = documentURL
		params["listen"] = documentURL
	}
	return params
}

// phoneParams tunes a client carrier for the phone, which runs on battery.
// Telemost is the one carrier that costs the phone for every lane it keeps:
// each lane is a separate SFU subscription with ~975 packets/s and ~93 KB/s
// on the wire even when the tunnel is idle, its own WebRTC peer connections
// and publish clock, and the SFU pads every stream many times over. On a
// phone that is heat and radio time with the screen off, so a phone client
// defaults to one lane at start, grows to at most three under load, and
// parks the extra lanes after five minutes without data (they come back on
// the first real traffic, 2-5 s). An explicit param in the profile always
// wins.
func phoneParams(typ string, params map[string]interface{}) map[string]interface{} {
	if typ != "telemost" {
		return params
	}
	out := make(map[string]interface{}, len(params)+4)
	for k, v := range params {
		out[k] = v
	}
	if _, ok := out["stripes"]; !ok {
		out["stripes"] = "1"
		if _, ok := out["stripes_auto"]; !ok {
			out["stripes_auto"] = "true"
		}
	}
	if _, ok := out["stripes_max"]; !ok {
		out["stripes_max"] = "3"
	}
	if _, ok := out["idle_park"]; !ok {
		out["idle_park"] = "300"
	}
	return out
}

// newRawTransport builds one carrier, like the CLI's transportFactory.
// params: "token"/"uid" for oneme, "dial" (host:port) for direct; on the
// exit side (exit) direct listens on "listen", or on "dial" when only that
// is set, since a profile keeps one address per transport.
func newRawTransport(typ, url string, params map[string]interface{}, config transport.TransportConfig, exit bool) (transport.Transport, error) {
	if !exit {
		params = phoneParams(typ, params)
	}
	return registry.New(typ, url, params, registry.Options{
		Base:         config,
		IsExit:       exit,
		LowMemory:    lowMemory.Load(),
		StrictDirect: true, // the app tells the user an address is missing
	})
}

func Stop() {
	standby.clear()
	client.mu.Lock()
	trans := client.transport
	tunnelProxy := client.tunnelProxy
	wasRunning := client.running || trans != nil
	client.running = false
	client.gen++
	client.transport = nil
	client.tunnelProxy = nil
	client.packets = nil
	client.mu.Unlock()
	if tunnelProxy != nil {
		tunnelProxy.Close()
	}
	detachCaptcha()
	CancelCaptcha()
	setConfigProfile(nil)
	setAuthProxy(nil)
	clearRoute()
	StopExtras()
	if pr := active.Swap(nil); pr != nil {
		pr.close()
	}
	// The app stops the core more than once on the way down (the stop, then
	// the service's onDestroy): say it once.
	if wasRunning {
		appendLog("[ANDROID] Остановка транспорта")
	}
	if trans != nil {
		_ = trans.Stop()
	}
}

func IsConnected() bool {
	if active, connected := standby.status(); active {
		return connected
	}
	client.mu.Lock()
	trans := client.transport
	client.mu.Unlock()
	return trans != nil && trans.IsConnected()
}

func Send(packet []byte) string {
	client.mu.Lock()
	trans := client.transport
	running := client.running
	client.mu.Unlock()
	if !running || trans == nil {
		return "Транспорт не запущен"
	}
	if pr := active.Load(); pr != nil {
		if packet = pr.outbound(packet); packet == nil {
			return "" // the router took it
		}
	}
	if err := trans.Send(packet); err != nil {
		return err.Error()
	}
	return ""
}

// Read returns one received packet, or nil when the queue is empty.
func Read() []byte {
	client.mu.Lock()
	defer client.mu.Unlock()
	if len(client.packets) == 0 {
		return nil
	}
	packet := client.packets[0]
	client.packets = client.packets[1:]
	return packet
}

// ReadTimeout is Read that waits up to timeoutMs for a packet, for callers
// that block on the tunnel (the iOS packet flow) instead of polling.
func ReadTimeout(timeoutMs int) []byte {
	if p := Read(); p != nil {
		return p
	}
	client.mu.Lock()
	arrived := client.arrived
	client.mu.Unlock()
	if arrived == nil {
		return nil
	}
	timer := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-arrived:
		return Read()
	case <-timer.C:
		return nil
	}
}

// ReadLogs returns and clears the pending log lines.
func ReadLogs() string {
	var b strings.Builder
	for i, l := range takeLogs() {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(l.text)
	}
	return b.String()
}

// logRecordSeparator (ASCII RS) separates the records ReadTimedLogs
// returns. Not exported: gomobile writes a "\x1e" constant into Java as is,
// an escape javac rejects.
const logRecordSeparator = "\x1e"

// ReadTimedLogs returns and clears the pending log lines with the time each
// was written: records "<unix milliseconds>\t<line>" separated by the
// ASCII record separator, U+001E (a line may span several text lines: a
// hexdump under its packet).
func ReadTimedLogs() string {
	var b strings.Builder
	for i, l := range takeLogs() {
		if i > 0 {
			b.WriteString(logRecordSeparator)
		}
		b.WriteString(strconv.FormatInt(l.at.UnixMilli(), 10))
		b.WriteByte('\t')
		b.WriteString(l.text)
	}
	return b.String()
}
