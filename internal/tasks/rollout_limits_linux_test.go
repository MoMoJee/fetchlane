//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The launcher creates a fresh per-process leaf under a temporary user scope.
func TestRolloutLimits(t *testing.T) {
	leaf := os.Getenv("FETCHLANE_ROLLOUT_LEAF")
	if leaf == "" {
		t.Skip("run via scripts/adaptive_limits.sh")
	}
	pid := os.Getpid()
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil || !strings.HasPrefix(string(raw), "0::/") || leaf != "/sys/fs/cgroup"+strings.TrimSpace(string(raw)[3:]) || filepath.Base(leaf) != fmt.Sprintf("fl08-%d", pid) || !strings.HasSuffix(filepath.Dir(leaf), ".scope") {
		t.Fatal("expected private replay cgroup")
	}
	procs, err := os.ReadFile(filepath.Join(leaf, "cgroup.procs"))
	if err != nil || strings.TrimSpace(string(procs)) != fmt.Sprint(pid) {
		t.Fatal("group not exclusive")
	}
	var original unix.CPUSet
	if err := unix.SchedGetaffinity(pid, &original); err != nil {
		t.Fatal(err)
	}
	if original.Count() < 8 {
		t.Fatal("requires eight available CPUs")
	}
	var single unix.CPUSet
	for i := 0; i < 1024; i++ {
		if original.IsSet(i) {
			single.Set(i)
			break
		}
	}
	defer unix.SchedSetaffinity(pid, &original)
	q := newSequenceQueue()
	if q.resources == nil {
		t.Fatal("adaptive policy disabled")
	}
	b := sequenceBatch{queue: q, buffers: q.attachBuffers()}
	defer q.detachBuffers()
	change := func(key, value string, want int) {
		t.Helper()
		at := time.Now()
		var err error
		if key == "affinity" {
			mask := &original
			if value == "one" {
				mask = &single
			}
			err = unix.SchedSetaffinity(pid, mask)
		} else {
			err = os.WriteFile(filepath.Join(leaf, key), []byte(value), 0600)
		}
		if err != nil {
			t.Fatal(err)
		}
		for q.verify.capacity() != want && time.Since(at) < 4*time.Second {
			time.Sleep(10 * time.Millisecond)
		}
		elapsed := time.Since(at)
		q.poolMu.Lock()
		idle, loans := len(q.buffers), q.resources.loans
		q.poolMu.Unlock()
		t.Logf("%s=%s slots=%d elapsed=%v idle=%d loans=%d", key, value, q.verify.capacity(), elapsed, idle, loans)
		if q.verify.capacity() != want || elapsed > 4*time.Second || idle > max(0, want-loans) {
			t.Fatalf("expected %d slots within 4s", want)
		}
	}
	change("cpu.max", "800000 100000", 8)
	// Fill the pool and hold two slots over the shrink.
	var releases []func()
	for range 8 {
		if err := q.verify.acquire(t.Context(), "live", pooledMappingSize); err != nil {
			t.Fatal(err)
		}
		buf, release, err := b.borrow(pooledMappingSize)
		if err != nil {
			t.Fatal(err)
		}
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = 1
		}
		releases = append(releases, func() { release(); q.verify.release() })
	}
	for _, release := range releases[2:] {
		release()
	}
	change("cpu.max", "100000 100000", 1)
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := q.verify.acquire(ctx, "cancel", 1); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("admission during drain", err)
	}
	releases[0]()
	releases[1]()
	if err := q.verify.acquire(t.Context(), "resume", 1); err != nil {
		t.Fatal(err)
	}
	q.verify.release()
	change("cpu.max", "200000 100000", 2)
	change("cpu.max", "400000 100000", 4)
	change("cpu.max", "800000 100000", 8)
	change("memory.high", "402653184", 3)
	change("memory.max", "268435456", 2)
	change("memory.max", "536870912", 3)
	change("memory.high", "max", 4)
	change("affinity", "one", 1)
	change("affinity", "all", 4)
	change("memory.max", "4294967296", 8)
	change("cpu.max", "max 100000", min(16, original.Count()))
}
