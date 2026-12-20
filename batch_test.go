package kminv

import (
	"encoding/binary"
	"errors"
	"fmt"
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
		if err := <-results; err == nil {
			t.Fatal("expected cohort failure")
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
	if err := db.Write(b); err == nil {
		t.Fatal("expected failure")
	}
	if _, _, err := db.Get([]byte("a")); err == nil {
		t.Fatal("failed database allowed read")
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
