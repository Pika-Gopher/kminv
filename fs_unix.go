//go:build unix

package kminv

import "os"

func (osStorageFS) Rename(oldpath, newpath string) error {
	return os.Rename(oldpath, newpath)
}

func (osStorageFS) SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	syncErr := d.Sync()
	closeErr := d.Close()
	if syncErr != nil {
		return syncErr
	}
	return closeErr
}

func (osStorageFS) NeedsCloseBeforeRename() bool {
	return false
}