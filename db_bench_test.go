package kminv

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	benchmarkKeySize   = 16
	benchmarkValueSize = 256
)

func BenchmarkDBSet(b *testing.B) {
	db, key, value := openBenchmarkDB(b, 1, benchmarkValueSize)
	defer db.Close()

	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		info, err := db.log.file.Stat()
		if err != nil {
			b.Fatal(err)
		}
		previousEnd := info.Size()
		previousEntry := db.index[string(key)]
		previousLiveBytes := db.liveBytes
		b.StartTimer()

		if err := db.Set(key, value); err != nil {
			b.StopTimer()
			b.Fatal(err)
		}

		b.StopTimer()
		if err := db.log.truncate(previousEnd); err != nil {
			b.Fatal(err)
		}
		if err := db.log.sync(); err != nil {
			b.Fatal(err)
		}
		db.index[string(key)] = previousEntry
		db.liveBytes = previousLiveBytes
		db.fileSize = previousEnd
		b.StartTimer()
	}
}

func BenchmarkDBGetExisting(b *testing.B) {
	db, key, _ := openBenchmarkDB(b, 1, benchmarkValueSize)
	defer db.Close()

	b.ReportAllocs()
	for b.Loop() {
		value, ok, err := db.Get(key)
		if err != nil {
			b.Fatal(err)
		}
		if !ok || len(value) != benchmarkValueSize {
			b.Fatalf("Get() = (%d bytes, %t), want (%d bytes, true)", len(value), ok, benchmarkValueSize)
		}
	}
}

func BenchmarkDBGetParallel(b *testing.B) {
	db, key, _ := openBenchmarkDB(b, 1000, benchmarkValueSize)
	defer db.Close()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_, ok, err := db.Get(key)
			if err != nil || !ok {
				b.Errorf("Get failed: present=%t err=%v", ok, err)
				return
			}
		}
	})
}

func BenchmarkDBGetMissing(b *testing.B) {
	db, _, _ := openBenchmarkDB(b, 1, benchmarkValueSize)
	defer db.Close()
	missingKey := []byte("missing-key-0000")

	b.ReportAllocs()
	for b.Loop() {
		value, ok, err := db.Get(missingKey)
		if err != nil {
			b.Fatal(err)
		}
		if ok || value != nil {
			b.Fatalf("Get() = (%v, %t), want (nil, false)", value, ok)
		}
	}
}

func BenchmarkDBDeleteExisting(b *testing.B) {
	db, key, _ := openBenchmarkDB(b, 1, benchmarkValueSize)
	defer db.Close()

	b.ReportAllocs()
	for b.Loop() {
		b.StopTimer()
		info, err := db.log.file.Stat()
		if err != nil {
			b.Fatal(err)
		}
		previousEnd := info.Size()
		previousEntry := db.index[string(key)]
		previousLiveBytes := db.liveBytes
		b.StartTimer()

		if err := db.Delete(key); err != nil {
			b.StopTimer()
			b.Fatal(err)
		}

		b.StopTimer()
		if err := db.log.truncate(previousEnd); err != nil {
			b.Fatal(err)
		}
		if err := db.log.sync(); err != nil {
			b.Fatal(err)
		}
		db.index[string(key)] = previousEntry
		db.liveBytes = previousLiveBytes
		db.fileSize = previousEnd
		b.StartTimer()
	}
}

func BenchmarkDBGetScaling(b *testing.B) {
	for _, count := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("%d-keys", count), func(b *testing.B) {
			db, _, _ := openBenchmarkDB(b, count, benchmarkValueSize)
			defer db.Close()
			keys := benchmarkKeys(count)

			b.ReportAllocs()
			i := 0
			for b.Loop() {
				value, ok, err := db.Get(keys[i%len(keys)])
				if err != nil {
					b.Fatal(err)
				}
				if !ok || len(value) != benchmarkValueSize {
					b.Fatalf("Get() = (%d bytes, %t), want (%d bytes, true)", len(value), ok, benchmarkValueSize)
				}
				i++
			}
		})
	}
}

func BenchmarkDBGetValueSizes(b *testing.B) {
	for _, valSize := range []int{64, 4096} {
		for _, count := range []int{1_000, 10_000, 100_000} {
			b.Run(fmt.Sprintf("%dB/%d-keys", valSize, count), func(b *testing.B) {
				db, _, _ := openBenchmarkDB(b, count, valSize)
				defer db.Close()
				keys := benchmarkKeys(count)

				b.ReportAllocs()
				i := 0
				for b.Loop() {
					value, ok, err := db.Get(keys[i%len(keys)])
					if err != nil {
						b.Fatal(err)
					}
					if !ok || len(value) != valSize {
						b.Fatalf("Get() = (%d bytes, %t), want (%d bytes, true)", len(value), ok, valSize)
					}
					i++
				}
			})
		}
	}
}

