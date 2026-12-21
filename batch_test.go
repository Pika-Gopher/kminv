package kminv

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestWriteBatchCopiesInputsAndPreservesOrder(t *testing.T) {
	b := NewWriteBatch()
	key, value := []byte("key"), []byte("value")
	b.Set(key, value)
	b.Delete(key)
	key[0], value[0] = 'X', 'X'
	if len(b.operations) != 2 || b.operations[0].Op != OpSet || string(b.operations[0].Key) != "key" || string(b.operations[0].Value) != "value" || b.operations[1].Op != OpDelete || string(b.operations[1].Key) != "key" {
		t.Fatalf("unexpected operations: %+v", b.operations)
	}
	b.Reset()
	if len(b.operations) != 0 {
		t.Fatal("reset did not empty batch")
	}
	b.Set([]byte("new"), nil)
	if len(b.operations) != 1 || string(b.operations[0].Key) != "new" {
		t.Fatal("batch could not be reused")
	}
}

func TestBatchWriteReopenAndCompact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	b := NewWriteBatch()
	b.Set([]byte("a"), []byte("first"))
	b.Set([]byte("b"), []byte("two"))
	b.Set([]byte("a"), []byte("last"))
	b.Delete([]byte("b"))
	if err := db.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	value, ok, err := db.Get([]byte("a"))
	if err != nil || !ok || string(value) != "last" {
		t.Fatalf("a: %q %v %v", value, ok, err)
	}
	if _, ok, err := db.Get([]byte("b")); err != nil || ok {
		t.Fatalf("b: %v %v", ok, err)
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	value, ok, err = db.Get([]byte("a"))
	if err != nil || !ok || string(value) != "last" {
		t.Fatalf("after compact: %q %v %v", value, ok, err)
	}
}

func TestUpgradeVersionOneDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	record, err := encodeRecord(Record{Op: OpSet, Key: []byte("old"), Value: []byte("value")})
	if err != nil {
		t.Fatal(err)
	}
	header := make([]byte, logHeaderSize)
	copy(header, logMagic)
	binary.BigEndian.PutUint32(header[8:], legacyLogVersion)
	if err := os.WriteFile(path, append(header, record...), 0600); err != nil {
		t.Fatal(err)
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	value, ok, err := db.Get([]byte("old"))
	if err != nil || !ok || string(value) != "value" {
		t.Fatalf("old data: %q %v %v", value, ok, err)
	}
	b := NewWriteBatch()
	b.Set([]byte("new"), []byte("value"))
	if err := db.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if binary.BigEndian.Uint32(data[8:12]) != logVersion {
		t.Fatal("log not upgraded")
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, key := range []string{"old", "new"} {
		if _, ok, err := db.Get([]byte(key)); err != nil || !ok {
			t.Fatalf("%s: %v %v", key, ok, err)
		}
	}
}

func TestBatchSyncFailureRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("stable"), []byte("old")); err != nil {
		t.Fatal(err)
	}
	originalSync := db.syncLog
	calls := 0
	db.syncLog = func() error {
		calls++
		if calls == 1 {
			return fmt.Errorf("injected sync failure")
		}
		return originalSync()
	}
	b := NewWriteBatch()
	b.Set([]byte("stable"), []byte("new"))
	b.Set([]byte("other"), []byte("new"))
	if err := db.Write(b); err == nil {
		t.Fatal("expected sync error")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	value, ok, err := db.Get([]byte("stable"))
	if err != nil || !ok || string(value) != "old" {
		t.Fatalf("stable: %q %v %v", value, ok, err)
	}
	if _, ok, err := db.Get([]byte("other")); err != nil || ok {
		t.Fatalf("other: %v %v", ok, err)
	}
}

func TestUpgradeRenameFailurePreservesVersionOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	record, err := encodeRecord(Record{Op: OpSet, Key: []byte("key"), Value: []byte("value")})
	if err != nil {
		t.Fatal(err)
	}
	header := make([]byte, logHeaderSize)
	copy(header, logMagic)
	binary.BigEndian.PutUint32(header[8:], legacyLogVersion)
	original := append(header, record...)
	if err := os.WriteFile(path, original, 0600); err != nil {
		t.Fatal(err)
	}
	fs := &faultFS{base: osStorageFS{}, onRename: func(_, _ string) error { return errors.New("injected rename failure") }}
	if db, err := openWithFS(fs, path); err == nil {
		db.Close()
		t.Fatal("expected upgrade failure")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != string(original) {
		t.Fatal("original log changed after failed rename")
	}
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if value, ok, err := db.Get([]byte("key")); err != nil || !ok || string(value) != "value" {
		t.Fatalf("value: %q %v %v", value, ok, err)
	}
}

func TestBatchDuringCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	started, resume := make(chan struct{}), make(chan struct{})
	fs := &faultFS{base: osStorageFS{}}
	fs.onOpenFile = func(name string, flags int, perm os.FileMode) (storageFile, error) {
		file, err := fs.base.OpenFile(name, flags, perm)
		if err != nil || name != path+".compact" {
			return file, err
		}
		first := true
		return &faultFile{base: file, onSync: func() error {
			if first {
				first = false
				close(started)
				<-resume
			}
			return file.Sync()
		}}, nil
	}
	db, err := openWithFS(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("old"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- db.compact(0) }()
	<-started
	b := NewWriteBatch()
	b.Set([]byte("new"), []byte("value"))
	b.Delete([]byte("old"))
	err = db.Write(b)
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, ok, err := db.Get([]byte("old")); err != nil || ok {
		t.Fatalf("old: %v %v", ok, err)
	}
	if value, ok, err := db.Get([]byte("new")); err != nil || !ok || string(value) != "value" {
		t.Fatalf("new: %q %v %v", value, ok, err)
	}
}

func TestGroupCommitCoalescesWaitingWriters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	original := db.syncLog
	started, release := make(chan struct{}), make(chan struct{})
	syncs := 0
	db.syncLog = func() error {
		syncs++
		if syncs == 1 {
			close(started)
			<-release
		}
		return original()
	}
	firstDone := make(chan error, 1)
	go func() { firstDone <- db.Set([]byte("first"), []byte("value")) }()
	<-started
	const writers = 8
	results := make(chan error, writers)
	var wg sync.WaitGroup
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) { defer wg.Done(); results <- db.Set([]byte(fmt.Sprintf("key%d", i)), []byte("value")) }(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		db.commitMu.Lock()
		queued := len(db.commitQueue)
		db.commitMu.Unlock()
		if queued == writers {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("writers did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			t.Fatal(err)
		}
	}
	if syncs != 2 {
		t.Fatalf("got %d syncs, want 2", syncs)
	}
	for i := 0; i < writers; i++ {
		if _, ok, err := db.Get([]byte(fmt.Sprintf("key%d", i))); err != nil || !ok {
			t.Fatalf("writer %d: %v %v", i, ok, err)
		}
	}
}

