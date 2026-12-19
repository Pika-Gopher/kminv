package kminv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

type faultFS struct {
	base          storageFS
	onOpenFile    func(name string, flag int, perm os.FileMode) (storageFile, error)
	onRename      func(oldpath, newpath string) error
	onRemove      func(name string) error
	onSyncDir     func(dir string) error
	overrideClose *bool
}

func (f *faultFS) OpenFile(name string, flag int, perm os.FileMode) (storageFile, error) {
	if f.onOpenFile != nil {
		return f.onOpenFile(name, flag, perm)
	}
	return f.base.OpenFile(name, flag, perm)
}

func (f *faultFS) Rename(oldpath, newpath string) error {
	if f.onRename != nil {
		return f.onRename(oldpath, newpath)
	}
	return f.base.Rename(oldpath, newpath)
}

func (f *faultFS) Remove(name string) error {
	if f.onRemove != nil {
		return f.onRemove(name)
	}
	return f.base.Remove(name)
}

func (f *faultFS) SyncDir(dir string) error {
	if f.onSyncDir != nil {
		return f.onSyncDir(dir)
	}
	return f.base.SyncDir(dir)
}

func (f *faultFS) NeedsCloseBeforeRename() bool {
	if f.overrideClose != nil {
		return *f.overrideClose
	}
	return f.base.NeedsCloseBeforeRename()
}

func boolPtr(v bool) *bool { return &v }

