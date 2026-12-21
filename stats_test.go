package kminv

import (
	"math"
	"path/filepath"
	"testing"
)

func TestDBStatsAndSub(t *testing.T) {
	path := filepath.Join(t.TempDir(), "stats.log")
	db := openTestDB(t, path)
	t.Cleanup(func() { _ = db.Close() })

	s0 := db.Stats()
	if s0.LiveKeys != 0 || s0.FileSizeBytes != logHeaderSize || s0.LiveBytes != 0 || s0.DeadBytes != 0 || s0.BloatRatio != 0 {
		t.Fatalf("empty DB stats = %+v, want zeroed payload/bloat", s0)
	}

	// Set, overwrite, hit Get, miss Get, Delete.
	if err := db.Set([]byte("a"), []byte("111")); err != nil {
		t.Fatalf("Set(a) error = %v", err)
	}
	if err := db.Set([]byte("a"), []byte("22222")); err != nil {
		t.Fatalf("overwrite Set(a) error = %v", err)
	}
	if err := db.Set([]byte("b"), []byte("333")); err != nil {
		t.Fatalf("Set(b) error = %v", err)
	}
	if _, _, err := db.Get([]byte("a")); err != nil {
		t.Fatalf("Get(a) error = %v", err)
	}
	if _, _, err := db.Get([]byte("missing")); err != nil {
		t.Fatalf("Get(missing) error = %v", err)
	}
	if err := db.Delete([]byte("b")); err != nil {
		t.Fatalf("Delete(b) error = %v", err)
	}

	s1 := db.Stats()
	if s1.LiveKeys != 1 {
		t.Fatalf("LiveKeys = %d, want 1", s1.LiveKeys)
	}
	if s1.Sets != 3 || s1.Gets != 2 || s1.Deletes != 1 {
		t.Fatalf("counters = (sets=%d gets=%d deletes=%d), want (3, 2, 1)", s1.Sets, s1.Gets, s1.Deletes)
	}
	wantPayload := s1.FileSizeBytes - logHeaderSize
	wantBloat := float64(s1.DeadBytes) / float64(wantPayload)
	if s1.DeadBytes <= 0 || math.Abs(s1.BloatRatio-wantBloat) > 1e-9 {
		t.Fatalf("dead=%d bloat=%f, want >0 and %f", s1.DeadBytes, s1.BloatRatio, wantBloat)
	}

	// Compact and verify diff via Sub().
	if err := db.Compact(); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if _, _, err := db.Get([]byte("a")); err != nil {
		t.Fatalf("post-compact Get(a) error = %v", err)
	}

	s2 := db.Stats()
	if s2.DeadBytes != 0 || s2.BloatRatio != 0 || s2.CompactionsCompleted != 1 {
		t.Fatalf("post-compact stats = %+v", s2)
	}
	if s2.LastBytesBeforeCompact != s1.FileSizeBytes || s2.LastBytesAfterCompact != s2.FileSizeBytes {
		t.Fatalf("compact before/after = (%d, %d), want (%d, %d)",
			s2.LastBytesBeforeCompact, s2.LastBytesAfterCompact, s1.FileSizeBytes, s2.FileSizeBytes)
	}

	delta := s2.Sub(s1)
	if delta.Gets != 1 || delta.Sets != 0 || delta.Deletes != 0 || delta.CompactionsCompleted != 1 {
		t.Fatalf("Sub() delta counters = %+v, want gets=1 sets=0 deletes=0 compactions=1", delta)
	}
	// Instantaneous gauges must reflect s2, not be subtracted.
	if delta.LiveKeys != s2.LiveKeys || delta.FileSizeBytes != s2.FileSizeBytes || delta.LiveBytes != s2.LiveBytes {
		t.Fatalf("Sub() altered instantaneous gauges: got %+v, want gauges from %+v", delta, s2)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// Append a partial tail and verify reopen recovery stats.
	appendRecoveryBytes(t, path, []byte{0x00, 0x01})
	reopened := openTestDB(t, path)
	defer reopened.Close()

	sr := reopened.Stats()
	if sr.RecoveryRecordsScanned != 1 || sr.RecoveryBytesTruncated != 2 {
		t.Fatalf("recovery stats = (scanned=%d truncated=%d), want (1, 2)",
			sr.RecoveryRecordsScanned, sr.RecoveryBytesTruncated)
	}
}

// Frame bytes are reclaimable because an uncontended compaction rewrites the
// live individual records without their original batch envelope.
func TestBatchFrameAccountingAcrossRecoveryAndCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "batch-stats.log")
	db := openTestDB(t, path)
	batch := NewWriteBatch()
	batch.Set([]byte("one"), []byte("1"))
	batch.Set([]byte("two"), []byte("22"))
	if err := db.Write(batch); err != nil {
		t.Fatal(err)
	}
	before := db.Stats()
	wantDead := int64(batchFrameHeaderSize + batchFrameFooterSize)
	if before.DeadBytes != wantDead {
		t.Fatalf("dead=%d, want frame overhead=%d", before.DeadBytes, wantDead)
	}
	if before.LiveKeys != 2 || before.LiveBytes+before.DeadBytes != before.FileSizeBytes-logHeaderSize {
		t.Fatalf("inconsistent stats: %+v", before)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openTestDB(t, path)
	recovered := db.Stats()
	if recovered.FileSizeBytes != before.FileSizeBytes || recovered.LiveBytes != before.LiveBytes || recovered.DeadBytes != before.DeadBytes || recovered.BloatRatio != before.BloatRatio {
		t.Fatalf("stats changed on recovery: before=%+v after=%+v", before, recovered)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	after := db.Stats()
	if after.DeadBytes != 0 || after.FileSizeBytes != before.FileSizeBytes-before.DeadBytes || after.LiveBytes != before.LiveBytes {
		t.Fatalf("unexpected reclaim: before=%+v after=%+v", before, after)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = openTestDB(t, path)
	defer db.Close()
	for _, item := range []struct{ key, value string }{{"one", "1"}, {"two", "22"}} {
		value, ok, err := db.Get([]byte(item.key))
		if err != nil || !ok || string(value) != item.value {
			t.Fatalf("%s: %q %v %v", item.key, value, ok, err)
		}
	}
}
