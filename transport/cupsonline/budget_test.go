package cupsonline

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// useBudgetClock runs the shared budget on a clock the test moves, and leaves
// a clean budget behind for the next test.
func useBudgetClock(t *testing.T) *time.Time {
	t.Helper()
	now := time.Unix(1_800_000_000, 0)
	old := budgetNow
	budgetNow = func() time.Time { return now }
	resetBudget(t)
	t.Cleanup(func() { budgetNow = old })
	return &now
}

func resetBudget(t *testing.T) {
	t.Helper()
	clear := func() {
		msgBudget.mu.Lock()
		msgBudget.tokens, msgBudget.last, msgBudget.paused = 0, time.Time{}, time.Time{}
		msgBudget.pauses, msgBudget.lastRefusal = 0, time.Time{}
		msgBudget.mu.Unlock()
	}
	clear()
	t.Cleanup(clear)
}

func TestBudgetRateAndBurst(t *testing.T) {
	now := useBudgetClock(t)
	for i := 0; i < 3; i++ {
		if d := msgBudget.reserve(10, 3); d != 0 {
			t.Fatalf("message %d of the burst waits %v", i, d)
		}
	}
	if d := msgBudget.reserve(10, 3); d != 100*time.Millisecond {
		t.Fatalf("past the burst: wait %v, want 100ms", d)
	}
	*now = now.Add(100 * time.Millisecond)
	if d := msgBudget.reserve(10, 3); d != 0 {
		t.Fatalf("after 100ms at 10/s: wait %v", d)
	}
	// A long quiet spell saves up only the burst.
	*now = now.Add(time.Hour)
	for i := 0; i < 3; i++ {
		msgBudget.reserve(10, 3)
	}
	if d := msgBudget.reserve(10, 3); d == 0 {
		t.Fatal("a quiet hour saved up more than the burst")
	}
	if d := msgBudget.reserve(0, 0); d != 0 {
		t.Fatalf("rate 0 should not limit, waits %v", d)
	}
}