func TestCloseWaitsForOnlineCompaction(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	started, resume := make(chan struct{}), make(chan struct{})
	fs := &faultFS{base: osStorageFS{}}
	fs.onOpenFile = func(name string, flag int, perm os.FileMode) (storageFile, error) {
		file, err := fs.base.OpenFile(name, flag, perm)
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
	if err := db.Set([]byte("key"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	compactDone := make(chan error, 1)
	go func() { compactDone <- db.compact(0) }()
	<-started
	if err := db.compact(0); !errors.Is(err, errCompactionRunning) {
		close(resume)
		<-compactDone
		t.Fatalf("concurrent Compact error = %v", err)
	}
	closeDone := make(chan error, 1)
	go func() { closeDone <- db.Close() }()
	select {
	case err := <-closeDone:
		close(resume)
		<-compactDone
		t.Fatalf("Close returned before compaction finished: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	close(resume)
	if err := <-compactDone; err != nil {
		t.Fatal(err)
	}
	if err := <-closeDone; err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	value, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(value) != "value" {
		t.Fatalf("Get after reopen = %q, %t, %v", value, ok, err)
	}
}

// This matrix injects failures after mutations committed while the snapshot
// copy was in progress. Reopening must recover every acknowledged mutation.
func TestOnlineCompactionFaultsPreserveConcurrentMutations(t *testing.T) {
	for _, phase := range []string{"success", "snapshot-sync", "final-sync", "rename", "directory-sync", "reopen"} {
		t.Run(phase, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.log")
			atSnapshot, resume := make(chan struct{}), make(chan struct{})
			injected := errors.New("injected " + phase)
			fs := &faultFS{base: osStorageFS{}}
			renamed := false
			fs.onOpenFile = func(name string, flag int, perm os.FileMode) (storageFile, error) {
				if name == path && renamed && phase == "reopen" {
					return nil, injected
				}
				file, err := fs.base.OpenFile(name, flag, perm)
				if err != nil || name != path+".compact" {
					return file, err
				}
				calls := 0
				return &faultFile{base: file, onSync: func() error {
					calls++
					if calls == 1 {
						close(atSnapshot)
						<-resume
						if phase == "snapshot-sync" {
							return injected
						}
					}
					if calls == 2 && phase == "final-sync" {
						return injected
					}
					return file.Sync()
				}}, nil
			}
			fs.onRename = func(old, new string) error {
				if phase == "rename" {
					return injected
				}
				if err := fs.base.Rename(old, new); err != nil {
					return err
				}
				renamed = true
				return nil
			}
			fs.onSyncDir = func(dir string) error {
				if phase == "directory-sync" {
					return injected
				}
				return fs.base.SyncDir(dir)
			}
			db, err := openWithFS(fs, path)
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			for _, key := range []string{"overwrite", "delete"} {
				if err := db.Set([]byte(key), []byte("old")); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan error, 1)
			go func() { done <- db.compact(0) }()
			<-atSnapshot
			for _, op := range []struct{ key, value string }{{"overwrite", "new"}, {"added", "new"}} {
				if err := db.Set([]byte(op.key), []byte(op.value)); err != nil {
					close(resume)
					<-done
					t.Fatal(err)
				}
			}
			if err := db.Delete([]byte("delete")); err != nil {
				close(resume)
				<-done
				t.Fatal(err)
			}
			close(resume)
			err = <-done
			if phase == "success" && err != nil {
				t.Fatal(err)
			}
			if phase != "success" && !errors.Is(err, injected) {
				t.Fatalf("compact error = %v, want %v", err, injected)
			}
			_ = db.Close()
			reopened, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reopened.Close()
			for _, key := range []string{"overwrite", "added"} {
				value, ok, err := reopened.Get([]byte(key))
				if err != nil || !ok || string(value) != "new" {
					t.Fatalf("Get(%s) = %q, %t, %v", key, value, ok, err)
				}
			}
			if _, ok, err := reopened.Get([]byte("delete")); err != nil || ok {
				t.Fatalf("deleted key present=%t err=%v", ok, err)
			}
		})
	}
}

func TestCompactFinalSyncFailureKeepsOriginalLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	fs := &faultFS{base: osStorageFS{}}
	fs.onOpenFile = func(name string, flag int, perm os.FileMode) (storageFile, error) {
		file, err := fs.base.OpenFile(name, flag, perm)
		if err != nil || name != path+".compact" {
			return file, err
		}
		count := 0
		return &faultFile{base: file, onSync: func() error {
			count++
			if count == 2 {
				return errors.New("injected final sync failure")
			}
			return file.Sync()
		}}, nil
	}
	db, err := openWithFS(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Set([]byte("key"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	if err := db.compact(0); err == nil {
		t.Fatal("expected final sync failure")
	}
	value, ok, err := db.Get([]byte("key"))
	if err != nil || !ok || string(value) != "value" {
		t.Fatalf("Get after failed compaction = %q, %t, %v", value, ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	value, ok, err = reopened.Get([]byte("key"))
	if err != nil || !ok || string(value) != "value" {
		t.Fatalf("reopened Get = %q, %t, %v", value, ok, err)
	}
}

func TestCompactOldLogCloseFailureMarksDatabaseFailed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)
	defer db.Close()
	if db.fs.NeedsCloseBeforeRename() {
		t.Skip("replacement closes the old log before rename")
	}
	if err := db.Set([]byte("key"), []byte("value")); err != nil {
		t.Fatal(err)
	}
	closeLog := db.closeLog
	db.closeLog = func() error {
		if err := closeLog(); err != nil {
			return err
		}
		return errors.New("injected close error")
	}
	if err := db.compact(0); err == nil {
		t.Fatal("expected close failure")
	}
	if _, _, err := db.Get([]byte("key")); err == nil {
		t.Fatal("Get should reject a failed database")
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	value, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(value) != "value" {
		t.Fatalf("reopened Get = %q, %t, %v", value, ok, err)
	}
}

func TestOnlineCompactionConcurrentReadersAndWriters(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "data.log"))
	defer db.Close()
	var wg sync.WaitGroup
	errs := make(chan error, 5)
	for worker := 0; worker < 4; worker++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			key := []byte(fmt.Sprintf("worker-%d", id))
			for i := 0; i < 100; i++ {
				value := []byte(fmt.Sprintf("value-%d", i))
				if err := db.Set(key, value); err != nil {
					errs <- err
					return
				}
				got, ok, err := db.Get(key)
				if err != nil || !ok || string(got) != string(value) {
					errs <- fmt.Errorf("Get(%s) = %q, %t, %v", key, got, ok, err)
					return
				}
			}
		}(worker)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			if err := db.compact(0); err != nil {
				errs <- err
				return
			}
		}
	}()
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	for i := 0; i < 4; i++ {
		key := []byte(fmt.Sprintf("worker-%d", i))
		got, ok, err := db.Get(key)
		if err != nil || !ok || string(got) != "value-99" {
			t.Errorf("final Get(%s) = %q, %t, %v", key, got, ok, err)
		}
	}
}

func TestCompactPrecopyRateLimit(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "data.log"))
	defer db.Close()
	if err := db.Set([]byte("key"), make([]byte, 4096)); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := db.compact(64 * 1024); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < 50*time.Millisecond {
		t.Fatalf("compaction finished in %v; pre-copy rate limit was not applied", elapsed)
	}
}

