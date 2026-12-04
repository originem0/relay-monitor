package config

import (
	"errors"
	"os"
	"path/filepath"
)

var ErrInUse = errors.New("configuration is owned by a running process")

// Keep the lock file in place: unlinking a locked inode lets another writer
// lock a different inode at the same path. The OS releases the lock on exit.
func LockState(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = lockFile(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
