//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// A mapping is outside the Go heap. Size both its pool and active readers from
// the smaller of host RAM and visible cgroup v2 ceilings, once per service.
func mappingSlots() int {
	var host unix.Sysinfo_t
	var ram uint64
	if unix.Sysinfo(&host) == nil {
		ram = host.Totalram * uint64(host.Unit)
	}
	group, _ := os.ReadFile("/proc/self/cgroup")
	return slotsForRAM(memoryCeiling(ram, "/sys/fs/cgroup", string(group)))
}

func slotsForRAM(ram uint64) int {
	if ram == 0 {
		return verifySlots
	}
	// Allow one eighth of RAM for the normal 16 MiB ranges. Legacy 32 MiB
	// ranges can temporarily use more. Always admit one for forward progress.
	return int(max(1, min(uint64(verifySlots), ram/(128<<20))))
}

func memoryCeiling(ram uint64, root, membership string) uint64 {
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
		if raw, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
			n, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64)
			if err == nil && n > 0 && (ram == 0 || n < ram) {
				ram = n
			}
		}
		if dir == root || filepath.Dir(dir) == dir {
			break
		}
	}
	return ram
}
