package kminv

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"
)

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
	type samples struct{ reads, writes []time.Duration }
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
				s.reads = append(s.reads, time.Since(at))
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
				s.writes = append(s.writes, time.Since(at))
				if err != nil {
					errs <- err
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		if compact {
			if err := db.Compact(); err != nil {
				close(stop)
				wg.Wait()
				t.Fatal(err)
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
	report := func(label string, data []time.Duration) {
		if len(data) == 0 {
			t.Fatalf("%s: no samples", label)
		}
		sort.Slice(data, func(i, j int) bool { return data[i] < data[j] })
		t.Logf("%s n=%d p50=%s p95=%s p99=%s max=%s", label, len(data), data[len(data)/2], data[len(data)*95/100], data[len(data)*99/100], data[len(data)-1])
	}
	idle := measure(false)
	online := measure(true)
	report("idle Get", idle.reads)
	report("idle Set", idle.writes)
	report("compacting Get", online.reads)
	report("compacting Set", online.writes)
}
