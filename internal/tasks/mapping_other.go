//go:build !linux || !(amd64 || arm64 || loong64 || riscv64)

package tasks

func newAdaptiveResources() *adaptiveResources { return nil }