func BenchmarkDBIndexHeapPerKey(b *testing.B) {
	for _, count := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("%d-keys", count), func(b *testing.B) {
			path := createBenchmarkFixture(b, count, benchmarkValueSize, 0)
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			db, err := Open(path)
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			runtime.GC()
			runtime.ReadMemStats(&after)
			hold := db
			runtime.KeepAlive(hold)
			delta := int64(after.HeapAlloc) - int64(before.HeapAlloc)
			if delta < 0 {
				delta = 0
			}

			for b.Loop() {
				runtime.KeepAlive(hold)
			}
			b.ReportMetric(float64(delta)/float64(count), "heap-bytes/key")
			b.ReportMetric(float64(len(db.index)), "index-keys")
		})
	}
}

func BenchmarkDBOpen(b *testing.B) {
	for _, count := range []int{1_000, 10_000, 100_000} {
		b.Run(fmt.Sprintf("%d-keys", count), func(b *testing.B) {
			path := createBenchmarkFixture(b, count, benchmarkValueSize, 0)

			b.ReportAllocs()
			for b.Loop() {
				db, err := Open(path)
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
		})
	}
}

func BenchmarkDBOpenDeadBytesSweep(b *testing.B) {
	const liveKeys = 10_000
	cases := []struct {
		name           string
		overwritesEach int
	}{
		{name: "0pct-dead", overwritesEach: 0},
		{name: "50pct-dead", overwritesEach: 1},
		{name: "80pct-dead", overwritesEach: 4},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			path := createBenchmarkFixture(b, liveKeys, benchmarkValueSize, tc.overwritesEach)
			var lastStats Stats

			b.ReportAllocs()
			for b.Loop() {
				db, err := Open(path)
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				lastStats = db.Stats()
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			reportDiskMetrics(b, lastStats)
		})
	}
}

func BenchmarkDBOverwriteHotKeyChurn(b *testing.B) {
	const totalKeys = 1_000
	const hotKeys = 20
	const overwritesPerHotKey = 500

	buildHotChurnLog := func(b *testing.B, compact bool) string {
		b.Helper()
		path := createBenchmarkFixture(b, totalKeys, benchmarkValueSize, 0)
		log, err := openLog(path)
		if err != nil {
			b.Fatal(err)
		}
		keys := benchmarkKeys(hotKeys)
		value := bytes.Repeat([]byte{'h'}, benchmarkValueSize)
		for round := 0; round < overwritesPerHotKey; round++ {
			for _, k := range keys {
				data, err := encodeRecord(Record{Op: OpSet, Key: k, Value: value})
				if err != nil {
					_ = log.close()
					b.Fatal(err)
				}
				if _, err := log.appendRecord(data); err != nil {
					_ = log.close()
					b.Fatal(err)
				}
			}
		}
		if err := log.sync(); err != nil {
			_ = log.close()
			b.Fatal(err)
		}
		if err := log.close(); err != nil {
			b.Fatal(err)
		}
		if compact {
			db, err := Open(path)
			if err != nil {
				b.Fatal(err)
			}
			if err := db.Compact(); err != nil {
				_ = db.Close()
				b.Fatal(err)
			}
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
		}
		return path
	}

	for _, tc := range []struct {
		name    string
		compact bool
	}{
		{name: "before-compact", compact: false},
		{name: "after-compact", compact: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			path := buildHotChurnLog(b, tc.compact)
			var lastStats Stats

			b.ReportAllocs()
			for b.Loop() {
				db, err := Open(path)
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				lastStats = db.Stats()
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			reportDiskMetrics(b, lastStats)
		})
	}
}

