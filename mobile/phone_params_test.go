package mobile

import "testing"

// A phone client defaults Telemost to one starting lane, grows to three
// under load, and parks the extra lanes after five minutes without data; an
// explicit param from the profile still wins, and other carriers are
// untouched.
func TestPhoneParamsTelemostDefaults(t *testing.T) {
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
