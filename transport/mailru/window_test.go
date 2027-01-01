package mailru

import (
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// The document connection declares its message rate times its largest frame
// over mailruInflightTime, far below the fast path's buffers.
func TestInflightBytesIsTheRateTimesTheFrame(t *testing.T) {
	tr := NewMailruDocsTransport("AbCdEfGh1/IjKlMnOp2", transport.DefaultConfig())
	want := int(sendRate * float64(mailruMaxFrame) * mailruInflightTime.Seconds())
	if got := tr.InflightBytes(); got != want {
		t.Fatalf("InflightBytes = %d, want %d", got, want)
	}
	if want >= 128<<10 {
		t.Fatalf("the hint %d is not a slow carrier's window", want)
	}
}

// Without a rate (unlimited) there is no hint.
func TestInflightBytesWithoutRate(t *testing.T) {
	tr := NewMailruDocsTransport("AbCdEfGh1/IjKlMnOp2", transport.DefaultConfig())
	tr.limits.rate = 0
	if got := tr.InflightBytes(); got != 0 {
		t.Fatalf("no rate: InflightBytes = %d, want 0", got)
	}
}