func BenchmarkDBDeleteHeavyOpen(b *testing.B) {
	const totalKeys = 10_000
	const deleteCount = 8_000

	buildDeleteHeavyLog := func(b *testing.B, compact bool) string {
		b.Helper()
		path := createBenchmarkFixture(b, totalKeys, benchmarkValueSize, 0)
		log, err := openLog(path)
		if err != nil {
			b.Fatal(err)
		}
		keys := benchmarkKeys(deleteCount)
		for _, k := range keys {
			data, err := encodeRecord(Record{Op: OpDelete, Key: k})
			if err != nil {
				_ = log.close()
				b.Fatal(err)
			}
			if _, err := log.appendRecord(data); err != nil {
				_ = log.close()
				b.Fatal(err)
			}
		}
		if err := log.sync(); err != nil {
			_ = log.close()
			b.Fatal(err)
		}
		if err := log.close(); err != nil {
			b.Fatal(err)
		}
		if compact {
			db, err := Open(path)
			if err != nil {
				b.Fatal(err)
			}
			if err := db.Compact(); err != nil {
				_ = db.Close()
				b.Fatal(err)
			}
			if err := db.Close(); err != nil {
				b.Fatal(err)
			}
		}
		return path
	}

	for _, tc := range []struct {
		name    string
		compact bool
	}{
		{name: "before-compact", compact: false},
		{name: "after-compact", compact: true},
	} {
		b.Run(tc.name, func(b *testing.B) {
			path := buildDeleteHeavyLog(b, tc.compact)
			var lastStats Stats

			b.ReportAllocs()
			for b.Loop() {
				db, err := Open(path)
				if err != nil {
					b.Fatal(err)
				}
				b.StopTimer()
				lastStats = db.Stats()
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
				b.StartTimer()
			}
			reportDiskMetrics(b, lastStats)
		})
	}
}

func BenchmarkDBMixedWorkload(b *testing.B) {
	const keyCount = 1_000
	cases := []struct {
		name    string
		readPct int
		zipfian bool
	}{
		{name: "80r-20w/uniform", readPct: 80, zipfian: false},
		{name: "80r-20w/zipf", readPct: 80, zipfian: true},
		{name: "95r-5w/uniform", readPct: 95, zipfian: false},
		{name: "95r-5w/zipf", readPct: 95, zipfian: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			db, _, value := openBenchmarkDB(b, keyCount, benchmarkValueSize)
			defer db.Close()
			keys := benchmarkKeys(keyCount)

			rng := rand.New(rand.NewPCG(42, 2026))
			zipf := rand.NewZipf(rng, 1.1, 1.0, uint64(keyCount-1))
			latencies := make([]time.Duration, 0, 1024)

			b.ReportAllocs()
			for b.Loop() {
				var idx int
				if tc.zipfian {
					idx = int(zipf.Uint64())
				} else {
					idx = rng.IntN(keyCount)
				}
				isRead := rng.IntN(100) < tc.readPct

				opStart := time.Now()
				if isRead {
					if _, ok, err := db.Get(keys[idx]); err != nil || !ok {
						b.Fatalf("Get() = (%t, %v), want (true, nil)", ok, err)
					}
				} else {
					if err := db.Set(keys[idx], value); err != nil {
						b.Fatal(err)
					}
				}
				latencies = append(latencies, time.Since(opStart))
			}
			reportPercentiles(b, latencies)
			reportDiskMetrics(b, db.Stats())
		})
	}
}

func BenchmarkDBCompact(b *testing.B) {
	for _, liveKeys := range []int{10_000, 50_000, 100_000} {
		b.Run(fmt.Sprintf("%d-live-50pct-bloat", liveKeys), func(b *testing.B) {
			srcPath := createBenchmarkFixture(b, liveKeys, benchmarkValueSize, 1)
			workDir := b.TempDir()
			var lastStats Stats
			iter := 0

			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				iter++
				workPath := filepath.Join(workDir, fmt.Sprintf("compact-%d.log", iter))
				copyFileForBench(b, srcPath, workPath)
				db, err := Open(workPath)
				if err != nil {
					b.Fatal(err)
				}
				b.StartTimer()

				if err := db.Compact(); err != nil {
					b.StopTimer()
					_ = db.Close()
					b.Fatal(err)
				}

				b.StopTimer()
				lastStats = db.Stats()
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
				_ = os.Remove(workPath)
				_ = os.Remove(workPath + ".lock")
				b.StartTimer()
			}

			reclaimedMB := float64(lastStats.LastBytesBeforeCompact-lastStats.LastBytesAfterCompact) / (1024 * 1024)
			b.ReportMetric(reclaimedMB, "MB-reclaimed")
			reportDiskMetrics(b, lastStats)
		})
	}
}

func reportDiskMetrics(b *testing.B, s Stats) {
	b.Helper()
	b.ReportMetric(float64(s.FileSizeBytes)/(1024*1024), "MB-disk")
	b.ReportMetric(s.BloatRatio*100, "%-bloat")
}

