package netbind

import (
	"context"
	"errors"
	"net"
	"strings"
	"syscall"
	"testing"
	"time"
)

// ControlFor applies the process binding to sockets made outside net.Dialer
// (a net.ListenConfig or a custom net implementation).
func TestControlForAppliesTheBinding(t *testing.T) {
	defer current.Store(nil)
	ln := listen(t)
	var calls []string
	install(func(string, string, syscall.RawConn) error {
		calls = append(calls, "bind")
		return errors.New("refused")
	})
	d := &net.Dialer{Timeout: time.Second, Control: ControlFor("")}
	if _, err := d.Dial("tcp", ln.Addr().String()); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Fatalf("dial error = %v, want the binding's refusal", err)
	}
	if len(calls) != 1 {
		t.Fatalf("binding calls = %v", calls)
	}
}

// With a network, ControlFor binds like DialerFor: the binder sees the
// socket and the network name.
func TestControlForBindsTheNetwork(t *testing.T) {
	defer current.Store(nil)
	var got []string
	SetNetworkBinder(func(network string, fd uintptr) error {
		if fd == 0 {
			t.Error("binder got no socket")
		}
		got = append(got, network)
		return errStop
	})
	defer SetNetworkBinder(nil)

	d := &net.Dialer{Timeout: 2 * time.Second, Control: ControlFor("cellular")}
	if _, err := d.Dial("tcp", "192.0.2.1:9"); !errors.Is(err, errStop) {
		t.Fatalf("dial error = %v, want the binder's errStop", err)
	}
	if len(got) != 1 || got[0] != "cellular" {
		t.Fatalf("binder calls = %v", got)
	}

	// A listening socket goes through the same control (the standard
	// library may make more than one socket for one Listen call).
	var lc net.ListenConfig
	lc.Control = ControlFor("wifi")
	if _, err := lc.Listen(context.Background(), "tcp", "0.0.0.0:0"); !errors.Is(err, errStop) {
		t.Fatalf("listen error = %v, want errStop", err)
	}
	if len(got) < 2 {
		t.Fatalf("binder was not called for listen: %v", got)
	}
	for _, network := range got[1:] {
		if network != "wifi" {
			t.Fatalf("binder calls after listen = %v, want wifi", got)
		}
	}
}

// Loopback is left alone whatever network is asked for, as DialerFor does.
func TestControlForLeavesLoopback(t *testing.T) {
	SetNetworkBinder(func(string, uintptr) error {
		t.Error("binder called for loopback")
		return errStop
	})
	defer SetNetworkBinder(nil)
	ln := listen(t)
	d := &net.Dialer{Timeout: time.Second, Control: ControlFor("cellular")}
	c, err := d.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}
