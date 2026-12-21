package kminv

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestAutoCompactReportsBackgroundErrors(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	failure := errors.New("injected compact creation failure")
	fs := &faultFS{base: osStorageFS{}}
	fs.onOpenFile = func(name string, flag int, perm os.FileMode) (storageFile, error) {
		if name == path+".compact" {
			return nil, failure
		}
		return fs.base.OpenFile(name, flag, perm)
	}
	db, err := openWithFS(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	db.autoCancel = cancel
	errs := make(chan error, 1)
	cfg := AutoCompactConfig{MinFileSizeBytes: 1, SoftBloatRatio: .2, HardBloatRatio: .4, IdleWindow: time.Hour, CheckInterval: time.Millisecond, OnError: func(err error) {
		select {
		case errs <- err:
		default:
		}
	}}
	db.autoWG.Add(1)
	go db.runAutoCompact(ctx, cfg)
	defer db.Close()
	for i := 0; i < 4; i++ {
		if err := db.Set([]byte("key"), make([]byte, 1024)); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case err := <-errs:
		if !errors.Is(err, failure) {
			t.Fatalf("callback error = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("background error callback not invoked")
	}
	if _, ok, err := db.Get([]byte("key")); err != nil || !ok {
		t.Fatalf("database unusable after pre-publish error: present=%t err=%v", ok, err)
	}
}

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

// An aggressive configuration may compact a small all-live batch because its
// frame is reclaimable. Once compacted, it must not repeatedly compact an idle
// unchanged database.
func TestAutoCompactBatchFrameOverhead(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "data.log"), WithAutoCompact(AutoCompactConfig{
		MinFileSizeBytes: 1, SoftBloatRatio: .2, HardBloatRatio: .35, IdleWindow: time.Hour, CheckInterval: 5 * time.Millisecond,
	}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	batch := NewWriteBatch()
	batch.Set([]byte("k"), []byte("v"))
	if err := db.Write(batch); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for db.Stats().CompactionsCompleted == 0 {
		if time.Now().After(deadline) {
			t.Fatal("frame overhead did not trigger compaction")
		}
		time.Sleep(5 * time.Millisecond)
	}
	stats := db.Stats()
	if stats.DeadBytes != 0 || stats.LiveKeys != 1 {
		t.Fatalf("unexpected compacted stats: %+v", stats)
	}
	time.Sleep(75 * time.Millisecond)
	if n := db.Stats().CompactionsCompleted; n != 1 {
		t.Fatalf("idle compactions=%d, want 1", n)
	}
}
