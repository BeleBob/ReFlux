package transport

import (
	"testing"
)

// A lane source that runs background work (Telemost's group) is told when
// the stripe stops, so its goroutines do not outlive the connection.
type stoppingLaneSource struct {
	stopped chan struct{}
}

func (s *stoppingLaneSource) NewLane() Transport { return nil }
func (s *stoppingLaneSource) SetGrowHook(func()) {}
func (s *stoppingLaneSource) StopGroup()         { close(s.stopped) }

func TestStripeStopStopsLaneSource(t *testing.T) {
	src := &stoppingLaneSource{stopped: make(chan struct{})}
	s := NewStripedTransportAuto(nil, src, 1, false)
	if err := s.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-src.stopped:
	default:
		t.Fatal("StripedTransport.Stop did not stop the lane source")
	}
}
