// Package peerbench compares embedded KV engines without adding their
// dependencies to the root module. Run from this directory with:
//
//	go test -run '^$' -bench '^BenchmarkPeer' -benchtime=1s -count=3
//
// The workload uses a small hot key set, synchronous writes and caller-owned
// read values. ns/op is aggregate wall time per operation; p50/p95/p99 are
// per-request latency. Runs are sequential and are not a universal ranking.
package peerbench

import (
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	bolt "go.etcd.io/bbolt"
	bitcask "go.mills.io/bitcask/v2"
	"github.com/Pika-Gopher/kminv/v2"
)

// Each adapter returns caller-owned values and enables synchronous writes.
// bbolt Update uses one transaction per write; its optional Batch API is not
// used. These APIs have different features and cannot guarantee identical
// storage-device durability in every environment.
type store interface {
	put([]byte, []byte) error
	get([]byte) ([]byte, error)
	close() error
}

type kmStore struct{ db *kminv.DB }

func (s kmStore) put(k, v []byte) error { return s.db.Set(k, v) }
func (s kmStore) get(k []byte) ([]byte, error) {
	v, ok, err := s.db.Get(k)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("key missing")
	}
	return v, nil
}
func (s kmStore) close() error { return s.db.Close() }

type bitStore struct{ db *bitcask.Bitcask }

func (s bitStore) put(k, v []byte) error        { return s.db.Put(k, v) }
func (s bitStore) get(k []byte) ([]byte, error) { v, err := s.db.Get(k); return v, err }
func (s bitStore) close() error                 { return s.db.Close() }

type boltStore struct{ db *bolt.DB }

var bucket = []byte("bench")

func (s boltStore) put(k, v []byte) error {
	return s.db.Update(func(tx *bolt.Tx) error { return tx.Bucket(bucket).Put(k, v) })
}
func (s boltStore) get(k []byte) ([]byte, error) {
	var out []byte
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(bucket).Get(k)
		if v == nil {
			return fmt.Errorf("key missing")
		}
		out = append([]byte(nil), v...)
		return nil
	})
	return out, err
}
func (s boltStore) close() error { return s.db.Close() }

type pebbleStore struct{ db *pebble.DB }

func (s pebbleStore) put(k, v []byte) error { return s.db.Set(k, v, pebble.Sync) }
func (s pebbleStore) get(k []byte) ([]byte, error) {
	v, c, err := s.db.Get(k)
	if err != nil {
		return nil, err
	}
	out := append([]byte(nil), v...)
	if err := c.Close(); err != nil {
		return nil, err
	}
	return out, nil
}
func (s pebbleStore) close() error { return s.db.Close() }

func openStore(name, dir string) (store, error) {
	switch name {
	case "kminv":
		db, err := kminv.Open(filepath.Join(dir, "data.log"))
		if err != nil {
			return nil, err
		}
		return kmStore{db}, nil
	case "bitcask":
		db, err := bitcask.Open(filepath.Join(dir, "bitcask"), bitcask.WithSyncWrites(true))
		if err != nil {
			return nil, err
		}
		return bitStore{db}, nil
	case "bbolt":
		db, err := bolt.Open(filepath.Join(dir, "data.bolt"), 0600, &bolt.Options{NoSync: false})
		if err != nil {
			return nil, err
		}
		if err := db.Update(func(tx *bolt.Tx) error { _, e := tx.CreateBucketIfNotExists(bucket); return e }); err != nil {
			db.Close()
			return nil, err
		}
		return boltStore{db}, nil
	case "pebble":
		db, err := pebble.Open(filepath.Join(dir, "pebble"), &pebble.Options{})
		if err != nil {
			return nil, err
		}
		return pebbleStore{db}, nil
	default:
		return nil, fmt.Errorf("unknown store %q", name)
	}
}

var engines = []string{"kminv", "bitcask", "bbolt", "pebble"}

func BenchmarkPeerDurableWrites(b *testing.B) {
	for _, name := range engines {
		for _, workers := range []int{1, 4, 16} {
			b.Run(fmt.Sprintf("%s/writers=%d", name, workers), func(b *testing.B) {
				db, err := openStore(name, b.TempDir())
				if err != nil {
					b.Fatal(err)
				}
				b.Cleanup(func() {
					if err := db.close(); err != nil {
						b.Error(err)
					}
				})
				value := make([]byte, 256)
				for i := range value {
					value[i] = byte(i)
				}
				samples := make([][]int64, workers)
				errs := make(chan error, workers)
				start := make(chan struct{})
				var wg sync.WaitGroup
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
						key := []byte(fmt.Sprintf("key-%012d", id))
						local := make([]int64, 0, n)
						<-start
						for j := 0; j < n; j++ {
							t := time.Now()
							err := db.put(key, value)
							local = append(local, time.Since(t).Nanoseconds())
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
				var all []int64
				for _, v := range samples {
					all = append(all, v...)
				}
				slices.Sort(all)
				if len(all) > 0 {
					for _, p := range []int{50, 95, 99} {
						b.ReportMetric(float64(all[(len(all)-1)*p/100])/1000, fmt.Sprintf("p%d-us", p))
					}
				}
			})
		}
	}
}

func BenchmarkPeerHotRead(b *testing.B) {
	for _, name := range engines {
		b.Run(name, func(b *testing.B) {
			db, err := openStore(name, b.TempDir())
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(func() {
				if err := db.close(); err != nil {
					b.Error(err)
				}
			})
			key := []byte("key-000000000000")
			value := make([]byte, 256)
			if err := db.put(key, value); err != nil {
				b.Fatal(err)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for b.Loop() {
				got, err := db.get(key)
				if err != nil || len(got) != len(value) {
					b.Fatalf("read length=%d err=%v", len(got), err)
				}
			}
		})
	}
}

func TestAdaptersRoundTrip(t *testing.T) {
	for _, name := range engines {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			key := []byte("key-000000000000")
			value := []byte("durable value")
			db, err := openStore(name, dir)
			if err != nil {
				t.Fatal(err)
			}
			if err := db.put(key, value); err != nil {
				t.Fatal(err)
			}
			got, err := db.get(key)
			if err != nil || string(got) != string(value) {
				t.Fatalf("before reopen: %q %v", got, err)
			}
			if err := db.close(); err != nil {
				t.Fatal(err)
			}
			db, err = openStore(name, dir)
			if err != nil {
				t.Fatal(err)
			}
			defer db.close()
			got, err = db.get(key)
			if err != nil || string(got) != string(value) {
				t.Fatalf("after reopen: %q %v", got, err)
			}
		})
	}
}
