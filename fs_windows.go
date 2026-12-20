//go:build windows

package kminv

import (
	"errors"
	"time"

	"golang.org/x/sys/windows"
)

const windowsRenameAttempts = 11

// Windows filesystem filters or other processes can briefly deny replacement
// after handles are closed. Retry only the two transient candidate errors, and
// propagate the last error unchanged if the bounded retry does not succeed.
func retryWindowsRename(rename func() error, pause func()) error {
	for attempt := 0; ; attempt++ {
		err := rename()
		if err == nil || attempt+1 == windowsRenameAttempts || (!errors.Is(err, windows.ERROR_ACCESS_DENIED) && !errors.Is(err, windows.ERROR_SHARING_VIOLATION)) {
			return err
		}
		pause()
	}
}

func (osStorageFS) Rename(oldpath, newpath string) error {
	from, err := windows.UTF16PtrFromString(oldpath)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(newpath)
	if err != nil {
		return err
	}
	return retryWindowsRename(func() error {
		return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
	}, func() { time.Sleep(5 * time.Millisecond) })
}

func (osStorageFS) SyncDir(dir string) error     { return nil }
func (osStorageFS) NeedsCloseBeforeRename() bool { return true }
