//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	// Linux asm-generic ioctl layout, 32-byte fiemap header.
	ioctlFiemap             = 0xc020660b
	maxPlacementAllocations = 32
	placementTimeBudget     = 5 * time.Second
)

type fiemapExtent struct {
	logical, physical, length uint64
	reserved                  [2]uint64
	flags                     uint32
	pad                       [3]uint32
}

type fiemapQuery struct {
	start, length                  uint64
	flags, mapped, count, reserved uint32
	extents                        [128]fiemapExtent
}

type extentPlacement struct {
	logical, previousEnd uint64
	stats                placementStats
}

func (p *extentPlacement) append(e fiemapExtent, size uint64, capacity float64) error {
	const unsupportedExtent = 0x10e
	if e.logical != p.logical || e.physical == 0 || e.length == 0 || e.flags&unsupportedExtent != 0 || p.logical >= size {
		return placementUnavailable
	}
	length := min(e.length, size-p.logical)
	if length > ^uint64(0)-e.physical {
		return placementUnavailable
	}
	end := e.physical + length
	first, last := 100*float64(e.physical)/capacity, 100*float64(end)/capacity
	if p.stats.Extents == 0 {
		p.stats.First, p.stats.Min = first, first
	}
	if e.physical != p.previousEnd {
		p.stats.Runs++
	}
	p.stats.Last = last
	p.stats.Min = min(p.stats.Min, first)
	p.stats.Max = max(p.stats.Max, last)
	p.stats.Weighted += ((first + last) / 2) * float64(length) / float64(size)
	frontBytes := max(0, min(float64(end), capacity*preferredPlacementPct/100)-float64(e.physical))
	p.stats.Front15 += 100 * frontBytes / float64(size)
	p.stats.Extents++
	p.logical += length
	p.previousEnd = end
	return nil
}

func allocationMap(file *os.File, size int64, capacity float64) (placementStats, error) {
	var result extentPlacement
	for result.logical < uint64(size) {
		query := fiemapQuery{start: result.logical, length: uint64(size) - result.logical, flags: 1, count: 128}
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, file.Fd(), ioctlFiemap, uintptr(unsafe.Pointer(&query)))
		runtime.KeepAlive(file)
		if errno != 0 {
			return result.stats, errno
		}
		if query.mapped == 0 || query.mapped > uint32(len(query.extents)) {
			return result.stats, placementUnavailable
		}
		for _, e := range query.extents[:query.mapped] {
			if err := result.append(e, uint64(size), capacity); err != nil {
				return result.stats, err
			}
		}
	}
	return result.stats, nil
}

func placementError(err error) error {
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM) {
		return errors.Join(placementUnavailable, err)
	}
	return err
}

// FIEMAP offsets are relative to the volume. statfs excludes filesystem
// overhead and can put a valid extent beyond 100% on an almost full volume.
func placementDevice(f *os.File, fallback float64) (string, float64) {
	var st unix.Stat_t
	if unix.Fstat(int(f.Fd()), &st) != nil {
		return "", fallback
	}
	device := fmt.Sprintf("/sys/dev/block/%d:%d", unix.Major(st.Dev), unix.Minor(st.Dev))
	if raw, err := os.ReadFile(filepath.Join(device, "size")); err == nil {
		if sectors, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil && sectors > 0 {
			return device, float64(sectors) * 512
		}
	}
	return device, fallback
}

// A low physical address is only a placement hint for rotating storage.
func nonRotatingDevice(device string) bool {
	if device == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(device, "partition")); err == nil {
		// Preserve the sysfs symlink traversal before looking up the parent.
		device += "/.."
	}
	raw, err := os.ReadFile(device + "/queue/rotational")
	return err == nil && strings.TrimSpace(string(raw)) == "0"
}

