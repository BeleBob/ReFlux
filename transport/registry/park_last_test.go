package registry

import "testing"

// The telemost profile parameter park_last reaches the group and makes the
// carrier ask Session.Send to wake it; without it the carrier says no.
func TestTelemostParkLastParamEnablesWakeOnData(t *testing.T) {
	t.Setenv("TELEMOST_PARK_LAST_SEC", "")
	t.Setenv("TELEMOST_STRIPES", "")
	t.Setenv("TELEMOST_STRIPES_MAX", "")
	tr, err := New("telemost", "https://telemost.yandex.ru/j/1", map[string]interface{}{"park_last": "60"}, opts())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tr.Stop() })
	w, ok := tr.(interface{ WakeOnData() bool })
	if !ok || !w.WakeOnData() {
		t.Fatalf("park_last=60: telemost carrier does not ask for wake on data (%T)", tr)
	}

	plain, err := New("telemost", "https://telemost.yandex.ru/j/1", map[string]interface{}{}, opts())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = plain.Stop() })
	if w, ok := plain.(interface{ WakeOnData() bool }); ok && w.WakeOnData() {
		t.Fatal("telemost without park_last asks for wake on data")
	}
}
