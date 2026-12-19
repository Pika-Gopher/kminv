package kminv

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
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
	mu     sync.Mutex
	events []diagnosticEvent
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
	fs *diagnosticFS
}

func (f *diagnosticFile) Sync() error { return f.fs.record("sync compact log", f.storageFile.Sync) }

// TestForegroundCompactionLatency is opt-in: it writes and compacts 1 GiB.
func TestForegroundCompactionLatency(t *testing.T) {
	if os.Getenv("KMINV_FOREGROUND_COMPARE") != "1" {
		t.Skip("set KMINV_FOREGROUND_COMPARE=1")
	}
	db, err := Open(filepath.Join(t.TempDir(), "data.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	value := make([]byte, 1<<20)
	for i := 0; i < 1024; i++ {
		if err := db.Set([]byte(fmt.Sprintf("key-%04d", i)), value); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("dataset=%d bytes", db.Stats().FileSizeBytes)
	var trace *diagnosticFS
	if os.Getenv("KMINV_TRACE_COMPACTION") == "1" {
		trace = &diagnosticFS{storageFS: db.fs}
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
	measure := func(compact bool) samples {
		var s samples
		stop := make(chan struct{})
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		wg.Add(2)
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
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				at := time.Now()
				err := db.Set([]byte("foreground-write"), []byte("value"))
				s.writes = append(s.writes, sample{time.Since(at), at})
				if err != nil {
					errs <- err
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		if compact {
			compactStart = time.Now()
			if err := db.Compact(); err != nil {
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
	report("idle Get", idle.reads)
	report("idle Set", idle.writes)
	report("compacting Get", online.reads)
	report("compacting Set", online.writes)
	if trace != nil {
		for _, event := range trace.events {
			t.Logf("%s began %s after Compact, duration=%s", event.name, event.start.Sub(compactStart), event.end.Sub(event.start))
		}
	}
}
