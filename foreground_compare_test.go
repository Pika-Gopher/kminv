package kminv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

type diagnosticEvent struct {
	name       string
	start, end time.Time
}
type diagnosticFS struct {
	storageFS
	mu             sync.Mutex
	events         []diagnosticEvent
	syncEveryBytes int64
}

func (f *diagnosticFS) record(name string, fn func() error) error {
	start := time.Now()
	err := fn()
	end := time.Now()
	f.mu.Lock()
	f.events = append(f.events, diagnosticEvent{name, start, end})
	f.mu.Unlock()
	return err
}
func (f *diagnosticFS) OpenFile(name string, flag int, perm os.FileMode) (storageFile, error) {
	var file storageFile
	var err error
	_ = f.record("open "+filepath.Base(name), func() error { file, err = f.storageFS.OpenFile(name, flag, perm); return err })
	if err != nil || !strings.HasSuffix(name, ".compact") {
		return file, err
	}
	return &diagnosticFile{storageFile: file, fs: f}, nil
}
func (f *diagnosticFS) Rename(old, new string) error {
	return f.record("rename", func() error { return f.storageFS.Rename(old, new) })
}
func (f *diagnosticFS) SyncDir(dir string) error {
	return f.record("sync directory", func() error { return f.storageFS.SyncDir(dir) })
}

type diagnosticFile struct {
	storageFile
	fs             *diagnosticFS
	bytesSinceSync int64
	snapshotSynced bool
}

// This wrapper is test-only. Periodic syncs occur during pre-copy only; the
// compactor's normal snapshot sync marks the end of that phase.
func (f *diagnosticFile) WriteAt(p []byte, off int64) (int, error) {
	n, err := f.storageFile.WriteAt(p, off)
	if err != nil {
		return n, err
	}
	if !f.snapshotSynced && f.fs.syncEveryBytes > 0 {
		f.bytesSinceSync += int64(n)
		if f.bytesSinceSync >= f.fs.syncEveryBytes {
			if err := f.fs.record("periodic compact sync", f.storageFile.Sync); err != nil {
				return n, err
			}
			f.bytesSinceSync = 0
		}
	}
	return n, nil
}

func (f *diagnosticFile) Sync() error {
	f.snapshotSynced = true
	return f.fs.record("sync compact log", f.storageFile.Sync)
}

