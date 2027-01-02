package names

import "testing"

func TestGuestName(t *testing.T) {
	seen := map[string]bool{}
	for range 200 {
		n := GuestName()
		if n == "" {
			t.Fatal("empty guest name")
		}
		if !seen[n] {
			seen[n] = true
		}
	}
	if len(seen) < 5 {
		t.Errorf("guest names are not varied: %d distinct in 200 draws", len(seen))
	}
}
