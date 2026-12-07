package kminv

import "os"

type storageFS interface {
	OpenFile(name string, flag int, perm os.FileMode) (storageFile, error)
	Rename(oldpath, newpath string) error
	Remove(name string) error
	SyncDir(dir string) error
	NeedsCloseBeforeRename() bool
}

type osStorageFS struct{}

func (osStorageFS) OpenFile(name string, flag int, perm os.FileMode) (storageFile, error) {
	return os.OpenFile(name, flag, perm)
}

func (osStorageFS) Remove(name string) error {
	return os.Remove(name)
}