func reportPercentiles(b *testing.B, samples []time.Duration) {
	b.Helper()
	if len(samples) == 0 {
		return
	}
	slices.Sort(samples)
	pct := func(p int) float64 {
		idx := (len(samples) - 1) * p / 100
		return float64(samples[idx].Nanoseconds()) / 1000.0
	}
	b.ReportMetric(pct(50), "p50-us")
	b.ReportMetric(pct(95), "p95-us")
	b.ReportMetric(pct(99), "p99-us")
}

func copyFileForBench(b *testing.B, src, dst string) {
	b.Helper()
	in, err := os.Open(src)
	if err != nil {
		b.Fatal(err)
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		b.Fatal(err)
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		b.Fatal(err)
	}
	if err := out.Close(); err != nil {
		b.Fatal(err)
	}
}

func openBenchmarkDB(b *testing.B, count, valueSize int) (*DB, []byte, []byte) {
	b.Helper()
	path := createBenchmarkFixture(b, count, valueSize, 0)
	db, err := Open(path)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		_ = db.Close()
	})
	key := benchmarkKeys(1)[0]
	value := bytes.Repeat([]byte{'v'}, valueSize)
	return db, key, value
}

func createBenchmarkFixture(b *testing.B, count, valueSize, overwritesEach int) string {
	b.Helper()
	dir := b.TempDir()
	path := filepath.Join(dir, "benchmark.log")
	log, err := openLog(path)
	if err != nil {
		b.Fatal(err)
	}
	keys := benchmarkKeys(count)
	value := bytes.Repeat([]byte{'v'}, valueSize)
	rounds := 1 + overwritesEach
	for r := 0; r < rounds; r++ {
		for _, key := range keys {
			data, err := encodeRecord(Record{Op: OpSet, Key: key, Value: value})
			if err != nil {
				_ = log.close()
				b.Fatal(err)
			}
			if _, err := log.appendRecord(data); err != nil {
				_ = log.close()
				b.Fatal(err)
			}
		}
	}
	if err := log.sync(); err != nil {
		_ = log.close()
		b.Fatal(err)
	}
	if err := log.close(); err != nil {
		b.Fatal(err)
	}
	return path
}

func benchmarkKeys(count int) [][]byte {
	keys := make([][]byte, count)
	for i := range keys {
		keys[i] = []byte(fmt.Sprintf("key-%0*d", benchmarkKeySize-len("key-"), i))
	}
	return keys
}

// BenchmarkConcurrentDurableSet measures concurrent synchronous writes. Each
// worker uses a separate key and every successful Set retains its durability
// guarantee. The sync count makes commit coalescing visible.
func BenchmarkConcurrentDurableSet(b *testing.B) {
	for _, workers := range []int{1, 2, 4, 8, 16} {
		b.Run(fmt.Sprintf("writers=%d", workers), func(b *testing.B) {
			db, err := Open(filepath.Join(b.TempDir(), "data.log"))
			if err != nil {
				b.Fatal(err)
			}
			defer db.Close()
			var syncCount atomic.Int64
			syncLog := db.syncLog
			db.syncLog = func() error { syncCount.Add(1); return syncLog() }
			value := make([]byte, 256)
			var wg sync.WaitGroup
			samples := make([][]int64, workers)
			start := make(chan struct{})
			errs := make(chan error, workers)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < workers; i++ {
				n := b.N / workers
				if i < b.N%workers {
					n++
				}
				wg.Add(1)
				go func(id, n int) {
					defer wg.Done()
					<-start
					key := []byte(fmt.Sprintf("writer-%d", id))
					local := make([]int64, 0, n)
					for j := 0; j < n; j++ {
						started := time.Now()
						err := db.Set(key, value)
						local = append(local, time.Since(started).Nanoseconds())
						if err != nil {
							errs <- err
							return
						}
					}
					samples[id] = local
				}(i, n)
			}
			close(start)
			wg.Wait()
			b.StopTimer()
			close(errs)
			for err := range errs {
				b.Error(err)
			}
			if b.N > 0 {
				b.ReportMetric(float64(syncCount.Load())/float64(b.N), "syncs/op")
				var all []int64
				for _, values := range samples {
					all = append(all, values...)
				}
				if len(all) > 0 {
					slices.Sort(all)
					for _, percentile := range []int{50, 95, 99} {
						index := (len(all) - 1) * percentile / 100
						b.ReportMetric(float64(all[index])/1000, fmt.Sprintf("p%d-us", percentile))
					}
				}
			}
		})
	}
}
