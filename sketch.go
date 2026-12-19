package kminv

import (
	"hash/maphash"
	"math"
	"sync/atomic"
)

const (
	heatRows          = 4
	heatWidth         = 4096
	heatDecayInterval = 100000
)

// heatSketch is an approximate, bounded-memory measure of recent read hits.
type heatSketch struct {
	counters [heatRows * heatWidth]atomic.Uint32
}

// heatIndices derives independent row positions from two mixed hashes.
func heatIndices(key []byte) [heatRows]uint32 {
	// A fixed seed is unnecessary: maphash's process-wide seed is initialized
	// once below and estimates are only meaningful within this process.
	h := maphash.Bytes(heatHashSeed, key)
	step := (h >> 32) | 1
	var indices [heatRows]uint32
	for row := range indices {
		indices[row] = uint32(row*heatWidth) + uint32((h+uint64(row)*step)&(heatWidth-1))
	}
	return indices
}

var heatHashSeed = maphash.MakeSeed()

func (s *heatSketch) record(key []byte) {
	for _, i := range heatIndices(key) {
		counter := &s.counters[i]
		for old := counter.Load(); old != math.MaxUint32; old = counter.Load() {
			if counter.CompareAndSwap(old, old+1) {
				break
			}
		}
	}
}

func (s *heatSketch) estimate(key []byte) uint32 {
	min := uint32(math.MaxUint32)
	for _, i := range heatIndices(key) {
		if n := s.counters[i].Load(); n < min {
			min = n
		}
	}
	return min
}

func (s *heatSketch) decay() {
	for i := range s.counters {
		counter := &s.counters[i]
		for old := counter.Load(); ; old = counter.Load() {
			if counter.CompareAndSwap(old, old/2) {
				break
			}
		}
	}
}

func (db *DB) recordGet(key []byte, hit bool) {
	if hit {
		db.heat.record(key)
	}
	if db.gets.Add(1)%heatDecayInterval == 0 {
		db.heat.decay()
	}
}
