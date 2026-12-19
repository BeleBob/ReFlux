package transport

import (
	"reflect"
	"testing"
	"time"
)

// Idle stripe figures used to repeat both lines every 5 s. They are printed
// again only when something changes, with the summary line alone as a
// heartbeat so a live stripe stays visible to the doctor.
func TestStripeFiguresIdleHeartbeatAndChange(t *testing.T) {
	var s stripeFigures
	t0 := time.Unix(1000, 0)

	if got := s.next("per1", "sum1", t0); !reflect.DeepEqual(got, []string{"per1", "sum1"}) {
		t.Fatalf("first sample: %v", got)
	}
	if got := s.next("per1", "sum1", t0.Add(5*time.Second)); got != nil {
		t.Fatalf("unchanged sample printed %v", got)
	}
	if got := s.next("per1", "sum1", t0.Add(stripeIdleEvery)); !reflect.DeepEqual(got, []string{"sum1"}) {
		t.Fatalf("idle heartbeat: %v", got)
	}
	if got := s.next("per1", "sum1", t0.Add(stripeIdleEvery+5*time.Second)); got != nil {
		t.Fatalf("sample after heartbeat printed %v", got)
	}
	if got := s.next("per2", "sum1", t0.Add(stripeIdleEvery+10*time.Second)); !reflect.DeepEqual(got, []string{"per2", "sum1"}) {
		t.Fatalf("changed per-lane figures: %v", got)
	}
	if got := s.next("per2", "sum2", t0.Add(stripeIdleEvery+15*time.Second)); !reflect.DeepEqual(got, []string{"per2", "sum2"}) {
		t.Fatalf("changed summary: %v", got)
	}
}
