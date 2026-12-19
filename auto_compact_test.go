package kminv

import (
	"path/filepath"
	"testing"
	"time"
)

func TestAutoCompactHardThreshold(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "data.log"), WithAutoCompact(AutoCompactConfig{
		MinFileSizeBytes: 1, SoftBloatRatio: 0.2, HardBloatRatio: 0.4,
		IdleWindow: time.Hour, CheckInterval: 5 * time.Millisecond,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < 6; i++ {
		if err := db.Set([]byte("key"), make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if db.Stats().CompactionsCompleted > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("hard threshold did not trigger compaction")
}

func TestAutoCompactRejectsInvalidConfig(t *testing.T) {
	_, err := Open(filepath.Join(t.TempDir(), "data.log"), WithAutoCompact(AutoCompactConfig{SoftBloatRatio: 0.8, HardBloatRatio: 0.2}))
	if err == nil {
		t.Fatal("expected invalid thresholds to fail")
	}
}

func TestAutoCompactSoftThresholdWaitsForIdle(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "data.log"), WithAutoCompact(AutoCompactConfig{
		MinFileSizeBytes: 1, SoftBloatRatio: 0.2, HardBloatRatio: 0.99,
		IdleWindow: 300 * time.Millisecond, CheckInterval: 5 * time.Millisecond,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < 2; i++ {
		if err := db.Set([]byte("key"), make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(50 * time.Millisecond)
	if n := db.Stats().CompactionsCompleted; n != 0 {
		t.Fatalf("compacted before idle window: %d", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if db.Stats().CompactionsCompleted > 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("soft threshold did not trigger after idle window")
}

func TestCloseCancelsPacedAutoCompaction(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "data.log"), WithAutoCompact(AutoCompactConfig{
		MinFileSizeBytes: 1, SoftBloatRatio: 0.2, HardBloatRatio: 0.4,
		IdleWindow: time.Hour, CheckInterval: time.Millisecond, MaxBytesPerSec: 1,
	}))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 4; i++ {
		if err := db.Set([]byte("key"), make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		db.mu.RLock()
		running := db.compacting != nil
		db.mu.RUnlock()
		if running {
			break
		}
		if time.Now().After(deadline) {
			db.Close()
			t.Fatal("compaction did not start")
		}
		time.Sleep(time.Millisecond)
	}
	done := make(chan error, 1)
	go func() { done <- db.Close() }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not cancel paced compaction")
	}
}
