//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestAdaptiveResourcesOptIn(t *testing.T) {
	for _, value := range []string{"", "0", "true", "1"} {
		t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", value)
		q := newSequenceQueue()
		if (q.resources != nil) != (value == "1") {
			t.Fatalf("unexpected resource mode for %q", value)
		}
		if q.resources != nil {
			limits := q.resources.sample()
			if limits.cpu < 1 || limits.cpu > runtime.GOMAXPROCS(0) || limits.memory < 1 || limits.memory > verifySlots {
				t.Fatalf("invalid live limits %+v", limits)
			}
		}
	}
}

func TestAdaptiveLimitsDuringBatch(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "parent/leaf"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", "1")
	synctest.Test(t, func(t *testing.T) {
		put := func(path, value string) {
			t.Helper()
			if err := os.WriteFile(filepath.Join(root, path), []byte(value), 0600); err != nil {
				t.Fatal(err)
			}
		}
		put("parent/leaf/cpu.max", "max 100000")
		put("parent/cpu.max", "150000 100000\n")
		put("memory.max", "1073741824")
		type inputs struct {
			procs, affinity int
			group           string
		}
		in := inputs{20, 24, "0::/parent/leaf\n"}
		var current atomic.Value
		current.Store(in)
		var samples atomic.Int32
		q := newSequenceQueue()
		q.resources.sample = func() resourceLimits {
			samples.Add(1)
			v := current.Load().(inputs)
			return readResourceLimits(root, v.group, 8<<30, v.procs, v.affinity)
		}
		pool := q.attachBuffers()
		defer func() {
			for q.batches > 0 {
				q.detachBuffers()
			}
		}()
		for range 100 {
			if q.attachBuffers() != pool {
				t.Fatal("batches started independent pools")
			}
			q.detachBuffers()
		}
		synctest.Sleep(resourceInterval / 2)
		if samples.Load() != 1 || q.verify.capacity() != 2 {
			t.Fatalf("initial samples=%d capacity=%d", samples.Load(), q.verify.capacity())
		}
		next := func(want int) {
			t.Helper()
			before := samples.Load()
			current.Store(in)
			synctest.Sleep(resourceInterval)
			if samples.Load() != before+1 || q.verify.capacity() != want || cap(q.buffers) != want {
				t.Fatalf("samples=%d verify=%d pool=%d, want one update to %d", samples.Load()-before, q.verify.capacity(), cap(q.buffers), want)
			}
		}
		put("parent/cpu.max", "max 100000")
		next(8)
		put("parent/memory.high", "402653184")
		next(3)
		put("parent/leaf/memory.max", "268435456")
		next(2)
		put("parent/leaf/cpu.max", "25000 100000")
		next(1)
		put("parent/leaf/cpu.max", "50000 0")
		put("parent/leaf/memory.max", "max")
		put("parent/memory.high", "max")
		in.affinity = 4
		next(4)
		in.procs = 2
		next(2)
		in.procs, in.affinity = 20, 0
		put("memory.max", "max")
		next(verifySlots)
		put("parent/memory.high", "0")
		next(1)
		in.group = "0::/\n"
		next(verifySlots)
		before := samples.Load()
		q.detachBuffers()
		q.attachBuffers()
		q.detachBuffers()
		synctest.Sleep(3 * resourceInterval)
		if samples.Load() != before || q.buffers != nil {
			t.Fatal("short batches bypassed cache or sampler outlived last batch")
		}
	})
}

func TestAdaptiveSharedMappingDrain(t *testing.T) {
	t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", "1")
	synctest.Test(t, func(t *testing.T) {
		q := newSequenceQueue()
		var slots atomic.Int32
		slots.Store(3)
		q.resources.sample = func() resourceLimits { return resourceLimits{cpu: 8, memory: int(slots.Load())} }
		a := sequenceBatch{queue: q, buffers: q.attachBuffers()}
		defer q.detachBuffers()
		b := sequenceBatch{queue: q, buffers: q.attachBuffers()}
		defer q.detachBuffers()
		borrow := func(batch *sequenceBatch) ([]byte, func()) {
			t.Helper()
			buf, free, err := batch.borrow(16 << 20)
			if err != nil {
				t.Fatal(err)
			}
			return buf, free
		}
		first, releaseFirst := borrow(&a)
		second, releaseSecond := borrow(&b)
		_, releaseThird := borrow(&a)
		first[0], second[0] = 1, 2
		releaseThird()
		slots.Store(1)
		synctest.Sleep(resourceInterval)
		if len(q.buffers) != 0 || first[0] != 1 || second[0] != 2 {
			t.Fatal("shrink should evict only idle mappings")
		}
		releaseFirst()
		if len(q.buffers) != 0 {
			t.Fatal("retained excess mapping while draining")
		}
		releaseSecond()
		slots.Store(4)
		synctest.Sleep(resourceInterval)
		reused, release := borrow(&a)
		if &reused[0] != &second[0] {
			t.Fatal("existing batch did not reuse other batch's mapping after growth")
		}
		release()
		synctest.Sleep(resourceInterval)
		if len(q.buffers) != 1 {
			t.Fatal("freshly reused mapping was evicted")
		}
		synctest.Sleep(resourceInterval)
		if len(q.buffers) != 0 || q.resources.loans != 0 {
			t.Fatal("inactive batch retained mappings")
		}
	})
}