func TestGroupCommitFailureRollsBackAllWaiters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	original := db.syncLog
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	db.syncLog = func() error {
		calls++
		if calls == 1 {
			close(started)
			<-release
		}
		if calls == 2 {
			return errors.New("injected cohort sync failure")
		}
		return original()
	}
	first := make(chan error, 1)
	go func() { first <- db.Set([]byte("first"), []byte("ok")) }()
	<-started
	const writers = 4
	results := make(chan error, writers)
	for i := 0; i < writers; i++ {
		go func(i int) { results <- db.Set([]byte(fmt.Sprintf("failed%d", i)), []byte("value")) }(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		db.commitMu.Lock()
		queued := len(db.commitQueue)
		db.commitMu.Unlock()
		if queued == writers {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("writers did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < writers; i++ {
		if err := <-results; err == nil || errors.Is(err, ErrWriteOutcomeUnknown) {
			t.Fatalf("confirmed rollback error = %v", err)
		}
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, ok, err := db.Get([]byte("first")); err != nil || !ok {
		t.Fatalf("first: %v %v", ok, err)
	}
	for i := 0; i < writers; i++ {
		if _, ok, err := db.Get([]byte(fmt.Sprintf("failed%d", i))); err != nil || ok {
			t.Fatalf("failed %d: %v %v", i, ok, err)
		}
	}
}

func TestCloseWaitsForInFlightCommit(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	original := db.syncLog
	started, release := make(chan struct{}), make(chan struct{})
	db.syncLog = func() error { close(started); <-release; return original() }
	wrote := make(chan error, 1)
	go func() { wrote <- db.Set([]byte("key"), []byte("value")) }()
	<-started
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	select {
	case err := <-closed:
		close(release)
		t.Fatalf("closed during commit: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(release)
	if err := <-wrote; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

func TestBatchUnconfirmedRollbackIsOutcomeUnknown(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	db.syncLog = func() error { return errors.New("injected sync failure") }
	db.truncateLog = func(int64) error { return errors.New("injected truncate failure") }
	b := NewWriteBatch()
	b.Set([]byte("a"), []byte("one"))
	b.Set([]byte("b"), []byte("two"))
	if err := db.Write(b); !errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("write outcome error = %v", err)
	}
	if _, _, err := db.Get([]byte("a")); !errors.Is(err, ErrDatabaseFailed) || errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("failed database read error = %v", err)
	}
	if err := db.Set([]byte("later"), []byte("v")); !errors.Is(err, ErrDatabaseFailed) || errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("later rejected write = %v", err)
	}
	if err := db.Write(NewWriteBatch()); !errors.Is(err, ErrDatabaseFailed) || errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("empty batch after failure = %v", err)
	}
	if err := db.Compact(); !errors.Is(err, ErrDatabaseFailed) || errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("compact after failure = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, key := range []string{"a", "b"} {
		if _, ok, err := db.Get([]byte(key)); err != nil || !ok {
			t.Fatalf("%s: %v %v", key, ok, err)
		}
	}
}

// TestUpgradeFaultMatrix checks that every failed upgrade remains reopenable
// with all acknowledged v1 data, whether replacement happened or not.
func TestUpgradeFaultMatrix(t *testing.T) {
	for _, phase := range []string{"create", "header", "copy", "sync", "close", "rename", "directory-sync", "reopen"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			r1, err := encodeRecord(Record{Op: OpSet, Key: []byte("a"), Value: []byte("one")})
			if err != nil {
				t.Fatal(err)
			}
			r2, err := encodeRecord(Record{Op: OpSet, Key: []byte("b"), Value: []byte("two")})
			if err != nil {
				t.Fatal(err)
			}
			header := make([]byte, logHeaderSize)
			copy(header, logMagic)
			binary.BigEndian.PutUint32(header[8:], legacyLogVersion)
			data := append(append(header, r1...), r2...)
			if err := os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
			injected := errors.New("injected " + phase)
			fs := &faultFS{base: osStorageFS{}}
			renamed := false
			fs.onRename = func(old, new string) error {
				if phase == "rename" {
					return injected
				}
				err := fs.base.Rename(old, new)
				if err == nil {
					renamed = true
				}
				return err
			}
			fs.onSyncDir = func(dir string) error {
				if phase == "directory-sync" {
					return injected
				}
				return fs.base.SyncDir(dir)
			}
			fs.onOpenFile = func(name string, flags int, perm os.FileMode) (storageFile, error) {
				if name == path && renamed && phase == "reopen" {
					return nil, injected
				}
				if name == path+".upgrade" && phase == "create" {
					return nil, injected
				}
				f, err := fs.base.OpenFile(name, flags, perm)
				if err != nil || name != path+".upgrade" {
					return f, err
				}
				return &faultFile{base: f,
					onWriteAt: func(p []byte, off int64) (int, error) {
						if (phase == "header" && off == 0) || (phase == "copy" && off >= logHeaderSize) {
							n, _ := f.WriteAt(p[:len(p)/2], off)
							return n, injected
						}
						return f.WriteAt(p, off)
					},
					onSync: func() error {
						if phase == "sync" {
							return injected
						}
						return f.Sync()
					},
					onClose: func() error {
						err := f.Close()
						if phase == "close" {
							return injected
						}
						return err
					},
				}, nil
			}
			db, err := openWithFS(fs, path)
			if err == nil {
				db.Close()
				t.Fatal("expected injected failure")
			}
			db, err = Open(path)
			if err != nil {
				t.Fatalf("reopen: %v", err)
			}
			defer db.Close()
			for key, expected := range map[string]string{"a": "one", "b": "two"} {
				value, ok, err := db.Get([]byte(key))
				if err != nil || !ok || string(value) != expected {
					t.Fatalf("%s = %q, %v, %v", key, value, ok, err)
				}
			}
		})
	}
}

