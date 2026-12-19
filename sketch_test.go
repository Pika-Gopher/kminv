package kminv

import (
	"math"
	"path/filepath"
	"sync"
	"testing"
)

func TestHeatSketchSaturatesWithoutWrapping(t *testing.T) {
	var s heatSketch
	key := []byte("hot")
	for _, i := range heatIndices(key) {
		s.counters[i].Store(math.MaxUint32)
	}
	s.record(key)
	if got := s.estimate(key); got != math.MaxUint32 {
		t.Fatalf("heat = %d, want saturated counter", got)
	}
	s.decay()
	if got := s.estimate(key); got != math.MaxUint32/2 {
		t.Fatalf("decayed heat = %d", got)
	}
}

func TestGetTracksHitsAndDecaysOnMiss(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "data.log"))
	defer db.Close()
	key := []byte("hot")
	if err := db.Set(key, []byte("value")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		if _, ok, err := db.Get(key); err != nil || !ok {
			t.Fatalf("Get hit: %t, %v", ok, err)
		}
	}
	if got := db.heat.estimate(key); got != 6 {
		t.Fatalf("hit heat = %d, want 6", got)
	}
	db.gets.Store(heatDecayInterval - 1)
	if _, ok, err := db.Get([]byte("missing")); err != nil || ok {
		t.Fatalf("Get miss: %t, %v", ok, err)
	}
	if got := db.heat.estimate(key); got != 3 {
		t.Fatalf("heat after decay = %d, want 3", got)
	}
	if got := db.Stats().Gets; got != heatDecayInterval {
		t.Fatalf("Get counter = %d", got)
	}
}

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
