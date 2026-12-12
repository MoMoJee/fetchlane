//go:build !linux && !windows

package store

import (
	"errors"
	"os"
)

func LockDatabase(string) (*os.File, error) {
	return nil, errors.New("exclusive writer locking supports Linux and Windows")
}