func TestCompactReplaysConcurrentMutations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	started, resume := make(chan struct{}), make(chan struct{})
	fs := &faultFS{base: osStorageFS{}}
	fs.onOpenFile = func(name string, flag int, perm os.FileMode) (storageFile, error) {
		if name == path+".compact" {
			close(started)
			<-resume
		}
		return fs.base.OpenFile(name, flag, perm)
	}
	db, err := openWithFS(fs, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, key := range []string{"change", "delete"} {
		if err := db.Set([]byte(key), []byte("old")); err != nil {
			t.Fatal(err)
		}
	}
	done := make(chan error, 1)
	go func() { done <- db.Compact() }()
	<-started
	if err := db.Set([]byte("change"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	if err := db.Delete([]byte("delete")); err != nil {
		t.Fatal(err)
	}
	if err := db.Set([]byte("added"), []byte("new")); err != nil {
		t.Fatal(err)
	}
	close(resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"change", "added"} {
		value, ok, err := db.Get([]byte(key))
		if err != nil || !ok || string(value) != "new" {
			t.Fatalf("Get(%s) = %q, %t, %v", key, value, ok, err)
		}
	}
	if _, ok, err := db.Get([]byte("delete")); err != nil || ok {
		t.Fatalf("deleted key: %t, %v", ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	value, ok, err := reopened.Get([]byte("change"))
	if err != nil || !ok || string(value) != "new" {
		t.Fatalf("reopened Get = %q, %t, %v", value, ok, err)
	}
	if _, ok, err := reopened.Get([]byte("delete")); err != nil || ok {
		t.Fatalf("reopened deleted key: %t, %v", ok, err)
	}
}

func TestCompactPacksHotKeysFirst(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "data.log"))
	defer db.Close()
	for _, key := range []string{"cold", "hot"} {
		if err := db.Set([]byte(key), []byte("value")); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 10; i++ {
		if _, _, err := db.Get([]byte("hot")); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.Compact(); err != nil {
		t.Fatal(err)
	}
	offset, _ := unpackIndexEntry(db.index["hot"])
	if offset != logHeaderSize {
		t.Fatalf("hot key offset = %d, want %d", offset, logHeaderSize)
	}
}

func TestCompactReclaimsDeadBytesAndPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	for i := 0; i < 20; i++ {
		if err := db.Set([]byte("hot"), []byte("value-overwrite-payload")); err != nil {
			t.Fatalf("Set(hot) error = %v", err)
		}
	}
	if err := db.Set([]byte("keep"), []byte("final")); err != nil {
		t.Fatalf("Set(keep) error = %v", err)
	}
	if err := db.Set([]byte("gone"), []byte("temp")); err != nil {
		t.Fatalf("Set(gone) error = %v", err)
	}
	if err := db.Delete([]byte("gone")); err != nil {
		t.Fatalf("Delete(gone) error = %v", err)
	}

	sizeBefore := db.fileSize
	if db.deadBytes() == 0 {
		t.Fatal("expected dead bytes before compaction")
	}

	if err := db.Compact(); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}

	if db.deadBytes() != 0 {
		t.Fatalf("deadBytes() after Compact = %d, want 0", db.deadBytes())
	}
	if db.fileSize >= sizeBefore {
		t.Fatalf("fileSize after Compact = %d, want < %d", db.fileSize, sizeBefore)
	}
	if db.compactionsCompleted != 1 || db.lastBytesBeforeCompact != sizeBefore || db.lastBytesAfterCompact != db.fileSize {
		t.Fatalf("unexpected compaction metrics: completed=%d before=%d after=%d",
			db.compactionsCompleted, db.lastBytesBeforeCompact, db.lastBytesAfterCompact)
	}
	assertFileSize(t, path, db.fileSize)

	// Verify reads and subsequent mutations on the compacted handle.
	if v, ok, err := db.Get([]byte("keep")); err != nil || !ok || string(v) != "final" {
		t.Fatalf("Get(keep) = (%q, %t, %v), want (final, true, nil)", v, ok, err)
	}
	if _, ok, err := db.Get([]byte("gone")); err != nil || ok {
		t.Fatalf("Get(gone) = (%t, %v), want (false, nil)", ok, err)
	}
	if err := db.Set([]byte("after"), []byte("ok")); err != nil {
		t.Fatalf("Set(after) post-compact error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestDB(t, path)
	defer reopened.Close()
	for k, want := range map[string]string{
		"hot":   "value-overwrite-payload",
		"keep":  "final",
		"after": "ok",
	} {
		if v, ok, err := reopened.Get([]byte(k)); err != nil || !ok || string(v) != want {
			t.Fatalf("reopened Get(%q) = (%q, %t, %v), want (%q, true, nil)", k, v, ok, err, want)
		}
	}
	if _, ok, err := reopened.Get([]byte("gone")); err != nil || ok {
		t.Fatalf("reopened Get(gone) = (%t, %v), want (false, nil)", ok, err)
	}
}

func TestCompactAllDeletedShrinksToHeader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	if err := db.Set([]byte("a"), []byte("123456")); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if err := db.Delete([]byte("a")); err != nil {
		t.Fatalf("Delete() error = %v", err)
	}
	if err := db.Compact(); err != nil {
		t.Fatalf("Compact() error = %v", err)
	}
	if db.fileSize != logHeaderSize || db.liveBytes != 0 || db.deadBytes() != 0 {
		t.Fatalf("after empty compact: size=%d live=%d dead=%d", db.fileSize, db.liveBytes, db.deadBytes())
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	assertFileSize(t, path, logHeaderSize)
}

func TestOpenRemovesOrphanCompactFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)
	if err := db.Set([]byte("k"), []byte("v")); err != nil {
		t.Fatalf("Set() error = %v", err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	orphan := path + ".compact"
	if err := os.WriteFile(orphan, []byte("partial-garbage"), 0o644); err != nil {
		t.Fatalf("WriteFile(orphan) error = %v", err)
	}

	reopened := openTestDB(t, path)
	defer reopened.Close()

	if _, err := os.Stat(orphan); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("orphan .compact still exists or unexpected stat error: %v", err)
	}
	if v, ok, err := reopened.Get([]byte("k")); err != nil || !ok || string(v) != "v" {
		t.Fatalf("Get(k) = (%q, %t, %v), want (v, true, nil)", v, ok, err)
	}
}

func TestCompactFaultMidWriteKeepsDBUsable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)
	if err := db.Set([]byte("k"), []byte("val")); err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	writeErr := errors.New("injected compact mid-write error")
	db.fs = &faultFS{
		base: osStorageFS{},
		onOpenFile: func(name string, flag int, perm os.FileMode) (storageFile, error) {
			f, err := osStorageFS{}.OpenFile(name, flag, perm)
			if err != nil || !strings.HasSuffix(name, ".compact") {
				return f, err
			}
			return &faultFile{
				base: f,
				onWriteAt: func(p []byte, off int64) (int, error) {
					n, _ := f.WriteAt(p[:4], off)
					return n, writeErr
				},
			}, nil
		},
	}

	if err := db.Compact(); !errors.Is(err, writeErr) {
		t.Fatalf("Compact() error = %v, want %v", err, writeErr)
	}
	if db.failed != nil {
		t.Fatalf("db.failed = %v, want nil", db.failed)
	}
	if v, ok, err := db.Get([]byte("k")); err != nil || !ok || string(v) != "val" {
		t.Fatalf("Get(k) after failed compact = (%q, %t, %v), want (val, true, nil)", v, ok, err)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestDB(t, path)
	defer reopened.Close()
	if v, ok, err := reopened.Get([]byte("k")); err != nil || !ok || string(v) != "val" {
		t.Fatalf("reopened Get(k) = (%q, %t, %v), want (val, true, nil)", v, ok, err)
	}
}

func TestCompactFaultSyncKeepsDBUsable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)
	if err := db.Set([]byte("k"), []byte("val")); err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	syncErr := errors.New("injected compact sync error")
	db.fs = &faultFS{
		base: osStorageFS{},
		onOpenFile: func(name string, flag int, perm os.FileMode) (storageFile, error) {
			f, err := osStorageFS{}.OpenFile(name, flag, perm)
			if err != nil || !strings.HasSuffix(name, ".compact") {
				return f, err
			}
			return &faultFile{
				base:   f,
				onSync: func() error { return syncErr },
			}, nil
		},
	}

	if err := db.Compact(); !errors.Is(err, syncErr) {
		t.Fatalf("Compact() error = %v, want %v", err, syncErr)
	}
	if db.failed != nil {
		t.Fatalf("db.failed = %v, want nil", db.failed)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestDB(t, path)
	defer reopened.Close()
	if v, ok, err := reopened.Get([]byte("k")); err != nil || !ok || string(v) != "val" {
		t.Fatalf("reopened Get(k) = (%q, %t, %v), want (val, true, nil)", v, ok, err)
	}
}

func TestCompactFaultRenameFailureModes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		closeBefore bool
		wantFailed  bool
	}{
		{name: "unix-style keeps handle open", closeBefore: false, wantFailed: false},
		{name: "windows-style closes handle first", closeBefore: true, wantFailed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "data.log")
			db := openTestDB(t, path)
			if err := db.Set([]byte("k"), []byte("val")); err != nil {
				t.Fatalf("Set() error = %v", err)
			}

			renameErr := errors.New("injected rename error")
			db.fs = &faultFS{
				base:          osStorageFS{},
				overrideClose: boolPtr(tc.closeBefore),
				onRename:      func(oldpath, newpath string) error { return renameErr },
			}

			if err := db.Compact(); !errors.Is(err, renameErr) {
				t.Fatalf("Compact() error = %v, want %v", err, renameErr)
			}
			if (db.failed != nil) != tc.wantFailed {
				t.Fatalf("db.failed = %v, wantFailed = %t", db.failed, tc.wantFailed)
			}
			if !tc.wantFailed {
				if v, ok, err := db.Get([]byte("k")); err != nil || !ok || string(v) != "val" {
					t.Fatalf("Get(k) = (%q, %t, %v), want (val, true, nil)", v, ok, err)
				}
			}
			_ = db.Close()

			// Next Open() must clean any leftover .compact and recover intact data.log.
			reopened := openTestDB(t, path)
			defer reopened.Close()
			if _, err := os.Stat(path + ".compact"); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("orphan .compact not removed on reopen: %v", err)
			}
			if v, ok, err := reopened.Get([]byte("k")); err != nil || !ok || string(v) != "val" {
				t.Fatalf("reopened Get(k) = (%q, %t, %v), want (val, true, nil)", v, ok, err)
			}
		})
	}
}

