package cupsonline

import (
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// The idle-only keep-alive is off by default and CUPS_IDLE_KEEPALIVE=1 turns
// it on; the default keep-alive interval stays as it was.
func TestCupsIdleKeepAliveEnv(t *testing.T) {
	if got := DefaultCupsonlineConfig().KeepAliveInterval; got != 20*time.Second {
		t.Fatalf("default KeepAliveInterval is %v, want 20s", got)
	}
	t.Setenv("CUPS_IDLE_KEEPALIVE", "")
	if NewCupsonlineTransport("", transport.DefaultConfig(), false).config.KeepAliveOnlyWhenIdle {
		t.Fatal("idle-only keep-alive must be off by default")
	}
	t.Setenv("CUPS_IDLE_KEEPALIVE", "1")
	if !NewCupsonlineTransport("", transport.DefaultConfig(), false).config.KeepAliveOnlyWhenIdle {
		t.Fatal("CUPS_IDLE_KEEPALIVE=1 must turn the idle-only keep-alive on")
	}
}

// sendFrames pushes one small frame every 10 ms for d, keeping the rooms
// carrying data.
func sendFrames(client *peer, d time.Duration) {
	payload := make([]byte, 400)
	payload[0] = 0x02
	end := time.Now().Add(d)
	for i := 0; time.Now().Before(end); i++ {
		payload[1], payload[2] = byte(i), byte(i>>8)
		_ = client.Send(append([]byte(nil), payload...))
		time.Sleep(10 * time.Millisecond)
	}
}

// With KeepAliveOnlyWhenIdle a room carrying data sends no
// shared_editor_ping; once quiet it sends them again every interval.
func TestCupsKeepAliveSkipsBusyRoom(t *testing.T) {
	f := newFakeCups(t)
	cfg := fastConfig()
	cfg.NumRooms = 1
	cfg.KeepAliveInterval = 100 * time.Millisecond
	cfg.KeepAliveOnlyWhenIdle = true
	_, client := startStripedPair(t, cfg)

	// Get the rooms carrying data first, then count pings while they stay
	// busy: none may go out.
	sendFrames(client, 100*time.Millisecond)
	base := f.pingCount()
	sendFrames(client, 500*time.Millisecond)
	if got := f.pingCount() - base; got != 0 {
		t.Errorf("%d keep-alive pings while the room carried data", got)
	}

	// Quiet: the keep-alive comes back every interval, as before.
	quiet := f.pingCount()
	time.Sleep(500 * time.Millisecond)
	if got := f.pingCount() - quiet; got < 2 {
		t.Errorf("%d keep-alive pings in 5 intervals of silence, want at least 2", got)
	}
}

// Default behaviour stays: without KeepAliveOnlyWhenIdle the room pings
// every interval even while data flows.
func TestCupsKeepAliveBusyRoomByDefaultKeepsPinging(t *testing.T) {
	f := newFakeCups(t)
	cfg := fastConfig()
	cfg.NumRooms = 1
	cfg.KeepAliveInterval = 100 * time.Millisecond
	_, client := startStripedPair(t, cfg)

	sendFrames(client, 100*time.Millisecond)
	base := f.pingCount()
	sendFrames(client, 500*time.Millisecond)
	if got := f.pingCount() - base; got < 2 {
		t.Errorf("%d keep-alive pings in 5 intervals while data flowed, want at least 2 (default behaviour)", got)
	}
}
