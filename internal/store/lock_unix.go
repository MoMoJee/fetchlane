//go:build linux || darwin

package store

import (
	"fmt"
	"golang.org/x/sys/unix"
	"os"
)

func LockDatabase(path string) (*os.File, error) {
	f, err := os.OpenFile(path+".fetchlane.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("another FetchLane writer holds the database lock: %w", err)
	}
	return f, nil
}
