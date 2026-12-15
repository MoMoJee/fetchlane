//go:build !linux && !windows && !darwin

package store

import (
	"errors"
	"os"
)

func LockDatabase(string) (*os.File, error) {
	return nil, errors.New("exclusive writer locking unsupported on this platform")
}
