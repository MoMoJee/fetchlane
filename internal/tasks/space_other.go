//go:build !linux && !darwin && !windows

package tasks

import "errors"

func availableSpace(string) (int64, error) {
	return 0, errors.New("disk space query not supported on this platform")
}
