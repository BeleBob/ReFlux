package yandex

import "testing"

// The slots keepalive is on by default; the env sets its period and 0 turns
// it off.
func TestSlotsKeepaliveSec(t *testing.T) {
	cases := []struct {
		env  string
		want int
	}{
		{"", 20},
		{"0", 0},
		{"7", 7},
		{"junk", 20},
		{"-3", 20},
	}
	for _, c := range cases {
		t.Setenv("TELEMOST_SLOTS_KEEPALIVE_SEC", c.env)
		if got := slotsKeepaliveSec(); got != c.want {
			t.Errorf("env %q: got %d, want %d", c.env, got, c.want)
		}
	}
}
