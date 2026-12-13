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

func allocationMap(file *os.File, size int64) (uint64, int, error) {
	var logical, first uint64
	count := 0
	for logical < uint64(size) {
		query := fiemapQuery{start: logical, length: uint64(size) - logical, flags: 1, count: 128}
		_, _, errno := unix.Syscall(unix.SYS_IOCTL, file.Fd(), ioctlFiemap, uintptr(unsafe.Pointer(&query)))
		runtime.KeepAlive(file)
		if errno != 0 {
			return 0, 0, errno
		}
		if query.mapped == 0 || query.mapped > uint32(len(query.extents)) {
			return 0, 0, placementUnavailable
		}
		for _, e := range query.extents[:query.mapped] {
			if e.logical != logical || e.physical == 0 || e.length == 0 || e.flags&0x10e != 0 || e.length > ^uint64(0)-logical {
				return 0, 0, placementUnavailable
			}
			if count == 0 {
				first = e.physical
			}
			count++
			logical += e.length
		}
	}
	return first, count, nil
}

func placementError(err error) error {
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOTTY) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EPERM) {
		return errors.Join(placementUnavailable, err)
	}
	return err
}

func placeSequentialOutput(ctx context.Context, root *os.Root, scratch string, size int64) (*os.File, string, error) {
	if err := root.RemoveAll(scratch); err != nil {
		return nil, "", err
	}
	if err := root.Mkdir(scratch, 0700); err != nil {
		return nil, "", err
	}
	placed := false
	defer func() {
		if !placed {
			_ = root.RemoveAll(scratch)
		}
	}()
	dir, err := root.Open(scratch)
	if err != nil {
		return nil, "", err
	}
	defer dir.Close()
	var fs unix.Statfs_t
	if err := unix.Fstatfs(int(dir.Fd()), &fs); err != nil {
		return nil, "", err
	}
	if fs.Type != unix.EXT4_SUPER_MAGIC || fs.Bsize <= 0 || fs.Bavail < uint64((size+fs.Bsize-1)/fs.Bsize) {
		return nil, "", placementUnavailable
	}
	flags, err := unix.IoctlGetInt(int(dir.Fd()), unix.FS_IOC_GETFLAGS)
	if err != nil {
		return nil, "", placementError(err)
	}
	if err := unix.IoctlSetPointerInt(int(dir.Fd()), unix.FS_IOC_SETFLAGS, flags|topDirectory); err != nil {
		return nil, "", placementError(err)
	}
	var best string
	var position uint64
	var fewest int
	// Keep the best 16 MiB probe allocated so the full reservation can extend
	// it. Release every losing probe before considering the next one.
	for i := 0; i < placementCandidates; i++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		candidate := filepath.Join(scratch, fmt.Sprintf("zone-%02d", i))
		if err := root.Mkdir(candidate, 0700); err != nil {
			return nil, "", err
		}
		f, err := root.OpenFile(filepath.Join(candidate, "data"), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return nil, "", err
		}
		err = unix.Fallocate(int(f.Fd()), 0, 0, placementProbeSize)
		if err != nil {
			f.Close()
			return nil, "", placementError(err)
		}
		start, count, err := allocationMap(f, placementProbeSize)
		f.Close()
		if err != nil {
			return nil, "", placementError(err)
		}
		if best == "" || count < fewest || count == fewest && start < position {
			if best != "" {
				if err := root.RemoveAll(best); err != nil {
					return nil, "", err
				}
			}
			best, position, fewest = candidate, start, count
		} else if err := root.RemoveAll(candidate); err != nil {
			return nil, "", err
		}
		if fewest == 1 && position/uint64(fs.Bsize) < fs.Blocks/4 {
			break
		}
	}
	name := filepath.Join(best, "data")
	f, err := root.OpenFile(name, os.O_RDWR, 0600)
	if err != nil {
		return nil, "", err
	}
	if err := unix.Fallocate(int(f.Fd()), 0, 0, size); err != nil {
		f.Close()
		return nil, "", placementError(err)
	}
	_, extents, err := allocationMap(f, size)
	// Large contiguous fallocate calls can still contain natural ext4 extent
	// lengths. Reject extreme fragmentation in addition to incomplete maps.
	if err != nil || extents > max(4, int(size/(32<<20))+1) {
		f.Close()
		if err != nil {
			return nil, "", placementError(err)
		}
		return nil, "", placementUnavailable
	}
	placed = true
	return f, name, nil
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