func TestCompactFaultPostRenameSyncDirEntersFailedAndRecoversCompacted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)
	for i := 0; i < 5; i++ {
		if err := db.Set([]byte("k"), []byte("latest")); err != nil {
			t.Fatalf("Set() error = %v", err)
		}
	}
	sizeBefore := db.fileSize

	syncDirErr := errors.New("injected syncdir error")
	db.fs = &faultFS{
		base:      osStorageFS{},
		onSyncDir: func(string) error { return syncDirErr },
	}

	if err := db.Compact(); !errors.Is(err, syncDirErr) {
		t.Fatalf("Compact() error = %v, want %v", err, syncDirErr)
	}
	if db.failed == nil {
		t.Fatal("db.failed = nil, want failed state after post-rename SyncDir failure")
	}
	_ = db.Close()

	reopened := openTestDB(t, path)
	defer reopened.Close()
	if reopened.fileSize >= sizeBefore {
		t.Fatalf("reopened fileSize = %d, expected compacted size < %d", reopened.fileSize, sizeBefore)
	}
	if v, ok, err := reopened.Get([]byte("k")); err != nil || !ok || string(v) != "latest" {
		t.Fatalf("reopened Get(k) = (%q, %t, %v), want (latest, true, nil)", v, ok, err)
	}
}

