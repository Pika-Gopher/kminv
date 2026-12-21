package kminv

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type faultFile struct {
	base       storageFile
	onWriteAt  func(p []byte, off int64) (int, error)
	onSync     func() error
	onTruncate func(size int64) error
	onClose    func() error
}

func (f *faultFile) ReadAt(p []byte, off int64) (int, error) {
	return f.base.ReadAt(p, off)
}

func (f *faultFile) WriteAt(p []byte, off int64) (int, error) {
	if f.onWriteAt != nil {
		return f.onWriteAt(p, off)
	}
	return f.base.WriteAt(p, off)
}

func (f *faultFile) Stat() (os.FileInfo, error) {
	return f.base.Stat()
}

func (f *faultFile) Sync() error {
	if f.onSync != nil {
		return f.onSync()
	}
	return f.base.Sync()
}

func (f *faultFile) Truncate(size int64) error {
	if f.onTruncate != nil {
		return f.onTruncate(size)
	}
	return f.base.Truncate(size)
}

func (f *faultFile) Close() error {
	if f.onClose != nil {
		return f.onClose()
	}
	return f.base.Close()
}

func TestFaultPartialWriteRollsBackAndReopensCleanly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	if err := db.Set([]byte("key"), []byte("old")); err != nil {
		t.Fatalf("initial Set() error = %v", err)
	}
	sizeBefore, err := db.log.file.Stat()
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}

	writeErr := errors.New("injected partial write error")
	base := db.log.file
	db.log.file = &faultFile{
		base: base,
		onWriteAt: func(p []byte, off int64) (int, error) {
			// Write only the first 6 bytes to disk before failing.
			n, _ := base.WriteAt(p[:6], off)
			return n, writeErr
		},
	}

	if err := db.Set([]byte("key"), []byte("new")); !errors.Is(err, writeErr) {
		t.Fatalf("Set() error = %v, want %v", err, writeErr)
	}
	if db.failed != nil {
		t.Fatalf("db.failed = %v, want nil after confirmed rollback", db.failed)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	assertFileSize(t, path, sizeBefore.Size())

	reopened := openTestDB(t, path)
	defer reopened.Close()
	got, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(got) != "old" {
		t.Fatalf("reopened Get(key) = (%q, %t, %v), want (%q, true, nil)", got, ok, err, "old")
	}
}

func TestFaultPartialWriteWithFailedRollbackRecoversTailOnReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	if err := db.Set([]byte("key"), []byte("old")); err != nil {
		t.Fatalf("initial Set() error = %v", err)
	}
	sizeBefore, err := db.log.file.Stat()
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}

	writeErr := errors.New("injected partial write error")
	truncateErr := errors.New("injected truncate error")
	base := db.log.file
	db.log.file = &faultFile{
		base: base,
		onWriteAt: func(p []byte, off int64) (int, error) {
			n, _ := base.WriteAt(p[:6], off)
			return n, writeErr
		},
		onTruncate: func(int64) error {
			return truncateErr
		},
	}

	err = db.Set([]byte("key"), []byte("new"))
	if !errors.Is(err, writeErr) || !errors.Is(err, truncateErr) {
		t.Fatalf("Set() error = %v, want both write and truncate errors", err)
	}
	if db.failed == nil {
		t.Fatal("db.failed = nil, want failed state")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// Partial bytes remain on disk until Open() performs tail recovery.
	assertFileSize(t, path, sizeBefore.Size()+6)

	reopened := openTestDB(t, path)
	defer reopened.Close()
	assertFileSize(t, path, sizeBefore.Size())

	got, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(got) != "old" {
		t.Fatalf("reopened Get(key) = (%q, %t, %v), want (%q, true, nil)", got, ok, err, "old")
	}
}

func TestFaultShortWriteWithoutErrorRollsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	if err := db.Set([]byte("key"), []byte("old")); err != nil {
		t.Fatalf("initial Set() error = %v", err)
	}
	base := db.log.file
	db.log.file = &faultFile{
		base: base,
		onWriteAt: func(p []byte, off int64) (int, error) {
			return base.WriteAt(p[:3], off)
		},
	}

	if err := db.Set([]byte("key"), []byte("new")); err == nil {
		t.Fatal("Set() on short write error = nil, want error")
	}
	if db.failed != nil {
		t.Fatalf("db.failed = %v, want nil after rollback", db.failed)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestDB(t, path)
	defer reopened.Close()
	got, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(got) != "old" {
		t.Fatalf("reopened Get(key) = (%q, %t, %v), want (%q, true, nil)", got, ok, err, "old")
	}
}

