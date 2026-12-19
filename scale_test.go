package kminv

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// TestGigabyteCompaction is opt-in because it writes over 2 GiB and syncs every mutation. It checks real-sized records and reports elapsed times.
func TestGigabyteCompaction(t *testing.T) {
	if os.Getenv("KMINV_SCALE_TEST") != "1" {
		t.Skip("set KMINV_SCALE_TEST=1 to run the 1 GiB compaction test")
	}
	count := 1024
	if size := os.Getenv("KMINV_SCALE_MIB"); size != "" {
		var err error
		count, err = strconv.Atoi(size)
		if err != nil || count < 1 || count > 16384 {
			t.Fatal("KMINV_SCALE_MIB must be between 1 and 16384")
		}
	}
	path := filepath.Join(t.TempDir(), "data.log")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	value := make([]byte, 1<<20)
	start := time.Now()
	for i := 0; i < count; i++ {
		value[0] = byte(i)
		if err := db.Set([]byte(fmt.Sprintf("key-%04d", i)), value); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("created %d bytes in %s", db.Stats().FileSizeBytes, time.Since(start))
	start = time.Now()
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	t.Logf("compacted in %s", time.Since(start))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	start = time.Now()
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Logf("reopened in %s", time.Since(start))
	for _, i := range []int{0, count / 4, count / 2, count - 1} {
		got, ok, err := db.Get([]byte(fmt.Sprintf("key-%04d", i)))
		if err != nil || !ok || len(got) != len(value) || got[0] != byte(i) {
			t.Fatalf("key %d: length=%d present=%t error=%v", i, len(got), ok, err)
		}
	}
}
