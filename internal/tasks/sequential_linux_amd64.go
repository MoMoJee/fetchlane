//go:build linux && amd64

package tasks

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	topDirectory        = 0x00020000 // FS_TOPDIR_FL
	ioctlFiemap         = 0xc020660b // FS_IOC_FIEMAP on Linux amd64
	placementProbeSize  = 16 << 20
	placementCandidates = 32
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

func placeSequentialOutput(ctx context.Context, root *os.Root, scratch string, size int64) (file *os.File, name string, report placementResult, err error) {
	if err := root.RemoveAll(scratch); err != nil {
		return nil, "", report, err
	}
	if err := root.Mkdir(scratch, 0700); err != nil {
		return nil, "", report, err
	}
	defer func() {
		if file == nil {
			_ = root.RemoveAll(scratch)
		}
	}()
	dir, err := root.Open(scratch)
	if err != nil {
		return nil, "", report, err
	}
	defer dir.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return nil, "", report, err
	}
	if fs.Type != unix.EXT4_SUPER_MAGIC || fs.Bsize <= 0 || fs.Blocks == 0 {
		return nil, "", report, placementUnavailable
	}
	capacity := float64(fs.Blocks) * float64(fs.Bsize)
	if fs.Bavail < uint64((size+fs.Bsize-1)/fs.Bsize) {
		return nil, "", report, placementUnavailable
	}
	flags, err := unix.IoctlGetInt(int(dir.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return nil, "", report, placementError(err)
	}
	if err := unix.IoctlSetPointerInt(int(dir.Fd()), unix.FS_IOC_SETFLAGS, flags|topDirectory); err != nil {
		return nil, "", report, placementError(err)
	}

	type probe struct {
		name  string
		stats placementStats
	}
	var probes []probe
	sampleSize := min(size, int64(placementProbeSize))
	probeBlocks := uint64((sampleSize + fs.Bsize - 1) / fs.Bsize)
	neededBlocks := uint64((size + fs.Bsize - 1) / fs.Bsize)
	// Hold short probes until the winner is chosen. When the volume is tight,
	// reserve room for at least one full extension instead of filling it up.
	count := min(uint64(placementCandidates), 1+(fs.Bavail-neededBlocks)/probeBlocks)
	front := 0
	for i := uint64(0); i < count; i++ {
		if err := ctx.Err(); err != nil {
			return nil, "", report, err
		}
		candidate := filepath.Join(scratch, fmt.Sprintf("zone-%02d", i))
		if err := root.Mkdir(candidate, 0700); err != nil {
			return nil, "", report, err
		}
		pathname := filepath.Join(candidate, "data")
		f, err := root.OpenFile(pathname, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, "", report, err
		}
		err = unix.Fallocate(int(f.Fd()), 0, 0, sampleSize)
		if err != nil {
			f.Close()
			if len(probes) > 0 && (errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT)) {
				break
			}
			return nil, "", report, placementError(err)
		}
		stats, err := allocationMap(f, sampleSize, capacity)
		f.Close()
		if err != nil {
			return nil, "", report, placementError(err)
		}
		probes = append(probes, probe{pathname, stats})
		if stats.preferred() {
			front++
		}
		if len(probes) >= 8 && front >= 4 {
			break
		}
	}
	report.probes = len(probes)
	sort.SliceStable(probes, func(i, j int) bool { return probes[i].stats.betterThan(probes[j].stats) })
	if len(probes) > 0 {
		report.bestProbe = probes[0].stats
	}
	var best *os.File
	var bestName string
	defer func() {
		if best != nil && file != best {
			best.Close()
		}
	}()
	checked := 0
	for _, candidate := range probes {
		// Extending an inode keeps its allocated prefix. A probe beyond the
		// physical ceiling cannot be recovered by allocating a longer tail.
		if candidate.stats.Max > maxPlacementEndPct {
			continue
		}
		if best != nil && checked >= 8 {
			break
		}
		checked++
		if err := ctx.Err(); err != nil {
			return nil, "", report, err
		}
		if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
			return nil, "", report, err
		}
		if fs.Bavail < neededBlocks-probeBlocks {
			break
		}
		f, err := root.OpenFile(candidate.name, os.O_RDWR, 0600)
		if err != nil {
			return nil, "", report, err
		}
		err = unix.Fallocate(int(f.Fd()), 0, 0, size)
		if err != nil {
			truncateErr := f.Truncate(sampleSize)
			f.Close()
			if truncateErr != nil {
				return nil, "", report, errors.Join(err, truncateErr)
			}
			if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
				report.attempts = append(report.attempts, placementAttempt{outcome: "insufficient_space"})
				continue
			}
			return nil, "", report, placementError(err)
		}
		stats, err := allocationMap(f, size, capacity)
		if err != nil && !errors.Is(err, placementUnavailable) {
			f.Close()
			return nil, "", report, placementError(err)
		}
		if err == nil && stats.acceptable(size) && (best == nil || stats.betterThan(report.selected)) {
			report.attempts = append(report.attempts, placementAttempt{stats, "retained"})
			if best != nil {
				shrink := best.Truncate(sampleSize)
				best.Close()
				if shrink != nil {
					f.Close()
					return nil, "", report, shrink
				}
			}
			best, bestName, report.selected = f, candidate.name, stats
			if stats.preferred() {
				break
			}
			continue
		}
		outcome := "inferior"
		if err != nil {
			outcome = "incomplete_map"
		} else if !stats.acceptable(size) {
			outcome = "slow_region"
		}
		report.attempts = append(report.attempts, placementAttempt{stats, outcome})
		// Release the rejected extension, but keep its original probe pinned
		// so later candidates are still in their earlier allocation groups.
		shrink := f.Truncate(sampleSize)
		f.Close()
		if shrink != nil {
			return nil, "", report, shrink
		}
	}
	if best == nil {
		return nil, "", report, placementUnavailable
	}
	return best, bestName, report, nil
}

type directOutput struct{ io.WriterAt }

func (d directOutput) WriteAt(p []byte, offset int64) (int, error) {
	n, err := d.WriterAt.WriteAt(p, offset)
	return n, placementError(err)
}

func openSequentialDirect(out *os.File) (io.WriterAt, func(), error) {
	direct, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", out.Fd()), os.O_WRONLY|unix.O_DIRECT, 0)
	if err != nil {
		return nil, nil, placementError(err)
	}
	return directOutput{direct}, func() { direct.Close() }, nil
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
