// Package durable writes files that must survive a crash or power loss.
package durable

import (
	"errors"
	"os"
	"path/filepath"
)

// UnsyncedError means the new contents are in place, for this process and
// any that starts later, but might not survive a power loss.
type UnsyncedError struct{ Err error }

func (e *UnsyncedError) Error() string {
	return "written, but not confirmed to survive a power loss: " + e.Err.Error()
}
func (e *UnsyncedError) Unwrap() error { return e.Err }

// Unsynced reports whether err is an UnsyncedError.
func Unsynced(err error) bool {
	var u *UnsyncedError
	return errors.As(err, &u)
}

// WriteFile replaces path with data, mode 600: it writes and syncs a
// temporary file, renames it over path, and syncs the directory so the
// rename itself is on disk. After an UnsyncedError path holds the new
// contents; after any other error, the old.
func WriteFile(path string, data []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	if err := SyncDir(filepath.Dir(path)); err != nil {
		return &UnsyncedError{err}
	}
	return nil
}

// SyncDir puts a directory's entries (new files, renames) on disk.
func SyncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	if err := d.Sync(); err != nil {
		d.Close()
		return err
	}
	return d.Close()
}
