//go:build linux || darwin || windows

package store

import (
	"path/filepath"
	"testing"
)

func TestWriterLockRelease(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite")
	first, err := LockDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	if second, err := LockDatabase(path); err == nil {
		second.Close()
		first.Close()
		t.Fatal("writer lock allowed concurrent open")
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := LockDatabase(path)
	if err != nil {
		t.Fatal(err)
	}
	next.Close()
}
