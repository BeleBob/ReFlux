package yandex

import "testing"

// The idle filler runs at TELEMOST_IDLE_FPS ticks a second (30 by default);
// 0, junk or a rate at least publishFPS keeps every tick.
func TestFillerEvery(t *testing.T) {
	old := publishFPS
	defer func() { publishFPS = old }()
	publishFPS = 120
	cases := []struct {
		env  string
		want int
	}{
		{"", 4},
		{"30", 4},
		{"10", 12},
		{"0", 1},
		{"500", 1},
		{"junk", 4},
	}
	for _, c := range cases {
		t.Setenv("TELEMOST_IDLE_FPS", c.env)
		if got := fillerEvery(); got != c.want {
			t.Errorf("env %q: got %d, want %d", c.env, got, c.want)
		}
	}
}
