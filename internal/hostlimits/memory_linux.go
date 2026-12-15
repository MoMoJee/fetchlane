//go:build linux && (amd64 || arm64 || loong64 || riscv64)

// Package hostlimits reads visible Linux memory limits without changing them.
package hostlimits

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// HostRAM returns physical RAM in bytes or zero when unavailable.
func HostRAM() uint64 {
	var host unix.Sysinfo_t
	if unix.Sysinfo(&host) == nil {
		return host.Totalram * uint64(host.Unit)
	}
	return 0
}

// WalkCgroup visits the visible cgroup v2 ancestors from leaf to root.
func WalkCgroup(root, membership string, visit func(string)) {
	relative := ""
	for line := range strings.SplitSeq(membership, "\n") {
		if path, ok := strings.CutPrefix(line, "0::/"); ok {
			relative = filepath.Clean(path)
			if !filepath.IsLocal(relative) {
				relative = ""
			}
			break
		}
	}
	root = filepath.Clean(root)
	for dir := filepath.Join(root, relative); ; dir = filepath.Dir(dir) {
		visit(dir)
		if dir == root || filepath.Dir(dir) == dir {
			break
		}
	}
}

// Memory returns zero for an unknown budget. A literal zero in a cgroup
// is restrictive, so represent that as the smallest positive value.
func Memory(ram uint64, root, group string, high bool) uint64 {
	keys := []string{"memory.max"}
	if high {
		keys = append(keys, "memory.high")
	}
	WalkCgroup(root, group, func(dir string) {
		for _, name := range keys {
			raw, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			n, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
			if err == nil && (ram == 0 || n < ram) {
				ram = max(1, n)
			}
		}
	})
	return ram
}

// CurrentMemory includes both high and hard limits for the current process.
func CurrentMemory() uint64 {
	group, _ := os.ReadFile("/proc/self/cgroup")
	return Memory(HostRAM(), "/sys/fs/cgroup", string(group), true)
}
