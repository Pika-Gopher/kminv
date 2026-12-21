//go:build linux

package peerbench

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestLargeZipf is opt-in: its default dataset exceeds 7 GiB and compaction
// requires a second copy. Run engines sequentially and monitor physical host
// disk space. WSL guest read_bytes and cache behavior do not prove physical I/O.
func TestLargeZipf(t *testing.T) {
	if os.Getenv("KMINV_LARGE_ZIPF") != "1" {
		t.Skip("set KMINV_LARGE_ZIPF=1")
	}
	getInt := func(name string, fallback, min, max int) int {
		raw := os.Getenv(name)
		if raw == "" {
			return fallback
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v < min || v > max {
			t.Fatalf("%s must be %d..%d", name, min, max)
		}
		return v
	}
	mib := getInt("KMINV_LARGE_MIB", 7424, 16, 8192)
	perWorker := getInt("KMINV_LARGE_OPS_PER_WORKER", 10000, 10, 1000000)
	warmup := getInt("KMINV_LARGE_WARMUP", 10000, 1, 1000000)
	workers := getInt("KMINV_LARGE_WORKERS", 4, 1, 32)
	engine := os.Getenv("KMINV_LARGE_ENGINE")
	if engine == "" {
		engine = "kminv"
	}
	const valueSize = 64 << 10
	count := mib * (1 << 20) / valueSize
	fmt.Printf("CONFIG engine=%s logical_mib=%d keys=%d value_bytes=%d zipf_s=1.1 zipf_v=1 workers=%d operations_per_worker=%d warmup=%d\n", engine, mib, count, valueSize, workers, perWorker, warmup)
	root := t.TempDir()
	db, err := openStore(engine, root)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if db != nil {
			if err := db.close(); err != nil {
				t.Errorf("close: %v", err)
			}
		}
	}()
	key := func(i int) []byte { return []byte(fmt.Sprintf("key-%08d", i)) }
	template := make([]byte, valueSize)
	if _, err := rand.New(rand.NewSource(42)).Read(template); err != nil {
		t.Fatal(err)
	}
	value := append([]byte(nil), template...)
	order := rand.New(rand.NewSource(7)).Perm(count)
	started := time.Now()
	for j, id := range order {
		binary.BigEndian.PutUint64(value[:8], uint64(id))
		if err := db.put(key(id), value); err != nil {
			t.Fatalf("load %d: %v", j, err)
		}
		if (j+1)%16384 == 0 {
			fmt.Printf("LOAD_PROGRESS engine=%s completed=%d/%d elapsed=%s\n", engine, j+1, count, time.Since(started).Round(time.Millisecond))
		}
	}
	fmt.Printf("LOAD engine=%s operations=%d duration=%s logical_bytes=%d\n", engine, count, time.Since(started), int64(count)*valueSize)
	printScaleMemory("after_load")
	printScaleStorage(t, db, root, "after_load")
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	started = time.Now()
	db, err = openStore(engine, root)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("REOPEN engine=%s duration=%s\n", engine, time.Since(started))
	printScaleMemory("after_reopen")
	check := func(id int, got []byte) error {
		if len(got) != valueSize || binary.BigEndian.Uint64(got[:8]) != uint64(id) || !bytes.Equal(got[8:], template[8:]) {
			return fmt.Errorf("key %d returned invalid value", id)
		}
		return nil
	}
	r := rand.New(rand.NewSource(11))
	z := rand.NewZipf(r, 1.1, 1, uint64(count-1))
	started = time.Now()
	warmKeys := make(map[int]struct{})
	for i := 0; i < warmup; i++ {
		id := int(z.Uint64())
		warmKeys[id] = struct{}{}
		got, err := db.get(key(id))
		if err != nil {
			t.Fatal(err)
		}
		if err := check(id, got); err != nil {
			t.Fatal(err)
		}
	}
	fmt.Printf("WARMUP operations=%d distinct_keys=%d duration=%s\n", warmup, len(warmKeys), time.Since(started))
	printScaleMemory("after_warmup")
	type result struct {
		reads, writes []int64
		keys          map[int]struct{}
		err           error
	}
	runFixed := func(label string, writePercent int) {
		results := make([]result, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(workers)
		ioBefore := scaleIOBytes(t)
		started := time.Now()
		for id := 0; id < workers; id++ {
			go func(id int) {
				defer wg.Done()
				r := rand.New(rand.NewSource(int64(100 + id)))
				z := rand.NewZipf(r, 1.1, 1, uint64(count-1))
				v := append([]byte(nil), template...)
				local := result{keys: make(map[int]struct{})}
				<-start
				for i := 0; i < perWorker; i++ {
					n := int(z.Uint64())
					local.keys[n] = struct{}{}
					isWrite := r.Intn(100) < writePercent
					at := time.Now()
					if isWrite {
						binary.BigEndian.PutUint64(v[:8], uint64(n))
						local.err = db.put(key(n), v)
						local.writes = append(local.writes, time.Since(at).Nanoseconds())
					} else {
						var got []byte
						got, local.err = db.get(key(n))
						local.reads = append(local.reads, time.Since(at).Nanoseconds())
						if local.err == nil {
							local.err = check(n, got)
						}
					}
					if local.err != nil {
						break
					}
				}
				results[id] = local
			}(id)
		}
		close(start)
		wg.Wait()
		elapsed := time.Since(started)
		ioAfter := scaleIOBytes(t)
		var reads, writes []int64
		distinct := make(map[int]struct{})
		for _, r := range results {
			if r.err != nil {
				t.Fatal(r.err)
			}
			reads = append(reads, r.reads...)
			writes = append(writes, r.writes...)
			for key := range r.keys {
				distinct[key] = struct{}{}
			}
		}
		fmt.Printf("%s operations=%d distinct_keys=%d duration=%s ops_per_sec=%.1f guest_read_bytes=%d guest_write_bytes=%d\n", label, len(reads)+len(writes), len(distinct), elapsed, float64(len(reads)+len(writes))/elapsed.Seconds(), ioAfter[0]-ioBefore[0], ioAfter[1]-ioBefore[1])
		printScaleLatency(label+"_GET", reads)
		printScaleLatency(label+"_SET", writes)
		printScaleMemory("after_" + label)
	}
	runFixed("ZIPF_READ", 0)
	runFixed("ZIPF_MIXED_95_5", 5)
	printScaleStorage(t, db, root, "after_mixed")
	if engine != "kminv" {
		fmt.Printf("COMPACTION skipped=peer_api_not_comparable\n")
		return
	}
	km, ok := db.(kmStore)
	if !ok {
		t.Fatal("unexpected kminv adapter")
	}
	// Limit foreground load during compaction so delta growth is bounded.
	stop := make(chan struct{})
	results := make([]result, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for id := 0; id < workers; id++ {
		go func(id int) {
			defer wg.Done()
			r := rand.New(rand.NewSource(int64(500 + id)))
			z := rand.NewZipf(r, 1.1, 1, uint64(count-1))
			v := append([]byte(nil), template...)
			local := result{}
			for {
				select {
				case <-stop:
					results[id] = local
					return
				default:
				}
				n := int(z.Uint64())
				isWrite := r.Intn(100) < 5
				at := time.Now()
				if isWrite {
					binary.BigEndian.PutUint64(v[:8], uint64(n))
					local.err = db.put(key(n), v)
					local.writes = append(local.writes, time.Since(at).Nanoseconds())
				} else {
					var got []byte
					got, local.err = db.get(key(n))
					local.reads = append(local.reads, time.Since(at).Nanoseconds())
					if local.err == nil {
						local.err = check(n, got)
					}
				}
				if local.err != nil {
					results[id] = local
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}(id)
	}
	fmt.Printf("COMPACTION_START engine=%s foreground_workers=%d think_time_ms=20\n", engine, workers)
	started = time.Now()
	compactErr := km.db.Compact()
	elapsed := time.Since(started)
	close(stop)
	wg.Wait()
	if compactErr != nil {
		t.Fatalf("compact: %v", compactErr)
	}
	var reads, writes []int64
	for _, r := range results {
		if r.err != nil {
			t.Fatal(r.err)
		}
		reads = append(reads, r.reads...)
		writes = append(writes, r.writes...)
	}
	fmt.Printf("COMPACTION duration=%s foreground_operations=%d\n", elapsed, len(reads)+len(writes))
	printScaleLatency("COMPACTION_GET", reads)
	printScaleLatency("COMPACTION_SET", writes)
	printScaleMemory("after_compaction")
	printScaleStorage(t, db, root, "after_compaction")
	if err := db.close(); err != nil {
		t.Fatal(err)
	}
	db = nil
	started = time.Now()
	db, err = openStore(engine, root)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Printf("REOPEN_AFTER_COMPACTION duration=%s\n", time.Since(started))
	for _, id := range []int{0, count / 4, count / 2, count - 1} {
		got, err := db.get(key(id))
		if err != nil {
			t.Fatal(err)
		}
		if err := check(id, got); err != nil {
			t.Fatal(err)
		}
	}
}

func printScaleLatency(label string, samples []int64) {
	if len(samples) == 0 {
		fmt.Printf("%s n=0\n", label)
		return
	}
	slices.Sort(samples)
	p := func(n int) time.Duration { return time.Duration(samples[(len(samples)-1)*n/100]) }
	fmt.Printf("%s n=%d p50=%s p95=%s p99=%s max=%s percentile_sample_small=%t\n", label, len(samples), p(50), p(95), p(99), time.Duration(samples[len(samples)-1]), len(samples) < 100)
}

func printScaleMemory(label string) {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	data, _ := os.ReadFile("/proc/self/status")
	var rss, hwm string
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, "VmRSS:") {
			rss = strings.TrimSpace(strings.TrimPrefix(line, "VmRSS:"))
		}
		if strings.HasPrefix(line, "VmHWM:") {
			hwm = strings.TrimSpace(strings.TrimPrefix(line, "VmHWM:"))
		}
	}
	mem, _ := os.ReadFile("/proc/meminfo")
	vm, _ := os.ReadFile("/proc/vmstat")
	var available, swapFree, swapIn, swapOut string
	for _, line := range strings.Split(string(mem), "\n") {
		if strings.HasPrefix(line, "MemAvailable:") {
			available = strings.TrimSpace(strings.TrimPrefix(line, "MemAvailable:"))
		}
		if strings.HasPrefix(line, "SwapFree:") {
			swapFree = strings.TrimSpace(strings.TrimPrefix(line, "SwapFree:"))
		}
	}
	for _, line := range strings.Split(string(vm), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		if fields[0] == "pswpin" {
			swapIn = fields[1]
		}
		if fields[0] == "pswpout" {
			swapOut = fields[1]
		}
	}
	fmt.Printf("MEM phase=%s heap_alloc_bytes=%d rss=%q peak_rss=%q guest_mem_available=%q guest_swap_free=%q guest_swapin_pages=%s guest_swapout_pages=%s\n", label, m.HeapAlloc, rss, hwm, available, swapFree, swapIn, swapOut)
}

func scaleIOBytes(t *testing.T) [2]uint64 {
	t.Helper()
	data, err := os.ReadFile("/proc/self/io")
	if err != nil {
		t.Fatal(err)
	}
	var result [2]uint64
	var found [2]bool
	for _, line := range strings.Split(string(data), "\n") {
		f := strings.Fields(line)
		if len(f) != 2 {
			continue
		}
		var idx int
		switch f[0] {
		case "read_bytes:":
			idx = 0
		case "write_bytes:":
			idx = 1
		default:
			continue
		}
		n, err := strconv.ParseUint(f[1], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		result[idx] = n
		found[idx] = true
	}
	if !found[0] || !found[1] {
		t.Fatal("missing process I/O counters")
	}
	return result
}

// Storage sizes describe database files, not WSL host physical allocation.
func printScaleStorage(t *testing.T, db store, root, phase string) {
	t.Helper()
	var apparent, allocated int64
	err := filepath.WalkDir(root, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		apparent += info.Size()
		if stat, ok := info.Sys().(*syscall.Stat_t); ok {
			allocated += stat.Blocks * 512
		}
		return nil
	})
	if err != nil {
		t.Fatalf("storage size: %v", err)
	}
	if km, ok := db.(kmStore); ok {
		stats := km.db.Stats()
		fmt.Printf("STORAGE phase=%s apparent_bytes=%d guest_allocated_bytes=%d log_bytes=%d live_bytes=%d dead_bytes=%d bloat=%.6f\n", phase, apparent, allocated, stats.FileSizeBytes, stats.LiveBytes, stats.DeadBytes, stats.BloatRatio)
		return
	}
	fmt.Printf("STORAGE phase=%s apparent_bytes=%d guest_allocated_bytes=%d\n", phase, apparent, allocated)
}