func TestGroupCommitPreservesAdmissionOrderAcrossRequestTypes(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	original := db.syncLog
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	db.syncLog = func() error {
		calls++
		if calls == 1 {
			close(started)
			<-release
		}
		return original()
	}
	first := make(chan error, 1)
	go func() { first <- db.Set([]byte("anchor"), []byte("v")) }()
	<-started
	results := make(chan error, 3)
	ops := []func() error{
		func() error { return db.Set([]byte("key"), []byte("one")) },
		func() error {
			b := NewWriteBatch()
			b.Delete([]byte("key"))
			b.Set([]byte("key"), []byte("two"))
			return db.Write(b)
		},
		func() error { return db.Delete([]byte("key")) },
	}
	for i, op := range ops {
		go func(f func() error) { results <- f() }(op)
		deadline := time.Now().Add(5 * time.Second)
		for {
			db.commitMu.Lock()
			n := len(db.commitQueue)
			db.commitMu.Unlock()
			if n == i+1 {
				break
			}
			if time.Now().After(deadline) {
				close(release)
				t.Fatal("request did not queue")
			}
			time.Sleep(time.Millisecond)
		}
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	for range ops {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if _, ok, err := db.Get([]byte("key")); err != nil || ok {
		t.Fatalf("final key: %v %v", ok, err)
	}
	if calls != 2 {
		t.Fatalf("syncs = %d, want 2", calls)
	}
}

func TestBatchValidationRejectsEntireBatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	b := NewWriteBatch()
	b.Set([]byte("valid"), []byte("value"))
	b.Set(make([]byte, int(maxKeyLength)+1), []byte("invalid"))
	if err := db.Write(b); err == nil {
		t.Fatal("expected validation error")
	}
	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if after.Size() != before.Size() {
		t.Fatal("invalid batch appended data")
	}
	if _, ok, err := db.Get([]byte("valid")); err != nil || ok {
		t.Fatalf("partial batch visible: %v %v", ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, ok, err := db.Get([]byte("valid")); err != nil || ok {
		t.Fatalf("partial batch recovered: %v %v", ok, err)
	}
}

func TestQueueBackpressureWakesOnClose(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	original := db.syncLog
	started, release := make(chan struct{}), make(chan struct{})
	calls := 0
	db.syncLog = func() error {
		calls++
		if calls == 1 {
			close(started)
			<-release
		}
		return original()
	}
	first := make(chan error, 1)
	go func() { first <- db.Set([]byte("first"), []byte("value")) }()
	<-started
	batch := NewWriteBatch()
	for i := 0; i < maxQueuedCommitOps; i++ {
		batch.Set([]byte("key"), []byte("value"))
	}
	batchDone := make(chan error, 1)
	go func() { batchDone <- db.Write(batch) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		db.commitMu.Lock()
		n, queued := db.commitOps, len(db.commitQueue)
		db.commitMu.Unlock()
		if n == maxQueuedCommitOps && queued == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("batch did not fill queue")
		}
		time.Sleep(time.Millisecond)
	}
	blocked := make(chan error, 1)
	go func() { blocked <- db.Set([]byte("blocked"), []byte("value")) }()
	select {
	case err := <-blocked:
		close(release)
		t.Fatalf("request returned while queue full: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	select {
	case err := <-blocked:
		if err == nil {
			close(release)
			t.Fatal("blocked request succeeded after close")
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("blocked request not woken by close")
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	if err := <-batchDone; err != nil {
		t.Fatal(err)
	}
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
}

func TestBatchPartialWriteFailureMatrix(t *testing.T) {
	records := []Record{{Op: OpSet, Key: []byte("one"), Value: []byte("first")}, {Op: OpSet, Key: []byte("two"), Value: []byte("second")}}
	frame, _, err := encodeBatchFrame(records)
	if err != nil {
		t.Fatal(err)
	}
	for _, cut := range []int{0, 1, 4, batchFrameHeaderSize, len(frame) - 1, len(frame)} {
		for _, rollbackFails := range []bool{false, true} {
			t.Run(fmt.Sprintf("cut=%d/rollbackFails=%v", cut, rollbackFails), func(t *testing.T) {
				path := filepath.Join(t.TempDir(), "db")
				db, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				if err := db.Set([]byte("stable"), []byte("old")); err != nil {
					t.Fatal(err)
				}
				base := db.log.file
				writeErr, truncateErr := errors.New("injected partial write"), errors.New("injected rollback failure")
				db.log.file = &faultFile{base: base, onWriteAt: func(p []byte, off int64) (int, error) {
					if len(p) != len(frame) {
						return 0, fmt.Errorf("unexpected write size %d", len(p))
					}
					n, err := base.WriteAt(p[:cut], off)
					if err != nil {
						return n, err
					}
					return n, writeErr
				}}
				if rollbackFails {
					db.truncateLog = func(int64) error { return truncateErr }
				}
				b := NewWriteBatch()
				for _, r := range records {
					b.Set(r.Key, r.Value)
				}
				err = db.Write(b)
				if !errors.Is(err, writeErr) || rollbackFails && !errors.Is(err, truncateErr) {
					t.Fatalf("write error: %v", err)
				}
				if (db.failed != nil) != rollbackFails {
					t.Fatalf("failed state = %v", db.failed)
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
				db, err = Open(path)
				if err != nil {
					t.Fatal(err)
				}
				defer db.Close()
				if value, ok, err := db.Get([]byte("stable")); err != nil || !ok || string(value) != "old" {
					t.Fatalf("stable: %q %v %v", value, ok, err)
				}
				want := rollbackFails && cut == len(frame)
				for _, r := range records {
					value, ok, err := db.Get(r.Key)
					if err != nil || ok != want || ok && string(value) != string(r.Value) {
						t.Fatalf("%s: %q %v %v want present=%v", r.Key, value, ok, err, want)
					}
				}
			})
		}
	}
}

func TestCohortPartialWriteRecoveryOfIndependentUnits(t *testing.T) {
	single := Record{Op: OpSet, Key: []byte("single"), Value: []byte("yes")}
	singleData, err := encodeRecord(single)
	if err != nil {
		t.Fatal(err)
	}
	batchRecords := []Record{{Op: OpSet, Key: []byte("a"), Value: []byte("yes")}, {Op: OpSet, Key: []byte("b"), Value: []byte("yes")}}
	frame, offsets, err := encodeBatchFrame(batchRecords)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []int{0, len(singleData) - 1, len(singleData), len(singleData) + batchFrameHeaderSize, len(singleData) + len(frame) - 1, len(singleData) + len(frame)} {
		t.Run(fmt.Sprintf("cut=%d", n), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			db, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			base := db.log.file
			db.log.file = &faultFile{base: base, onWriteAt: func(p []byte, off int64) (int, error) {
				written, err := base.WriteAt(p[:n], off)
				if err != nil {
					return written, err
				}
				return written, errors.New("injected partial cohort")
			}}
			db.truncateLog = func(int64) error { return errors.New("injected rollback failure") }
			reqs := []*commitRequest{{data: singleData, records: []Record{single}, offsets: []int{0}}, {data: frame, records: batchRecords, offsets: offsets}}
			if err := db.commitCohort(reqs); err == nil || db.failed == nil {
				t.Fatalf("cohort err=%v, failed=%v", err, db.failed)
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}
			db, err = Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, check := range []struct {
				key  string
				want bool
			}{{"single", n >= len(singleData)}, {"a", n == len(singleData)+len(frame)}, {"b", n == len(singleData)+len(frame)}} {
				_, ok, err := db.Get([]byte(check.key))
				if err != nil || ok != check.want {
					t.Fatalf("%s present=%v err=%v want=%v", check.key, ok, err, check.want)
				}
			}
		})
	}
}

func TestSingleOperationBatchesSurviveReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	b := NewWriteBatch()
	b.Set([]byte("key"), []byte("first"))
	if err := db.Write(b); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	b.Set([]byte("key"), []byte("second"))
	if err := db.Write(b); err != nil {
		t.Fatal(err)
	}
	b.Reset()
	b.Delete([]byte("absent"))
	if err := db.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	value, ok, err := db.Get([]byte("key"))
	if err != nil || !ok || string(value) != "second" {
		t.Fatalf("key: %q %v %v", value, ok, err)
	}
	b.Reset()
	b.Delete([]byte("key"))
	if err := db.Write(b); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, ok, err := db.Get([]byte("key")); err != nil || ok {
		t.Fatalf("deleted key: %v %v", ok, err)
	}
}

func TestConcurrentBatchesDuringOnlineCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	started, resume := make(chan struct{}), make(chan struct{})
	var release sync.Once
	unblock := func() { release.Do(func() { close(resume) }) }
	defer unblock()
	fs := &faultFS{base: osStorageFS{}}
	fs.onOpenFile = func(name string, flags int, perm os.FileMode) (storageFile, error) {
		file, err := fs.base.OpenFile(name, flags, perm)
		if err != nil || name != path+".compact" {
			return file, err
		}
		first := true
		return &faultFile{base: file, onSync: func() error {
			if first {
				first = false
				close(started)
				<-resume
			}
			return file.Sync()
		}}, nil
	}
	db, err := openWithFS(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { unblock(); _ = db.Close() }()
	const writers, rounds = 16, 4
	for i := 0; i < writers; i++ {
		if err := db.Set([]byte(fmt.Sprintf("key-%02d", i)), []byte("old")); err != nil {
			t.Fatal(err)
		}
	}
	compactDone := make(chan error, 1)
	go func() { compactDone <- db.compact(0) }()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("compaction did not reach snapshot sync")
	}
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := []byte(fmt.Sprintf("key-%02d", id))
			temp := []byte(fmt.Sprintf("temp-%02d", id))
			for j := 0; j < rounds; j++ {
				batch := NewWriteBatch()
				batch.Set(key, []byte(fmt.Sprintf("value-%d", j)))
				batch.Set(temp, []byte("temporary"))
				batch.Delete(temp)
				if err := db.Write(batch); err != nil {
					errs <- err
					return
				}
			}
		}(i)
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("batch writers blocked during snapshot sync")
	}
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if t.Failed() {
		return
	}
	unblock()
	select {
	case err := <-compactDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("compaction did not complete")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < writers; i++ {
		key := []byte(fmt.Sprintf("key-%02d", i))
		value, ok, err := db.Get(key)
		if err != nil || !ok || string(value) != "value-3" {
			t.Fatalf("%s: %q %v %v", key, value, ok, err)
		}
		if _, ok, err := db.Get([]byte(fmt.Sprintf("temp-%02d", i))); err != nil || ok {
			t.Fatalf("temporary key %d: %v %v", i, ok, err)
		}
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	if stats := db.Stats(); stats.DeadBytes != 0 || stats.LiveKeys != writers {
		t.Fatalf("post-compaction stats: %+v", stats)
	}
}

func TestReservedCapacityReleasedWhenClosePrecedesAdmission(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	record := Record{Op: OpSet, Key: []byte("k"), Value: []byte("v")}
	data, err := encodeRecord(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.reserveCommit(len(data), 1); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	req := &commitRequest{data: data, records: []Record{record}, offsets: []int{0}, result: make(chan error, 1)}
	if err := db.submitCommit(req); err == nil {
		t.Fatal("expected closed error")
	}
	db.commitMu.Lock()
	bytes, ops, queued := db.commitBytes, db.commitOps, len(db.commitQueue)
	db.commitMu.Unlock()
	if bytes != 0 || ops != 0 || queued != 0 {
		t.Fatalf("reservation leaked: bytes=%d ops=%d queued=%d", bytes, ops, queued)
	}
}

func TestQueueCapacityBlocksBeforeAdmissionAndWakesOnClose(t *testing.T) {
	db, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := db.reserveCommit(maxQueuedCommitBytes, 1); err != nil {
		t.Fatal(err)
	}
	blocked := make(chan error, 1)
	go func() { blocked <- db.Set([]byte("blocked"), make([]byte, 1<<20)) }()
	select {
	case err := <-blocked:
		t.Fatalf("writer returned before capacity released: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	db.commitMu.Lock()
	queued := len(db.commitQueue)
	db.commitMu.Unlock()
	if queued != 0 {
		t.Fatalf("blocked request entered queue: %d", queued)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-blocked:
		if err == nil {
			t.Fatal("expected closed error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked writer did not wake")
	}
	db.releaseCommit(maxQueuedCommitBytes, 1)
}

// Compare mixed single writes and ordered batches against an in-memory model,
// including compaction and reopen at deterministic points.
func TestMixedBatchRecoveryAgainstModel(t *testing.T) {
	for _, seed := range []uint64{7, 42, 2026} {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "db")
			db, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			rng := rand.New(rand.NewPCG(seed, seed^0x5a5a))
			expected := make(map[string]string)
			const keys = 8
			for step := 0; step < 120; step++ {
				if rng.IntN(3) == 0 {
					key := fmt.Sprintf("k%d", rng.IntN(keys))
					if rng.IntN(3) == 0 {
						if err := db.Delete([]byte(key)); err != nil {
							t.Fatal(err)
						}
						delete(expected, key)
					} else {
						value := fmt.Sprintf("%d-%d", seed, step)
						if err := db.Set([]byte(key), []byte(value)); err != nil {
							t.Fatal(err)
						}
						expected[key] = value
					}
				} else {
					batch := NewWriteBatch()
					next := make(map[string]string, len(expected))
					for k, v := range expected {
						next[k] = v
					}
					for i, n := 0, 1+rng.IntN(6); i < n; i++ {
						key := fmt.Sprintf("k%d", rng.IntN(keys))
						if rng.IntN(3) == 0 {
							batch.Delete([]byte(key))
							delete(next, key)
						} else {
							value := fmt.Sprintf("%d-%d-%d", seed, step, i)
							batch.Set([]byte(key), []byte(value))
							next[key] = value
						}
					}
					if err := db.Write(batch); err != nil {
						t.Fatal(err)
					}
					expected = next
				}
				if step%23 == 0 {
					if err := db.Compact(); err != nil {
						t.Fatal(err)
					}
					if err := db.Close(); err != nil {
						t.Fatal(err)
					}
					db, err = Open(path)
					if err != nil {
						t.Fatal(err)
					}
				}
				for i := 0; i < keys; i++ {
					key := fmt.Sprintf("k%d", i)
					want, wantOK := expected[key]
					got, ok, err := db.Get([]byte(key))
					if err != nil || ok != wantOK || ok && string(got) != want {
						t.Fatalf("step=%d key=%s got=%q present=%v err=%v want=%q present=%v", step, key, got, ok, err, want, wantOK)
					}
				}
			}
		})
	}
}

func TestGroupCommitUnknownOutcomeOnlyForAffectedCohort(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	original := db.syncLog
	started, release := make(chan struct{}), make(chan struct{})
	syncErr, truncateErr := errors.New("injected sync failure"), errors.New("injected truncate failure")
	calls := 0
	db.syncLog = func() error {
		calls++
		if calls == 1 {
			close(started)
			<-release
			return original()
		}
		return syncErr
	}
	db.truncateLog = func(int64) error { return truncateErr }
	first := make(chan error, 1)
	go func() { first <- db.Set([]byte("first"), []byte("ok")) }()
	<-started
	const writers = 4
	results := make(chan error, writers)
	for i := 0; i < writers; i++ {
		go func(i int) { results <- db.Set([]byte(fmt.Sprintf("key%d", i)), []byte("value")) }(i)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		db.commitMu.Lock()
		queued := len(db.commitQueue)
		db.commitMu.Unlock()
		if queued == writers {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatal("writers did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	close(release)
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	for i := 0; i < writers; i++ {
		err := <-results
		if !errors.Is(err, ErrWriteOutcomeUnknown) || !errors.Is(err, syncErr) || !errors.Is(err, truncateErr) {
			t.Fatalf("cohort outcome: %v", err)
		}
	}
	if err := db.Set([]byte("later"), []byte("v")); !errors.Is(err, ErrDatabaseFailed) || errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("later write: %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for i := 0; i < writers; i++ {
		if _, ok, err := db.Get([]byte(fmt.Sprintf("key%d", i))); err != nil || !ok {
			t.Fatalf("recovered key %d: %v %v", i, ok, err)
		}
	}
	if _, ok, err := db.Get([]byte("later")); err != nil || ok {
		t.Fatalf("later write applied: %v %v", ok, err)
	}
}
