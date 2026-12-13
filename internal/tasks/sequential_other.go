//go:build !linux || !amd64

package tasks

import (
	"context"
	"io"
	"os"
)

func placeSequentialOutput(context.Context, *os.Root, string, int64) (*os.File, string, error) {
	return nil, "", placementUnavailable
}

func openSequentialDirect(*os.File) (io.WriterAt, func(), error) {
	return nil, nil, placementUnavailable
}
func sequentialBuffer(int) ([]byte, func(), error) { return nil, nil, placementUnavailable }
func punchSequential(*os.File, int64, int64) error { return placementUnavailable }
