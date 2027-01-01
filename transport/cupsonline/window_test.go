package cupsonline

import (
	"testing"

	"github.com/p1neappleXpress/OpenFlux/transport"
)

// The default budget (10 calls a second of 506 payload bytes) declares about
// its rate over cupsInflightTime, far below the fast path's buffers.
func TestInflightBytesIsTheBudgetTimesItsTime(t *testing.T) {
	tr := NewCupsonlineTransport("", transport.DefaultConfig(), true)
	want := int(10 * float64(stripeChunkBytes) * cupsInflightTime.Seconds())
	if got := tr.InflightBytes(); got != want {
		t.Fatalf("InflightBytes = %d, want %d", got, want)
	}
	if want >= 64<<10 {
		t.Fatalf("the hint %d is not a slow carrier's window", want)
	}
}

// Without a budget (unlimited, as in tests) there is no hint.
func TestInflightBytesWithoutBudget(t *testing.T) {
	tr := NewCupsonlineTransport("", transport.DefaultConfig(), true)
	tr.config.MsgRate = 0
	if got := tr.InflightBytes(); got != 0 {
		t.Fatalf("no budget: InflightBytes = %d, want 0", got)
	}
}
