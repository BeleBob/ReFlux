package bulletin

import (
	"bytes"
	"errors"
	"time"

	"github.com/p1neappleXpress/OpenFlux/transport/yandex"
)

// Whiteboard is a carrier a record can be left on: the hash of a Yandex board
// the owner created with guest access (docs/reflux/BULLETIN.md, stage 0).
//
// Reading is a read-only guest snapshot - no Session, no deletion: a board
// that needs the record tomorrow must not lose it to the first reader.
type Whiteboard struct {
	Hash    string
	Timeout time.Duration
}

func (b Whiteboard) timeout() time.Duration {
	if b.Timeout <= 0 {
		return 20 * time.Second
	}
	return b.Timeout
}

// Write leaves raw on the board as one text object.
func (b Whiteboard) Write(raw []byte) error {
	w, err := yandex.OpenBoardWriter(b.Hash, b.timeout())
	if err != nil {
		return err
	}
	defer w.Close()
	_, err = w.Write(raw, b.timeout())
	return err
}

// ReadObjects is the raw snapshot: every object on the board, for a reader
// that sorts them itself (reports carry no version of the channel's config).
func (b Whiteboard) ReadObjects() ([][]byte, error) {
	return yandex.ReadBoardObjects(b.Hash, b.timeout())
}

// Read returns the newest record on the board that opens with keys and is
// above (minEpoch, minSeq). ok is false when the board holds no record for
// this channel - which is not an error: a board that was never written to
// yet is a normal state.
func (b Whiteboard) Read(keys Keys, minEpoch uint32, minSeq uint64) (Record, bool, error) {
	objects, err := yandex.ReadBoardObjects(b.Hash, b.timeout())
	if err != nil {
		return Record{}, false, err
	}
	var (
		best  Record
		found bool
		// The last error of a record that *was* ours by magic: a record that
		// is ours but does not open is worth reporting when nothing newer is
		// found (a wrong key, a stale version), while other people's objects
		// on the same board are just ignored.
		ours error
	)
	for _, object := range objects {
		if !bytes.HasPrefix(object, []byte(Magic)) {
			continue
		}
		rec, err := Open(object, keys, minEpoch, minSeq, time.Now())
		if err != nil {
			if errors.Is(err, ErrStale) {
				continue // an older record that is still on the board
			}
			ours = err
			continue
		}
		if !found || rec.Epoch > best.Epoch ||
			(rec.Epoch == best.Epoch && rec.Seq > best.Seq) {
			best, found = rec, true
		}
	}
	if !found && ours != nil {
		return Record{}, false, ours
	}
	return best, found, nil
}
