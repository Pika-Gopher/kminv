package kminv

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

// ErrDatabaseLocked is returned when another instance or process already holds
// the exclusive lock for the database path.
var ErrDatabaseLocked = errors.New("database is already locked")

var (
	activeLocksMu sync.Mutex
	activeLocks   = make(map[string]struct{})
)

type fileLock struct {
	key      string
	file     *os.File
	released bool
}

func acquireFileLock(lockPath string) (*fileLock, error) {
	absPath, err := filepath.Abs(lockPath)
	if err != nil {
		return nil, fmt.Errorf("resolve lock path: %w", err)
	}
	key := normalizeLockKey(absPath)

	activeLocksMu.Lock()
	if _, exists := activeLocks[key]; exists {
		activeLocksMu.Unlock()
		return nil, fmt.Errorf("%w: %s", ErrDatabaseLocked, lockPath)
	}
	activeLocks[key] = struct{}{}
	activeLocksMu.Unlock()

	file, err := os.OpenFile(absPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		unregisterActiveLock(key)
		return nil, fmt.Errorf("open lock file: %w", err)
	}

	if err := lockFileExclusive(file); err != nil {
		_ = file.Close()
		unregisterActiveLock(key)
		if errors.Is(err, ErrDatabaseLocked) {
			return nil, fmt.Errorf("%w: %s", ErrDatabaseLocked, lockPath)
		}
		return nil, fmt.Errorf("acquire lock file: %w", err)
	}

	return &fileLock{
		key:  key,
		file: file,
	}, nil
}

func (l *fileLock) release() error {
	if l == nil || l.released {
		return nil
	}
	l.released = true
	defer unregisterActiveLock(l.key)

	unlockErr := unlockFile(l.file)
	closeErr := l.file.Close()
	return errors.Join(unlockErr, closeErr)
}

func unregisterActiveLock(key string) {
	activeLocksMu.Lock()
	delete(activeLocks, key)
	activeLocksMu.Unlock()
}