package yandex

import (
	"testing"
	"time"
)

// The idle filler runs at TELEMOST_IDLE_FPS ticks a second (15 by default);
// 0, junk or a rate at least publishFPS keeps every tick.
func TestFillerEvery(t *testing.T) {
	old := publishFPS
	defer func() { publishFPS = old }()
	publishFPS = 120
	cases := []struct {
		env  string
		want int
	}{
		{"", 8},
		{"30", 4},
		{"15", 8},
		{"10", 12},
		{"0", 1},
		{"500", 1},
		{"junk", 8},
	}
	for _, c := range cases {
		t.Setenv("TELEMOST_IDLE_FPS", c.env)
		if got := fillerEvery(); got != c.want {
			t.Errorf("env %q: got %d, want %d", c.env, got, c.want)
		}
	}
}

// A lane that carried real data within idleFillerHold sends no filler; once it
// has been quiet that long, the filler comes back on the idleEvery boundary.
func TestFillerDue(t *testing.T) {
	now := time.Now()
	cases := []struct {
		name       string
		lastData   time.Time
		tick, ever int
		want       bool
	}{
		{"never sent data, idle tick", time.Time{}, 8, 8, true},
		{"never sent data, skipped tick", time.Time{}, 7, 8, false},
		{"real data just went out", now.Add(-100 * time.Millisecond), 8, 8, false},
		{"real data within the hold", now.Add(-idleFillerHold + 10*time.Millisecond), 8, 8, false},
		{"quiet past the hold", now.Add(-idleFillerHold - time.Millisecond), 8, 8, true},
		{"quiet past the hold, skipped tick", now.Add(-idleFillerHold - time.Millisecond), 7, 8, false},
		{"every tick keeps filler", now.Add(-10 * time.Second), 1, 1, true},
	}
	for _, c := range cases {
		if got := fillerDue(c.lastData, now, c.tick, c.ever); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