func TestFaultRollbackSyncFailureMarksDatabaseFailed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	if err := db.Set([]byte("key"), []byte("old")); err != nil {
		t.Fatalf("initial Set() error = %v", err)
	}

	firstSyncErr := errors.New("mutation sync failed")
	rollbackSyncErr := errors.New("rollback sync failed")
	syncCalls := 0
	base := db.log.file
	db.log.file = &faultFile{
		base: base,
		onSync: func() error {
			syncCalls++
			if syncCalls == 1 {
				return firstSyncErr
			}
			return rollbackSyncErr
		},
	}

	err := db.Set([]byte("key"), []byte("new"))
	if !errors.Is(err, firstSyncErr) || !errors.Is(err, rollbackSyncErr) || !errors.Is(err, ErrWriteOutcomeUnknown) {
		t.Fatalf("Set() error = %v, want both sync errors and unknown outcome", err)
	}
	if db.failed == nil {
		t.Fatal("db.failed = nil, want failed state")
	}
	if _, _, err := db.Get([]byte("key")); err == nil {
		t.Fatal("Get() error = nil after rollback sync failure, want failed-database error")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	// Truncation ran before rollback sync failed, so reopen sees the prior value.
	reopened := openTestDB(t, path)
	defer reopened.Close()
	got, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(got) != "old" {
		t.Fatalf("reopened Get(key) = (%q, %t, %v), want (%q, true, nil)", got, ok, err, "old")
	}
}

func TestFaultDeleteSyncFailureRollsBackAndPersistsKeyOnReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	if err := db.Set([]byte("key"), []byte("value")); err != nil {
		t.Fatalf("Set() error = %v", err)
	}

	syncErr := errors.New("injected delete sync error")
	syncCalls := 0
	base := db.log.file
	db.log.file = &faultFile{
		base: base,
		onSync: func() error {
			syncCalls++
			if syncCalls == 1 {
				return syncErr
			}
			return base.Sync()
		},
	}

	if err := db.Delete([]byte("key")); !errors.Is(err, syncErr) {
		t.Fatalf("Delete() error = %v, want %v", err, syncErr)
	}
	if db.failed != nil {
		t.Fatalf("db.failed = %v, want nil after confirmed rollback", db.failed)
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestDB(t, path)
	defer reopened.Close()
	got, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(got) != "value" {
		t.Fatalf("reopened Get(key) = (%q, %t, %v), want (%q, true, nil)", got, ok, err, "value")
	}
}

// Documents the ambiguous write outcome: when a complete valid record reaches
// disk, Sync fails, and rollback Truncate also fails, the DB transitions to
// failed and returns an error, yet the valid record is recovered on reopen.
func TestFaultAmbiguousSyncAndRollbackFailureRecoversWrittenRecordOnReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "data.log")
	db := openTestDB(t, path)

	if err := db.Set([]byte("key"), []byte("old")); err != nil {
		t.Fatalf("initial Set() error = %v", err)
	}

	syncErr := errors.New("injected sync error")
	truncateErr := errors.New("injected truncate error")
	base := db.log.file
	db.log.file = &faultFile{
		base: base,
		onSync: func() error {
			return syncErr
		},
		onTruncate: func(int64) error {
			return truncateErr
		},
	}

	err := db.Set([]byte("key"), []byte("new"))
	if !errors.Is(err, syncErr) || !errors.Is(err, truncateErr) {
		t.Fatalf("Set() error = %v, want both sync and truncate errors", err)
	}
	if db.failed == nil {
		t.Fatal("db.failed = nil, want failed state")
	}
	if err := db.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}

	reopened := openTestDB(t, path)
	defer reopened.Close()
	got, ok, err := reopened.Get([]byte("key"))
	if err != nil || !ok || string(got) != "new" {
		t.Fatalf("reopened Get(key) = (%q, %t, %v), want (%q, true, nil)", got, ok, err, "new")
	}
}
