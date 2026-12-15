//go:build !linux || !(amd64 || arm64 || loong64 || riscv64)

package baidu

func dataReceiveSize() int { return 0 }