func TestBudgetPause(t *testing.T) {
	now := useBudgetClock(t)
	if wait, fresh := msgBudget.refused(5*time.Second, ratePauseSteps, ratePauseReset); wait != 5*time.Second || !fresh {
		t.Fatalf("the first 429: wait %v fresh %v, want 5s and a new run", wait, fresh)
	}
	// A refusal within a second answers requests already in flight: it does
	// not double or extend the pause.
	*now = now.Add(500 * time.Millisecond)
	if wait, fresh := msgBudget.refused(5*time.Second, ratePauseSteps, ratePauseReset); wait != 4500*time.Millisecond || fresh {
		t.Fatalf("a 429 in flight: wait %v fresh %v, want 4.5s and the same run", wait, fresh)
	}
	// The limits off hold during the pause too.
	if d := msgBudget.reserve(0, 0); d != 4500*time.Millisecond {
		t.Fatalf("during the pause: wait %v, want 4.5s", d)
	}
	*now = now.Add(4500 * time.Millisecond)
	// After it one message, not a burst saved up during the pause.
	if d := msgBudget.reserve(10, 20); d != 100*time.Millisecond {
		t.Fatalf("right after the pause: wait %v, want 100ms", d)
	}
	*now = now.Add(100 * time.Millisecond)
	if d := msgBudget.reserve(10, 20); d != 0 {
		t.Fatalf("100ms after the pause: wait %v", d)
	}
	*now = now.Add(time.Minute)
	if _, fresh := msgBudget.refused(5*time.Second, ratePauseSteps, ratePauseReset); !fresh {
		t.Fatal("a 429 a minute later is a new run")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if msgBudget.take(ctx, 10, 20) {
		t.Fatal("take during a pause returned with ctx done")
	}
}

// A repeated 429 doubles the pause (10 s, 20 s, 40 s) up to three times, and
// a minute without a refusal starts the run over at 10 s.
func TestBudgetRefusalDoublesAndResets(t *testing.T) {
	now := useBudgetClock(t)
	base := *now
	// The first refusal: 10 s.
	if wait, fresh := msgBudget.refused(10*time.Second, ratePauseSteps, ratePauseReset); wait != 10*time.Second || !fresh {
		t.Fatalf("first refusal: wait %v fresh %v, want 10s and a new run", wait, fresh)
	}
	// Answers to requests already in flight come while the pause is on:
	// they neither double nor extend it.
	*now = base.Add(time.Second)
	before := msgBudget.paused
	if wait, fresh := msgBudget.refused(10*time.Second, ratePauseSteps, ratePauseReset); fresh || !msgBudget.paused.Equal(before) || wait != 9*time.Second {
		t.Fatalf("in-flight refusal: wait %v fresh %v paused %v want %v", wait, fresh, msgBudget.paused, before)
	}
	// After the pause ends another 429 doubles the pause, and so does the next.
	for i, want := range []time.Duration{20 * time.Second, 40 * time.Second, 40 * time.Second} {
		*now = msgBudget.paused.Add(time.Millisecond)
		wait, fresh := msgBudget.refused(10*time.Second, ratePauseSteps, ratePauseReset)
		if wait != want {
			t.Fatalf("refusal after the pause %d: wait %v, want %v", i+1, wait, want)
		}
		if fresh {
			t.Fatalf("refusal after the pause %d: not a new run", i+1)
		}
	}
	last := *now
	// A minute after the last refusal the next run starts at 10 s again.
	*now = last.Add(ratePauseReset + time.Second)
	wait, fresh := msgBudget.refused(10*time.Second, ratePauseSteps, ratePauseReset)
	if !fresh || wait != 10*time.Second {
		t.Fatalf("after the reset: wait %v fresh %v, want 10s and a new run", wait, fresh)
	}
}

// The rooms send under a per-address limit like cups.online's and never run
// into it: the stripe's data waits for the budget instead of being refused.
func TestStripedStaysUnderAddressLimit(t *testing.T) {
	f := newFakeCups(t)
	resetBudget(t)
	f.locked(func() { f.rateLimit, f.rateWindow = 40, 200*time.Millisecond })
	cfg := fastConfig()
	// 160/s with a burst of 4 stays under the server's 40 per 200 ms (at
	// most 4+32 = 36), and moves the load fast enough to stay inside CoDel's
	// 500 ms target.
	cfg.MsgRate, cfg.MsgBurst = 160, 4
	exit, client := startStripedPair(t, cfg)

	// Small calls (128 cursors each) make this several hundred requests at
	// 160/s: enough to show the budget holds the rooms under the limit.
	const n = 10
	var got atomic.Int64
	done := make(chan struct{})
	go func() {
		defer close(done)
		expectInOrderCounting(t, client, n, 20*time.Second, &got)
	}()
	sendWindowed(t, exit, n, &got, done)
	<-done
	var refused int
	f.locked(func() { refused = f.refused })
	if refused > 0 {
		t.Fatalf("the server refused %d messages as over its limit", refused)
	}
}

// Once the server answers 429, every room holds its messages for the pause
// instead of losing one after another to the limit. The unstriped wire has no
// feedback of its own, so without the pause it keeps sending into the limit.
func TestRateLimitedRoomsPause(t *testing.T) {
	f := newFakeCups(t)
	resetBudget(t)
	f.locked(func() { f.rateLimit, f.rateWindow = 20, time.Second })
	cfg := fastConfig()
	cfg.RateLimitPause = 300 * time.Millisecond
	exit, _ := startPair(t, cfg)

	stop := time.Now().Add(2 * time.Second)
	for i := 0; time.Now().Before(stop); i++ {
		// Small frames: a call is a call whatever its size, and small ones
		// make the offered rate many times the 20/s limit without a huge
		// burst already in flight before the first 429 comes back.
		exit.Send([]byte{byte(i)})
		time.Sleep(2 * time.Millisecond)
	}
	var refused int
	f.locked(func() { refused = f.refused })
	if refused == 0 {
		t.Fatal("the load never reached the limit; the test proves nothing")
	}
	// Measured: ~50 with the pause here, well over 1000 without. A stalled
	// 4-core runner reached 212 (08.12), so the bound keeps room for a slow
	// runner and still tells the paused wire from the unpaused one.
	if refused > 400 {
		t.Fatalf("the server refused %d messages: the rooms kept sending into the limit", refused)
	}
}

// A stripe lane takes from the same budget: while it is paused nothing leaves.
func TestStripedLanesHoldDuringPause(t *testing.T) {
	newFakeCups(t)
	resetBudget(t)
	exit, client := startStripedPair(t, fastConfig())

	const hold = 400 * time.Millisecond
	msgBudget.refused(hold, 1, time.Minute)
	start := time.Now()
	exit.Send(seqFrame(0))
	select {
	case <-client.got:
		if waited := time.Since(start); waited < hold-50*time.Millisecond {
			t.Fatalf("a frame arrived %v into a %v pause", waited, hold)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the frame never arrived after the pause")
	}
}
