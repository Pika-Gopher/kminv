//go:build linux

package kminv

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// TestCacheLayoutComparison constructs a randomly ordered log, warms the
// sketch with a Zipfian trace, and compares that log with its compacted layout.
// It is opt-in: the 8 GiB default needs approximately 16 GiB of free space.
func TestCacheLayoutComparison(t *testing.T) {
	if os.Getenv("KMINV_CACHE_COMPARE") != "1" {
		t.Skip("set KMINV_CACHE_COMPARE=1")
	}
	mib := 8192
	if s := os.Getenv("KMINV_CACHE_MIB"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 16 || n > 16384 {
			t.Fatal("KMINV_CACHE_MIB must be 16..16384")
		}
		mib = n
	}
	const valueSize = 64 << 10
	count := mib * (1 << 20) / valueSize
	key := func(i int) []byte { return []byte(fmt.Sprintf("key-%08d", i)) }
	path := filepath.Join(t.TempDir(), "data.log")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	bw := bufio.NewWriterSize(f, 1<<20)
	var header [logHeaderSize]byte
	copy(header[:8], logMagic)
	binary.BigEndian.PutUint32(header[8:], logVersion)
	if _, err := bw.Write(header[:]); err != nil {
		t.Fatal(err)
	}
	order := rand.New(rand.NewSource(7)).Perm(count)
	value := make([]byte, valueSize)
	for _, i := range order {
		binary.BigEndian.PutUint64(value[:8], uint64(i))
		record, err := encodeRecord(Record{Op: OpSet, Key: key(i), Value: value})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := bw.Write(record); err != nil {
			t.Fatal(err)
		}
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	t.Logf("dataset=%d bytes keys=%d value=%d", db.Stats().FileSizeBytes, count, valueSize)
	makeTrace := func(seed int64, n int) []int {
		r := rand.New(rand.NewSource(seed))
		z := rand.NewZipf(r, 1.1, 1, uint64(count-1))
		trace := make([]int, n)
		for i := range trace {
			trace[i] = int(z.Uint64())
		}
		return trace
	}
	training, trace := makeTrace(11, 50000), makeTrace(23, 20000)
	for _, i := range training {
		if _, ok, err := db.Get(key(i)); err != nil || !ok {
			t.Fatalf("training read %d: %v", i, err)
		}
	}
	// Keep the original inode alive when compaction atomically replaces path.
	baselinePath := filepath.Join(filepath.Dir(path), "baseline.log")
	if err := os.Link(path, baselinePath); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	t.Logf("heat-packed compaction=%s", time.Since(start))
	baseline, err := Open(baselinePath)
	if err != nil {
		t.Fatal(err)
	}
	defer baseline.Close()
	for _, i := range training {
		baseline.heat.record(key(i))
	}
	baseline.gets.Store(int64(len(training)))
	run := func(label string, target *DB) {
		file := target.log.file.(*os.File)
		if err := unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED); err != nil {
			t.Fatal(err)
		}
		before := processReadBytes(t)
		vmBefore := pagingCounters(t)
		latencies := make([]time.Duration, len(trace))
		start := time.Now()
		for j, i := range trace {
			at := time.Now()
			value, ok, err := target.Get(key(i))
			latencies[j] = time.Since(at)
			if err != nil || !ok || len(value) != valueSize || binary.BigEndian.Uint64(value[:8]) != uint64(i) {
				t.Fatalf("read %d: present=%t error=%v", i, ok, err)
			}
		}
		elapsed := time.Since(start)
		diskBytes := processReadBytes(t) - before
		vmAfter := pagingCounters(t)
		sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
		t.Logf("%s: reads=%d elapsed=%s ops/s=%.0f p50=%s p95=%s p99=%s process_read_bytes=%d system_swap_in_pages=%d system_swap_out_pages=%d", label, len(trace), elapsed, float64(len(trace))/elapsed.Seconds(), latencies[len(trace)/2], latencies[len(trace)*95/100], latencies[len(trace)*99/100], diskBytes, vmAfter[0]-vmBefore[0], vmAfter[1]-vmBefore[1])
	}
	run("random-1", baseline)
	run("heat-packed-1", db)
	run("heat-packed-2", db)
	run("random-2", baseline)
}

func pagingCounters(t *testing.T) [2]uint64 {
	t.Helper()
	data, err := os.ReadFile("/proc/vmstat")
	if err != nil {
		t.Fatal(err)
	}
	var result [2]uint64
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		var i int
		switch fields[0] {
		case "pswpin":
			i = 0
		case "pswpout":
			i = 1
		default:
			continue
		}
		result[i], err = strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
	}
	return result
}

func processReadBytes(t *testing.T) uint64 {
	t.Helper()
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "read_bytes:") {
			n, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(line, "read_bytes:")), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
	}
	t.Fatal("read_bytes missing from /proc/self/io")
	return 0
}
