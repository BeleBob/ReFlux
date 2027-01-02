package jitsi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// The live tests reach a real Jitsi instance and are skipped unless
// OPENFLUX_JITSI_LIVE=1. OPENFLUX_JITSI_ROOM names the room
// (https://host/room); without it the probe uses a fresh room on
// OPENFLUX_JITSI_HOST (default meet.mirox.chat).
func liveRoom(t *testing.T) string {
	t.Helper()
	if os.Getenv("OPENFLUX_JITSI_LIVE") != "1" {
		t.Skip("live Jitsi test: set OPENFLUX_JITSI_LIVE=1 (and OPENFLUX_JITSI_ROOM or OPENFLUX_JITSI_HOST)")
	}
	if room := os.Getenv("OPENFLUX_JITSI_ROOM"); room != "" {
		return room
	}
	host := os.Getenv("OPENFLUX_JITSI_HOST")
	if host == "" {
		host = "conf.expressmoney.com"
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return "https://" + host + "/room-" + hex.EncodeToString(b)
}

func TestLiveProbe(t *testing.T) {
	room := liveRoom(t)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	if err := Probe(ctx, room, ""); err != nil {
		t.Fatalf("Probe(%s): %v", room, err)
	}
}

func TestLiveTunnel(t *testing.T) {
	room := liveRoom(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	base := transport.DefaultConfig()
	a, err := NewTransport(room, map[string]interface{}{"name": "Тест-А"}, base)
	if err != nil {
		t.Fatal(err)
	}
	b, err := NewTransport(room, map[string]interface{}{"name": "Тест-Б"}, base)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan []byte, 1)
	b.Receive(func(p []byte) {
		select {
		case got <- append([]byte(nil), p...):
		default:
		}
	})
	if err := a.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Stop() }()
	if err := b.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Stop() }()
	wait := func(c *Carrier, what string) {
		for !c.IsConnected() {
			select {
			case <-ctx.Done():
				t.Fatalf("timed out waiting for %s", what)
			case <-time.After(50 * time.Millisecond):
			}
		}
	}
	wait(a, "the first carrier")
	wait(b, "the second carrier")
	payload := []byte("jitsi live tunnel payload")
	if err := a.Send(payload); err != nil {
		t.Fatalf("Send: %v", err)
	}
	select {
	case gotPayload := <-got:
		if string(gotPayload) != string(payload) {
			t.Fatalf("received %q, want %q", gotPayload, payload)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for the payload")
	}
}
