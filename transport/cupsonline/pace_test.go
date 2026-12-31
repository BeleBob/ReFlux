package cupsonline

import (
	"testing"
	"time"
)

// The paced queue above cups rooms is about two seconds of their ~5 KB/s,
// inside the 8-16 KB range, and CoDel sheds a frame that stands for 500 ms
// for 2 s.
func TestCupsPacingOptions(t *testing.T) {
	opts := StripeOptions()
	if opts.CodelTarget != 500*time.Millisecond || opts.CodelInterval != 2*time.Second {
		t.Fatalf("cups CoDel = %v/%v, want 500ms/2s", opts.CodelTarget, opts.CodelInterval)
	}
	if cupsQueueBytes < 8<<10 || cupsQueueBytes > 16<<10 {
		t.Fatalf("cupsQueueBytes = %d, want 8-16 KiB", cupsQueueBytes)
	}
	if opts.QueueBytes != cupsQueueBytes || opts.PaceBytes != cupsPaceBytes {
		t.Fatalf("stripe options QueueBytes=%d PaceBytes=%d, want %d/%d",
			opts.QueueBytes, opts.PaceBytes, cupsQueueBytes, cupsPaceBytes)
	}
	if got := (&CupsonlineTransport{}).QueueBytes(); got != cupsQueueBytes {
		t.Fatalf("CupsonlineTransport.QueueBytes() = %d, want %d", got, cupsQueueBytes)
	}
}
