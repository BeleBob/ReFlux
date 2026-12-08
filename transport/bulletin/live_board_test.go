package bulletin

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"testing"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/yandex"
)

// End to end on a real board: a record is sealed, left as a guest object,
// read back through the read-only snapshot, and dropped again.
//
//	OPENFLUX_BOARDS_HASH=<hash> go test ./transport/bulletin -run TestLiveWhiteboard -v -count=1
func TestLiveWhiteboard(t *testing.T) {
	hash := os.Getenv("OPENFLUX_BOARDS_HASH")
	if hash == "" {
		t.Skip("OPENFLUX_BOARDS_HASH is not set")
	}
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	id, err := NewChannelID()
	if err != nil {
		t.Fatal(err)
	}
	secret := "a live board secret 1234"
	board := Whiteboard{Hash: hash, Timeout: 20 * time.Second}

	w, err := yandex.OpenBoardWriter(hash, 20*time.Second)
	if err != nil {
		t.Fatalf("open the board: %v", err)
	}
	defer w.Close()

	payload := []byte(`{"v":1,"probe":true}`)
	raw, err := Seal(Header{Kind: KindConfig, Epoch: 1, Seq: 41, IssuedAt: time.Now().Unix(), TTL: time.Hour},
		payload, SealKeys{ChannelID: id, Secret: secret, Sign: priv})
	if err != nil {
		t.Fatalf("seal: %v", err)
	}
	objID, err := w.Write(raw, 15*time.Second)
	if err != nil {
		t.Fatalf("write: %v", err)
	}
	defer w.Drop(objID) //nolint:errcheck // cleanup only

	keys := Keys{ChannelID: id, Secrets: []string{secret}, ServerPub: pub}
	rec, ok, err := board.Read(keys, 0, 0)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if !ok {
		t.Fatal("the record is not on the board")
	}
	if rec.Seq != 41 || !bytes.Equal(rec.Payload, payload) {
		t.Fatalf("read seq %d payload %q", rec.Seq, rec.Payload)
	}

	// The same record must not open for another channel: the board is shared,
	// the channel is not. Checked before the prune below removes it.
	otherID, err := NewChannelID()
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := board.Read(Keys{ChannelID: otherID, Secrets: []string{secret}, ServerPub: pub}, 0, 0); err == nil {
		t.Fatal("the record opened for another channel")
	}

	// Can a later guest drop a record an earlier guest left? The board must
	// not grow one record per publish, and the answer is not in the code.
	pruner, err := yandex.OpenBoardWriter(hash, 20*time.Second)
	if err != nil {
		t.Fatalf("open a second writer: %v", err)
	}
	defer pruner.Close()
	dropped, err := pruner.Prune(func(value []byte) bool { return bytes.HasPrefix(value, []byte(Magic)) })
	t.Logf("a second guest dropped %d record(s), err %v", dropped, err)
	time.Sleep(500 * time.Millisecond)
	after, err := yandex.ReadBoardObjects(hash, 15*time.Second)
	if err != nil {
		t.Fatalf("read after the prune: %v", err)
	}
	left := 0
	for _, o := range after {
		if bytes.HasPrefix(o, []byte(Magic)) {
			left++
		}
	}

	if left != 0 {
		t.Fatalf("%d record(s) left on the board after the prune", left)
	}
	if _, ok, err := board.Read(keys, 0, 0); err != nil || ok {
		t.Fatalf("read after the prune: ok=%v err=%v, want no record", ok, err)
	}
	t.Logf("records left on the board after the prune: %d", left)
}
