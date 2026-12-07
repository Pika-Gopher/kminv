package kminv

import (
	"path/filepath"
	"testing"
)

func TestPackUnpackIndexEntry(t *testing.T) {
	tests := []struct {
		name   string
		offset int64
		size   uint32
	}{
		{name: "min valid record", offset: logHeaderSize, size: 17},
		{name: "max physical record", offset: 123456, size: 4 + maxRecordLength},
		{name: "max offset and size", offset: maxIndexOffset - 1, size: maxIndexSize - 1},
		{name: "zero values", offset: 0, size: 0},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			packed, err := packIndexEntry(tc.offset, tc.size)
			if err != nil {
				t.Fatalf("packIndexEntry(%d, %d) unexpected error: %v", tc.offset, tc.size, err)
			}
			gotOffset, gotSize := unpackIndexEntry(packed)
			if gotOffset != tc.offset || gotSize != tc.size {
				t.Fatalf("unpackIndexEntry() = (%d, %d), want (%d, %d)", gotOffset, gotSize, tc.offset, tc.size)
			}
		})
	}
}

func TestPackIndexEntryBounds(t *testing.T) {
	invalid := []struct {
		name   string
		offset int64
		size   uint32
	}{
		{name: "negative offset", offset: -1, size: 17},
		{name: "offset at 2^43", offset: maxIndexOffset, size: 17},
		{name: "size at 2^21", offset: logHeaderSize, size: maxIndexSize},
	}

	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := packIndexEntry(tc.offset, tc.size); err == nil {
				t.Fatalf("packIndexEntry(%d, %d) expected error, got nil", tc.offset, tc.size)
			}
		})
	}
}

func TestLiveAndDeadBytesAccounting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "accounting.log")
	db, err := Open(path)
	if err != nil {
		t.Fatalf("Open() error: %v", err)
	}

	recSize := func(k, v string) int64 { return int64(17 + len(k) + len(v)) }

	// 1. Insert key "a" -> "123"
	if err := db.Set([]byte("a"), []byte("123")); err != nil {
		t.Fatalf("Set(a) error: %v", err)
	}
	s1 := recSize("a", "123")
	if db.liveBytes != s1 || db.deadBytes() != 0 {
		t.Fatalf("after first Set: live=%d dead=%d, want live=%d dead=0", db.liveBytes, db.deadBytes(), s1)
	}

	// 2. Overwrite key "a" -> "1234567"
	if err := db.Set([]byte("a"), []byte("1234567")); err != nil {
		t.Fatalf("overwrite Set(a) error: %v", err)
	}
	s2 := recSize("a", "1234567")
	if db.liveBytes != s2 || db.deadBytes() != s1 {
		t.Fatalf("after overwrite: live=%d dead=%d, want live=%d dead=%d", db.liveBytes, db.deadBytes(), s2, s1)
	}

	// 3. Delete key "a"
	if err := db.Delete([]byte("a")); err != nil {
		t.Fatalf("Delete(a) error: %v", err)
	}
	sDel := recSize("a", "")
	wantDead := s1 + s2 + sDel
	if db.liveBytes != 0 || db.deadBytes() != wantDead {
		t.Fatalf("after Delete: live=%d dead=%d, want live=0 dead=%d", db.liveBytes, db.deadBytes(), wantDead)
	}

	if err := db.Close(); err != nil {
		t.Fatalf("Close() error: %v", err)
	}

	// 4. Reopen and verify recovery reproduces exact accounting & telemetry
	db2, err := Open(path)
	if err != nil {
		t.Fatalf("reopen Open() error: %v", err)
	}
	defer db2.Close()

	if db2.liveBytes != 0 || db2.deadBytes() != wantDead {
		t.Fatalf("after reopen: live=%d dead=%d, want live=0 dead=%d", db2.liveBytes, db2.deadBytes(), wantDead)
	}
	if db2.recoveryRecordsScanned != 3 || db2.recoveryBytesTruncated != 0 {
		t.Fatalf("recovery telemetry: scanned=%d truncated=%d, want scanned=3 truncated=0",
			db2.recoveryRecordsScanned, db2.recoveryBytesTruncated)
	}
}