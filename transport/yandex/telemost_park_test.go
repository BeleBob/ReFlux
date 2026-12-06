package yandex

import (
	"testing"
	"time"
)

// The extra lanes park only after TELEMOST_IDLE_PARK_SEC seconds of silence;
// empty, 0, junk or a negative value keep every lane.
func TestIdleParkAfter(t *testing.T) {
	cases := []struct {
		env  string
		want time.Duration
	}{
		{"", 0},
		{"0", 0},
		{"120", 120 * time.Second},
		{"junk", 0},
		{"-5", 0},
	}
	for _, c := range cases {
		t.Setenv("TELEMOST_IDLE_PARK_SEC", c.env)
		if got := idleParkAfter(); got != c.want {
			t.Errorf("env %q: got %v, want %v", c.env, got, c.want)
		}
	}
}

func TestParkDecision(t *testing.T) {
	now := time.Now()
	if parkDecision(now, now.Add(-time.Minute), 0) {
		t.Error("parking is off, but a decision was made")
	}
	if parkDecision(now, now.Add(-10*time.Second), 2*time.Minute) {
		t.Error("ten seconds of silence is not two minutes")
	}
	if !parkDecision(now, now.Add(-3*time.Minute), 2*time.Minute) {
		t.Error("three minutes of silence did not park")
	}
	if parkDecision(now, time.Time{}, time.Minute) {
		t.Error("no activity recorded: nothing to decide")
	}
}
