//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/MoMoJee/fetchlane/internal/hostlimits"
	"golang.org/x/sys/unix"
)

// The default policy sizes the pool once per service, using only hard limits.
func mappingSlots() int {
	group, _ := os.ReadFile("/proc/self/cgroup")
	return slotsForRAM(memoryCeiling(hostlimits.HostRAM(), "/sys/fs/cgroup", string(group)))
}

func slotsForRAM(ram uint64) int {
	if ram == 0 {
		return verifySlots
	}
	// Allow one eighth of RAM for the normal 16 MiB ranges. Legacy 32 MiB
	// ranges can temporarily use more. Always admit one for forward progress.
	return int(max(1, min(uint64(verifySlots), ram/(128<<20))))
}

func memoryCeiling(ram uint64, root, group string) uint64 {
	return hostlimits.Memory(ram, root, group, false)
}

func newAdaptiveResources() *adaptiveResources {
	if os.Getenv("FETCHLANE_ADAPTIVE_RESOURCES") != "1" {
		return nil
	}
	return &adaptiveResources{sample: sampleResourceLimits}
}

func sampleResourceLimits() resourceLimits {
	group, _ := os.ReadFile("/proc/self/cgroup")
	var mask unix.CPUSet
	affinity := 0
	if unix.SchedGetaffinity(os.Getpid(), &mask) == nil {
		affinity = mask.Count()
	}
	return readResourceLimits("/sys/fs/cgroup", string(group), hostlimits.HostRAM(), runtime.GOMAXPROCS(0), affinity)
}

func readResourceLimits(root, membership string, ram uint64, procs, affinity int) resourceLimits {
	if affinity > 0 {
		procs = min(procs, affinity)
	}
	limits := resourceLimits{cpu: max(1, procs), memory: slotsForRAM(hostlimits.Memory(ram, root, membership, true))}
	hostlimits.WalkCgroup(root, membership, func(dir string) {
		raw, err := os.ReadFile(filepath.Join(dir, "cpu.max"))
		if err != nil {
			return
		}
		fields := strings.Fields(string(raw))
		if len(fields) != 2 {
			return
		}
		quota, qerr := strconv.ParseUint(fields[0], 10, 64)
		period, perr := strconv.ParseUint(fields[1], 10, 64)
		if qerr == nil && perr == nil && quota > 0 && period > 0 {
			// Round a fractional CPU up, including sub-core quotas.
			limits.cpu = int(min(uint64(limits.cpu), 1+(quota-1)/period))
		}
	})
	return limits
}
