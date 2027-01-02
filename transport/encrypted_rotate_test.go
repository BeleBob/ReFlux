package transport

import (
	"bytes"
	"testing"
)

// The secret a rotation replaced still opens what a peer that has not moved
// yet sends, and the exit answers that peer with it.
func TestPreviousSecretKeepsAnOldPeerWorking(t *testing.T) {
	exitWire := &testTransport{}
	oldWire := &testTransport{}

	exitNode, err := NewEncryptedTransport(exitWire, "the new secret for this channel", "document", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := exitNode.SetAlternateSecrets([]string{"the old secret for this channel"}); err != nil {
		t.Fatalf("alternate secret: %v", err)
	}
	oldClient, err := NewEncryptedTransport(oldWire, "the old secret for this channel", "document", false)
	if err != nil {
		t.Fatal(err)
	}

	var atExit []byte
	exitNode.Receive(func(data []byte) { atExit = append([]byte(nil), data...) })
	want := []byte("the old client's packet")
	if err := oldClient.Send(want); err != nil {
		t.Fatal(err)
	}
	exitWire.deliver(oldWire.sent)
	if !bytes.Equal(atExit, want) {
		t.Fatalf("the exit received %q, want %q", atExit, want)
	}

	var atOld []byte
	oldClient.Receive(func(data []byte) { atOld = append([]byte(nil), data...) })
	reply := []byte("an answer under the previous secret")
	if err := exitNode.Send(reply); err != nil {
		t.Fatal(err)
	}
	oldWire.deliver(exitWire.sent)
	if !bytes.Equal(atOld, reply) {
		t.Fatalf("the old client received %q, want %q", atOld, reply)
	}
}

// One packet under the old secret must not move an exit that already hears
// the new one: otherwise anyone who knows the old key could cut off a client
// that has moved on.
func TestOldSecretDoesNotStealTheExitFromTheNewClient(t *testing.T) {
	exitWire := &testTransport{}
	oldWire := &testTransport{}
	newWire := &testTransport{}

	exitNode, err := NewEncryptedTransport(exitWire, "the new secret for this channel", "document", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := exitNode.SetAlternateSecrets([]string{"the old secret for this channel"}); err != nil {
		t.Fatalf("alternate secret: %v", err)
	}
	oldClient, err := NewEncryptedTransport(oldWire, "the old secret for this channel", "document", false)
	if err != nil {
		t.Fatal(err)
	}
	newClient, err := NewEncryptedTransport(newWire, "the new secret for this channel", "document", false)
	if err != nil {
		t.Fatal(err)
	}

	var atExit []byte
	exitNode.Receive(func(data []byte) { atExit = append([]byte(nil), data...) })

	// The new client speaks first: the exit adopts the current secret.
	if err := newClient.Send([]byte("from the new client")); err != nil {
		t.Fatal(err)
	}
	exitWire.deliver(newWire.sent)

	// Now a packet under the old secret arrives, from a peer that never
	// moved (or a replay of one).
	if err := oldClient.Send([]byte("from the old client")); err != nil {
		t.Fatal(err)
	}
	exitWire.deliver(oldWire.sent)
	if string(atExit) != "from the old client" {
		t.Fatalf("the exit did not accept the old secret's packet: %q", atExit)
	}

	// The exit's next answer must still open with the new secret.
	var atNew []byte
	newClient.Receive(func(data []byte) { atNew = append([]byte(nil), data...) })
	answer := []byte("an answer the new client can read")
	if err := exitNode.Send(answer); err != nil {
		t.Fatal(err)
	}
	newWire.deliver(exitWire.sent)
	if !bytes.Equal(atNew, answer) {
		t.Fatalf("the new client received %q, want %q: the old secret moved the exit's answer", atNew, answer)
	}
}

// A client that sends under the new secret to an exit that only has the old
// one hears nothing back - rotation is started on the server, which then
// carries both secrets until every peer has moved.
func TestNewSecretAloneCannotReachAnOldExit(t *testing.T) {
	exitWire := &testTransport{}
	oldWire := &testTransport{}
	oldExit, err := NewEncryptedTransport(exitWire, "the old secret for this channel", "document", true)
	if err != nil {
		t.Fatal(err)
	}
	newClient, err := NewEncryptedTransport(oldWire, "the new secret for this channel", "document", false)
	if err != nil {
		t.Fatal(err)
	}
	var atExit []byte
	oldExit.Receive(func(data []byte) { atExit = append([]byte(nil), data...) })
	if err := newClient.Send([]byte("too early")); err != nil {
		t.Fatal(err)
	}
	exitWire.deliver(oldWire.sent)
	if len(atExit) != 0 {
		t.Fatalf("an old-only exit opened a packet under the new secret: %q", atExit)
	}
}
