//go:build !linux || !(amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"context"
	"io"
	"os"
)

func mappingSlots() int { return verifySlots }

func placeSequentialOutput(context.Context, *os.Root, string, int64) (*os.File, string, placementResult, error) {
	return nil, "", placementResult{}, placementUnavailable
}

func openSequentialDirect(*os.File) (io.WriterAt, func(), error) {
	return nil, nil, placementUnavailable
}
func sequentialBuffer(int) ([]byte, func(), error) { return nil, nil, placementUnavailable }
func punchSequential(*os.File, int64, int64) error { return placementUnavailable }