func TestAdaptiveUnpooledRanges(t *testing.T) {
	t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", "1")
	q := newSequenceQueue()
	q.resources.sample = func() resourceLimits { return resourceLimits{cpu: 1, memory: 1} }
	b := sequenceBatch{queue: q, buffers: q.attachBuffers()}
	defer q.detachBuffers()
	for _, size := range []int{256 << 10, 32 << 20} {
		_, release, err := b.borrow(pooledMappingSize)
		if err != nil {
			t.Fatal(err)
		}
		release()
		data, release, err := b.borrow(size)
		if err != nil {
			t.Fatal(err)
		}
		if len(data) != size || len(b.buffers) != 0 {
			t.Error("nonstandard range did not displace the idle block")
		}
		release()
		if len(b.buffers) != 0 {
			t.Fatal("cached a nonstandard mapping")
		}
	}
}

func TestAdaptiveAdmissionResizeAndCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := writeAdmission{limit: 1}
		if err := q.acquire(t.Context(), "a", 1); err != nil {
			t.Fatal(err)
		}
		wait := func(ctx context.Context) <-chan error {
			done := make(chan error, 1)
			go func() { done <- q.acquire(ctx, "b", 1) }()
			synctest.Wait()
			return done
		}
		second := wait(t.Context())
		q.resize(2)
		if err := <-second; err != nil || q.count() != 2 {
			t.Fatal("growth failed to wake a waiter", err)
		}
		q.resize(1)
		ctx, cancel := context.WithCancel(t.Context())
		canceled := wait(ctx)
		third := wait(t.Context())
		cancel()
		if err := <-canceled; err != context.Canceled {
			t.Fatal("queued cancellation", err)
		}
		q.release()
		synctest.Wait()
		if q.count() != 1 || len(q.pending) != 1 {
			t.Fatal("shrink admitted work before excess holders drained")
		}
		q.release()
		if err := <-third; err != nil {
			t.Fatal(err)
		}
		q.release()
		if q.count() != 0 || len(q.pending) != 0 {
			t.Fatal("slot leak")
		}
	})
}

func TestAdaptiveConcurrentResize(t *testing.T) {
	t.Setenv("FETCHLANE_ADAPTIVE_RESOURCES", "1")
	q := newSequenceQueue()
	q.resources.sample = func() resourceLimits { return resourceLimits{4, 4} }
	q.attachBuffers()
	defer q.detachBuffers()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			b := sequenceBatch{queue: q, buffers: q.attachBuffers()}
			defer q.detachBuffers()
			for range 40 {
				ctx, cancel := context.WithCancel(t.Context())
				go cancel()
				if err := q.verify.acquire(ctx, "a", 1); err == nil {
					q.verify.release()
				} else if err != context.Canceled {
					t.Error(err)
				}
				if err := q.verify.acquire(t.Context(), "b", 1); err != nil {
					t.Error(err)
					return
				}
				buf, free, err := b.borrow(16 << 20)
				if err == nil {
					buf[0]++
					free()
				} else {
					t.Error(err)
				}
				q.verify.release()
			}
		})
	}
	for i := range 80 {
		q.poolMu.Lock()
		q.applyLimits(resourceLimits{1 + i%4, 4})
		q.poolMu.Unlock()
		_ = q.verify.capacity()
		runtime.Gosched()
	}
	wg.Wait()
	q.poolMu.Lock()
	defer q.poolMu.Unlock()
	if q.resources.loans != 0 || q.verify.count() != 0 || len(q.buffers) > q.verify.capacity() {
		t.Fatal("resources not drained")
	}
}