// TestForegroundCompactionLatency is opt-in: it writes and compacts 1 GiB by default.
func TestForegroundCompactionLatency(t *testing.T) {
	if os.Getenv("KMINV_FOREGROUND_COMPARE") != "1" {
		t.Skip("set KMINV_FOREGROUND_COMPARE=1")
	}
	copyRate := int64(defaultCompactBytesPerSecond)
	if raw := os.Getenv("KMINV_FOREGROUND_COMPACT_BYTES_PER_SEC"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			t.Fatal("KMINV_FOREGROUND_COMPACT_BYTES_PER_SEC must be a non-negative byte rate")
		}
		copyRate = parsed
	}
	syncEveryBytes := int64(0)
	if raw := os.Getenv("KMINV_FOREGROUND_PERIODIC_SYNC_BYTES"); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			t.Fatal("KMINV_FOREGROUND_PERIODIC_SYNC_BYTES must be non-negative")
		}
		syncEveryBytes = parsed
	}
	datasetMiB := 1024
	if raw := os.Getenv("KMINV_FOREGROUND_DATASET_MIB"); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed < 16 || parsed > 8192 {
			t.Fatal("KMINV_FOREGROUND_DATASET_MIB must be 16..8192")
		}
		datasetMiB = parsed
	}
	path := filepath.Join(t.TempDir(), "data.log")
	bulkFixture := os.Getenv("KMINV_FOREGROUND_BULK_FIXTURE") == "1"
	value := make([]byte, 1<<20)
	if bulkFixture {
		log, err := openLog(path)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < datasetMiB; i++ {
			data, err := encodeRecord(Record{Op: OpSet, Key: []byte(fmt.Sprintf("key-%04d", i)), Value: value})
			if err != nil {
				_ = log.close()
				t.Fatal(err)
			}
			if _, err := log.appendRecord(data); err != nil {
				_ = log.close()
				t.Fatal(err)
			}
		}
		if err := log.sync(); err != nil {
			_ = log.close()
			t.Fatal(err)
		}
		if err := log.close(); err != nil {
			t.Fatal(err)
		}
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !bulkFixture {
		for i := 0; i < datasetMiB; i++ {
			if err := db.Set([]byte(fmt.Sprintf("key-%04d", i)), value); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Logf("dataset=%d bytes bulk_fixture=%t", db.Stats().FileSizeBytes, bulkFixture)
	var trace *diagnosticFS
	if os.Getenv("KMINV_TRACE_COMPACTION") == "1" || syncEveryBytes > 0 {
		trace = &diagnosticFS{storageFS: db.fs, syncEveryBytes: syncEveryBytes}
		db.fs = trace
		closeLog := db.closeLog
		db.closeLog = func() error { return trace.record("close old log", closeLog) }
	}
	type sample struct {
		duration time.Duration
		start    time.Time
	}
	type samples struct{ reads, writes []sample }
	var compactStart time.Time
	writerCount := 1
	batchMode := false
	if raw := os.Getenv("KMINV_FOREGROUND_BATCH_WRITERS"); raw != "" {
		writerCount, err = strconv.Atoi(raw)
		if err != nil || writerCount < 1 || writerCount > 32 {
			t.Fatalf("KMINV_FOREGROUND_BATCH_WRITERS must be between 1 and 32")
		}
		batchMode = true
	}
	t.Logf("foreground writers=%d batch=%t compact_bytes_per_sec=%d periodic_sync_bytes=%d", writerCount, batchMode, copyRate, syncEveryBytes)
	measure := func(compact bool) samples {
		var s samples
		writes := make([][]sample, writerCount)
		stop := make(chan struct{})
		errs := make(chan error, 1+writerCount)
		var wg sync.WaitGroup
		wg.Add(1 + writerCount)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				at := time.Now()
				_, ok, err := db.Get([]byte("key-0000"))
				s.reads = append(s.reads, sample{time.Since(at), at})
				if err != nil || !ok {
					errs <- fmt.Errorf("Get: present=%t error=%v", ok, err)
					return
				}
			}
		}()
		for writer := 0; writer < writerCount; writer++ {
			go func(id int) {
				defer wg.Done()
				key := []byte(fmt.Sprintf("foreground-write-%02d", id))
				secondKey := []byte(fmt.Sprintf("foreground-batch-%02d", id))
				for {
					select {
					case <-stop:
						return
					default:
					}
					at := time.Now()
					var err error
					if batchMode {
						batch := NewWriteBatch()
						batch.Set(key, []byte("value"))
						batch.Set(secondKey, []byte("value"))
						err = db.Write(batch)
					} else {
						err = db.Set(key, []byte("value"))
					}
					writes[id] = append(writes[id], sample{time.Since(at), at})
					if err != nil {
						errs <- fmt.Errorf("writer %d: %w", id, err)
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}(writer)
		}

		if compact {
			compactStart = time.Now()
			if err := db.compact(copyRate); err != nil {
				close(stop)
				wg.Wait()
				t.Fatal(err)
			}
			if trace != nil {
				t.Logf("Compact returned %s after start", time.Since(compactStart))
			}
		} else {
			time.Sleep(5 * time.Second)
		}
		close(stop)
		wg.Wait()
		for _, workerSamples := range writes {
			s.writes = append(s.writes, workerSamples...)
		}
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}
		return s
	}
	report := func(label string, data []sample) {
		if len(data) == 0 {
			t.Fatalf("%s: no samples", label)
		}
		sort.Slice(data, func(i, j int) bool { return data[i].duration < data[j].duration })
		max := data[len(data)-1]
		t.Logf("%s n=%d p50=%s p95=%s p99=%s max=%s", label, len(data), data[len(data)/2].duration, data[len(data)*95/100].duration, data[len(data)*99/100].duration, max.duration)
		if trace != nil && strings.HasPrefix(label, "compacting") {
			t.Logf("%s maximum began %s after Compact", label, max.start.Sub(compactStart))
		}
	}
	idle := measure(false)
	if trace != nil {
		syncLog := db.syncLog
		db.syncLog = func() error {
			start := time.Now()
			err := syncLog()
			end := time.Now()
			if end.Sub(start) >= 10*time.Millisecond {
				trace.mu.Lock()
				trace.events = append(trace.events, diagnosticEvent{"foreground log sync", start, end})
				trace.mu.Unlock()
			}
			return err
		}
	}
	online := measure(true)
	writeLabel := "Set"
	if batchMode {
		writeLabel = "WriteBatch"
	}
	report("idle Get", idle.reads)
	report("idle "+writeLabel, idle.writes)
	report("compacting Get", online.reads)
	report("compacting "+writeLabel, online.writes)
	if trace != nil {
		for _, event := range trace.events {
			t.Logf("%s began %s after Compact, duration=%s", event.name, event.start.Sub(compactStart), event.end.Sub(event.start))
		}
	}
}

func TestDiagnosticFilePeriodicSync(t *testing.T) {
	file, err := os.OpenFile(filepath.Join(t.TempDir(), "log"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	trace := &diagnosticFS{syncEveryBytes: 4}
	wrapped := &diagnosticFile{storageFile: file, fs: trace}
	for _, write := range []struct {
		data   string
		offset int64
	}{{"abc", 0}, {"de", 3}} {
		if _, err := wrapped.WriteAt([]byte(write.data), write.offset); err != nil {
			t.Fatal(err)
		}
	}
	if len(trace.events) != 1 || trace.events[0].name != "periodic compact sync" {
		t.Fatalf("periodic events: %+v", trace.events)
	}
	if err := wrapped.Sync(); err != nil {
		t.Fatal(err)
	}
	if _, err := wrapped.WriteAt([]byte("after sync"), 5); err != nil {
		t.Fatal(err)
	}
	if len(trace.events) != 2 || trace.events[1].name != "sync compact log" {
		t.Fatalf("unexpected events after snapshot sync: %+v", trace.events)
	}
}

func TestDiagnosticFilePeriodicSyncFailure(t *testing.T) {
	file, err := os.OpenFile(filepath.Join(t.TempDir(), "log"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	syncErr := errors.New("injected periodic sync failure")
	wrapped := &diagnosticFile{storageFile: &faultFile{base: file, onSync: func() error { return syncErr }}, fs: &diagnosticFS{syncEveryBytes: 1}}
	n, err := wrapped.WriteAt([]byte("data"), 0)
	if n != 4 || !errors.Is(err, syncErr) {
		t.Fatalf("write count=%d error=%v", n, err)
	}
}
