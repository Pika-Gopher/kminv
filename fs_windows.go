//go:build windows

package kminv

import "golang.org/x/sys/windows"

func (osStorageFS) Rename(oldpath, newpath string) error {
	from, err := windows.UTF16PtrFromString(oldpath)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(newpath)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_REPLACE_EXISTING|windows.MOVEFILE_WRITE_THROUGH)
}

func (osStorageFS) SyncDir(dir string) error {
	return nil
}

func (osStorageFS) NeedsCloseBeforeRename() bool {
	return true
}