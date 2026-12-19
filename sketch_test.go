package kminv

import (
	"sync"
	"testing"
)

func TestHeatSketchRecordAndDecay(t *testing.T) {
	var s heatSketch
	key := []byte("hot")
	for i := 0; i < 10; i++ {
		s.record(key)
	}
	if got := s.estimate(key); got != 10 {
		t.Fatalf("heat = %d, want 10", got)
	}
	s.decay()
	if got := s.estimate(key); got != 5 {
		t.Fatalf("heat after decay = %d, want 5", got)
	}
}

func TestHeatSketchConcurrentRecords(t *testing.T) {
	var s heatSketch
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 1000; j++ {
				s.record([]byte("key"))
			}
		}()
	}
	wg.Wait()
	if got := s.estimate([]byte("key")); got != 8000 {
		t.Fatalf("heat = %d, want 8000", got)
	}
}
