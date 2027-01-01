package mobile

import "testing"

// A phone client defaults Telemost to one starting lane, grows to three
// under load, and parks the extra lanes after five minutes without data; an
// explicit param from the profile still wins, and other carriers are
// untouched.
func TestPhoneParamsTelemostDefaults(t *testing.T) {
	SetTelemostParkLast(0)
	t.Cleanup(func() { SetTelemostParkLast(0) })
	p := phoneParams("telemost", nil)
	if p["stripes"] != "1" || p["stripes_auto"] != "true" || p["stripes_max"] != "3" || p["idle_park"] != "300" {
		t.Fatalf("phone telemost defaults = %v", p)
	}
	explicit := map[string]interface{}{"stripes": float64(4), "idle_park": "0"}
	p = phoneParams("telemost", explicit)
	if p["stripes"] != float64(4) {
		t.Errorf("explicit stripes was overwritten: %v", p["stripes"])
	}
	if _, ok := p["stripes_auto"]; ok {
		t.Errorf("explicit stripes got stripes_auto: %v", p)
	}
	if p["idle_park"] != "0" {
		t.Errorf("explicit idle_park was overwritten: %v", p["idle_park"])
	}
	if p["stripes_max"] != "3" {
		t.Errorf("missing default was not filled: %v", p)
	}
	if _, ok := explicit["stripes_max"]; ok {
		t.Error("phoneParams modified the caller's map")
	}
	direct := map[string]interface{}{"dial": "1.2.3.4:5"}
	if got := phoneParams("direct", direct); got["dial"] != "1.2.3.4:5" || len(got) != 1 {
		t.Errorf("direct params changed: %v", got)
	}
}

// SetTelemostParkLast gives Telemost carriers the park_last param unless
// their profile sets one; 0 or a negative value leaves it off.
func TestPhoneParamsTelemostParkLast(t *testing.T) {
	t.Cleanup(func() { SetTelemostParkLast(0) })
	SetTelemostParkLast(300)
	if p := phoneParams("telemost", nil); p["park_last"] != "300" {
		t.Fatalf("default park_last = %v, want 300", p["park_last"])
	}
	if p := phoneParams("telemost", map[string]interface{}{"park_last": "0"}); p["park_last"] != "0" {
		t.Fatalf("explicit park_last overwritten: %v", p["park_last"])
	}
	if p := phoneParams("direct", nil); p["park_last"] != nil {
		t.Fatalf("park_last leaked to direct: %v", p)
	}
	SetTelemostParkLast(-5)
	if p := phoneParams("telemost", nil); p["park_last"] != nil {
		t.Fatalf("negative park_last set: %v", p)
	}
}