func TestCompactFaultPostRenameReopenEntersFailedAndRecoversCompacted(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)
	for i := 0; i < 5; i++ {
		if err := db.Set([]byte("k"), []byte("latest")); err != nil {
			t.Fatalf("Set() error = %v", err)
		}
	}
	sizeBefore := db.fileSize

	reopenErr := errors.New("injected reopen error")
	db.fs = &faultFS{
		base: osStorageFS{},
		onOpenFile: func(name string, flag int, perm os.FileMode) (storageFile, error) {
			if name == path {
				return nil, reopenErr
			}
			return osStorageFS{}.OpenFile(name, flag, perm)
		},
	}

	if err := db.Compact(); !errors.Is(err, reopenErr) {
		t.Fatalf("Compact() error = %v, want %v", err, reopenErr)
	}
	if db.failed == nil {
		t.Fatal("db.failed = nil, want failed state after post-rename reopen failure")
	}
	_ = db.Close()

	reopened := openTestDB(t, path)
	defer reopened.Close()
	if reopened.fileSize >= sizeBefore {
		t.Fatalf("reopened fileSize = %d, expected compacted size < %d", reopened.fileSize, sizeBefore)
	}
	if v, ok, err := reopened.Get([]byte("k")); err != nil || !ok || string(v) != "latest" {
		t.Fatalf("reopened Get(k) = (%q, %t, %v), want (latest, true, nil)", v, ok, err)
	}
}
