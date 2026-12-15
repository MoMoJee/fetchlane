//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestMappingCeilings(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "group", "leaf"), 0700); err != nil {
		t.Fatal(err)
	}
	put := func(dir, text string) {
		if err := os.WriteFile(filepath.Join(root, dir, "memory.max"), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	group := "0::/group/leaf\n"
	check := func(host uint64, path string, want int) {
		t.Helper()
		got := slotsForRAM(memoryCeiling(host, root, path))
		if got != want {
			t.Fatalf("%q got %d, want %d", path, got, want)
		}
	}
	check(0, "", 16)
	check(64<<20, group, 1)
	put("", "max\n")
	put("group", "536870912\n")
	put("group/leaf", "max")
	check(16<<30, group, 4)
	check(256<<20, group, 2)
	put("group/leaf", "402653184")
	check(16<<30, group, 3)
	put("group/leaf", "malformed")
	check(16<<30, group, 4)
	put("", "1073741824")
	check(0, "0::/\n", 8)
	check(32<<30, "0::/../../other", 8)
}

func TestMappingAdmissionAndCancel(t *testing.T) {
	q := writeAdmission{limit: 1}
	if err := q.acquire(t.Context(), "a", 16<<20); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := q.acquire(ctx, "b", 16<<20); err != context.Canceled {
		t.Fatal(err)
	}
	q.release()
	if q.count() != 0 {
		t.Fatal("leaked slot")
	}
}

func TestRotationalQueue(t *testing.T) {
	if nonRotatingDevice("") {
		t.Fatal("missing device classified as flash")
	}
	root := t.TempDir()
	disk := filepath.Join(root, "disk")
	for _, dir := range []string{"queue", "p1"} {
		if err := os.MkdirAll(filepath.Join(disk, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(disk, "p1", "partition"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "8:1")
	if err := os.Symlink(filepath.Join("disk", "p1"), link); err != nil {
		t.Fatal(err)
	}
	if nonRotatingDevice(link) {
		t.Fatal("missing flag treated as flash")
	}
	for _, flag := range []string{"1", "0\n", "unknown"} {
		if err := os.WriteFile(filepath.Join(disk, "queue", "rotational"), []byte(flag), 0600); err != nil {
			t.Fatal(err)
		}
		want := flag == "0\n"
		if nonRotatingDevice(disk) != want || nonRotatingDevice(link) != want {
			t.Fatal(flag)
		}
	}
}

func TestMappingSmallQueue(t *testing.T) {
	t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", "")
	q := newSequenceQueue()
	q.verify.limit = slotsForRAM(256 << 20)
	buffers := q.attachBuffers()
	defer q.detachBuffers()
	if cap(buffers) != 2 || q.verify.capacity() != 2 || cap(q.writes) != sequentialWriteSlots {
		t.Fatal("unexpected small-volume limits")
	}
}

func TestPlacementUnsupportedVolume(t *testing.T) {
	dir, err := os.MkdirTemp("/dev/shm", "fetchlane-volume-*")
	if err != nil {
		t.Skip("tmpfs unavailable")
	}
	defer os.Remove(dir)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	var fs unix.Statfs_t
	if unix.Statfs(dir, &fs) != nil || fs.Type != unix.TMPFS_MAGIC {
		t.Skip("not tmpfs")
	}
	f, _, _, err := placeSequentialOutput(t.Context(), root, "reserve", 16<<20)
	if f != nil {
		f.Close()
		t.Fatal("direct path enabled on tmpfs")
	}
	if !errors.Is(err, placementUnavailable) {
		t.Fatal("expected ordinary publication fallback", err)
	}
	if _, err := root.Stat("reserve"); !os.IsNotExist(err) {
		t.Fatal("stale reservation", err)
	}
}

func TestPlacementLayout(t *testing.T) {
	if unsafe.Offsetof(fiemapQuery{}.extents) != 32 || unsafe.Sizeof(fiemapExtent{}) != 56 {
		t.Fatal("unexpected Linux FIEMAP ABI")
	}
}
