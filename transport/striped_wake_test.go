package transport

import (
	"sync/atomic"
	"testing"
)

type wakeLaneSource struct{ wakes atomic.Int32 }

func (s *wakeLaneSource) NewLane() Transport { return nil }
func (s *wakeLaneSource) SetGrowHook(func()) {}
func (s *wakeLaneSource) Wake()              { s.wakes.Add(1) }

// A wake sent to the stripe reaches the lane source (the Telemost group).
func TestStripedWakeReachesTheLaneSource(t *testing.T) {
	src := &wakeLaneSource{}
	s := NewStripedTransportAuto(nil, src, 1, false)
	s.Wake()
	if got := src.wakes.Load(); got != 1 {
		t.Fatalf("source wakes = %d, want 1", got)
	}
}