func placeSequentialOutput(ctx context.Context, root *os.Root, scratch string, size int64) (file *os.File, name string, report placementResult, err error) {
	if err := root.RemoveAll(scratch); err != nil {
		return nil, "", report, err
	}
	if err := root.Mkdir(scratch, 0700); err != nil {
		return nil, "", report, err
	}
	name = filepath.Join(scratch, "data")
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		_ = root.RemoveAll(scratch)
		return nil, "", report, err
	}
	defer func() {
		if file == nil {
			f.Close()
			_ = root.RemoveAll(scratch)
		}
	}()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
		return nil, "", report, err
	}
	if fs.Type != unix.EXT4_SUPER_MAGIC || fs.Bsize <= 0 || fs.Blocks == 0 {
		return nil, "", report, placementUnavailable
	}
	device, capacity := placementDevice(f, float64(fs.Blocks)*float64(fs.Bsize))
	needed := uint64((size + fs.Bsize - 1) / fs.Bsize)
	if fs.Bavail < needed {
		return nil, "", report, placementUnavailable
	}
	deadline := time.Now().Add(placementTimeBudget)
	var previous placementStats
	for i := 0; i < maxPlacementAllocations; i++ {
		if err := ctx.Err(); err != nil {
			return nil, "", report, err
		}
		if err := unix.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
			return nil, "", report, placementError(err)
		}
		info, err := f.Stat()
		if err != nil {
			return nil, "", report, err
		}
		if info.Size() != size {
			return nil, "", report, placementUnavailable
		}
		stats, mapErr := allocationMap(f, size, capacity)
		if ctx.Err() != nil {
			return nil, "", report, ctx.Err()
		}
		if mapErr != nil {
			if errors.Is(placementError(mapErr), placementUnavailable) {
				// Fallocate has reserved the entire file. FIEMAP is used
				// for choosing physical placement, not for content access.
				report.attempts = append(report.attempts, placementAttempt{outcome: "unmapped"})
				report.outcome = "unmapped"
				return f, name, report, nil
			}
			return nil, "", report, placementError(mapErr)
		}
		if report.best.Extents == 0 || stats.betterThan(report.best) {
			report.best = stats
		}
		outcome := choosePlacementOutcome(stats, previous, size, i+1 == maxPlacementAllocations || !time.Now().Before(deadline))
		if i == 0 && (outcome == "advance_cursor" || outcome == "rotate_inode") && nonRotatingDevice(device) {
			outcome = "non_rotating"
		}
		if outcome == "advance_cursor" || outcome == "rotate_inode" {
			if err := unix.Fstatfs(int(f.Fd()), &fs); err != nil {
				return nil, "", report, err
			}
			// Keep the usable allocation when another writer could consume
			// the released space. In either case only one full copy exists.
			if fs.Bavail < needed/16 {
				outcome = "space_pressure"
			}
		}
		report.attempts = append(report.attempts, placementAttempt{stats, outcome})
		if outcome != "advance_cursor" && outcome != "rotate_inode" {
			report.selected, report.outcome = stats, outcome
			return f, name, report, nil
		}
		if err := f.Truncate(0); err != nil {
			return nil, "", report, err
		}
		if outcome == "rotate_inode" {
			// A pinned allocation goal may reuse exactly the same area.
			// Rotate only the empty inode and keep one full reservation.
			replacement := filepath.Join(scratch, fmt.Sprintf("data-%02d", i+1))
			next, err := root.OpenFile(replacement, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
			if err != nil {
				return nil, "", report, err
			}
			_ = f.Close()
			if err := root.Remove(name); err != nil {
				next.Close()
				return nil, "", report, err
			}
			f, name = next, replacement
		}
		previous = stats
	}
	return nil, "", report, placementUnavailable
}

type directOutput struct {
	io.WriterAt
	idle bool
}

const (
	ioPrioProcess = 1
	ioPrioIdle    = 3 << 13 // IOPRIO_PRIO_VALUE(IOPRIO_CLASS_IDLE, 0)
)

func setThreadIO(priority uintptr) error {
	_, _, errno := unix.Syscall(unix.SYS_IOPRIO_SET, ioPrioProcess, 0, priority)
	if errno != 0 {
		return errno
	}
	return nil
}

// Only the short-lived direct write goroutine changes its own priority. The
// runtime must never reuse a thread with a changed priority for API or DB work.
func idleDirectWrite() func() {
	runtime.LockOSThread()
	old, _, errno := unix.Syscall(unix.SYS_IOPRIO_GET, ioPrioProcess, 0, 0)
	if errno != 0 || old == ioPrioIdle || setThreadIO(ioPrioIdle) != nil {
		runtime.UnlockOSThread()
		return func() {}
	}
	return func() {
		if setThreadIO(old) == nil {
			runtime.UnlockOSThread()
		}
		// On restore failure the goroutine exits locked, retiring this thread.
	}
}

func (d directOutput) WriteAt(p []byte, offset int64) (int, error) {
	if d.idle {
		defer idleDirectWrite()()
	}
	n, err := d.WriterAt.WriteAt(p, offset)
	return n, placementError(err)
}

func openSequentialDirect(out *os.File) (io.WriterAt, func(), error) {
	direct, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", out.Fd()), os.O_WRONLY|unix.O_DIRECT, 0)
	if err != nil {
		return nil, nil, placementError(err)
	}
	mode := os.Getenv("FETCHLANE_BAIDU_IDLE_WRITES")
	output := directOutput{direct, mode == "1"}
	closeFile := func() { direct.Close() }
	if mode == "auto" {
		return newPressureWriter(out, output), closeFile, nil
	}
	return output, closeFile, nil
}

func sequentialBuffer(size int) ([]byte, func(), error) {
	buf, err := unix.Mmap(-1, 0, size, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return nil, nil, err
	}
	return buf, func() { _ = unix.Munmap(buf) }, nil
}

func punchSequential(file *os.File, offset, length int64) error {
	return unix.Fallocate(int(file.Fd()), unix.FALLOC_FL_KEEP_SIZE|unix.FALLOC_FL_PUNCH_HOLE, offset, length)
}
