//go:build linux && (amd64 || arm64 || loong64 || riscv64)

package tasks

import (
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"
)

type readSample struct{ count, millis uint64 }

// Block-layer read counters include other processes, not just FetchLane.
// Use the target volume's own counters even for partitions and logical volumes.
func deviceReads(path string) (readSample, bool) {
	b, err := os.ReadFile(path)
	if err != nil {
		return readSample{}, false
	}
	fields := strings.Fields(string(b))
	if len(fields) < 11 {
		return readSample{}, false
	}
	reads, e1 := strconv.ParseUint(fields[0], 10, 64)
	ms, e2 := strconv.ParseUint(fields[3], 10, 64)
	return readSample{reads, ms}, e1 == nil && e2 == nil
}

type pressureWriter struct {
	directOutput
	stat                     string
	flash                    bool
	last                     time.Time
	prev                     readSample
	valid                    bool
	yieldUntil, shallowUntil time.Time
}

func newPressureWriter(f *os.File, out directOutput) io.WriterAt {
	device, _ := placementDevice(f, 0)
	if device == "" {
		return out
	}
	p := &pressureWriter{directOutput: out, stat: device + "/stat", flash: nonRotatingDevice(device)}
	p.prev, p.valid = deviceReads(p.stat)
	if !p.valid {
		return out
	}
	return p
}

func (p *pressureWriter) observe(now time.Time, next readSample, ok bool) {
	prev, valid := p.prev, p.valid
	p.prev, p.valid = next, ok
	if !ok || !valid || next.count <= prev.count || next.millis < prev.millis {
		return
	}
	mean := (next.millis - prev.millis) / (next.count - prev.count)
	// For rotating media protect readers immediately. Keep parallel stripe
	// writes unless reads still stall. On flash ignore sub-ms cache traffic.
	if !p.flash || mean >= 1 {
		p.yieldUntil = now.Add(time.Second)
	}
	if mean >= 50 || (p.flash && mean >= 1) {
		p.shallowUntil = now.Add(500 * time.Millisecond)
	}
}

// Only the dispatcher holding appendMu can call writePlan. No sampling while
// idle. Each worker receives a value copy, including its own priority.
func (p *pressureWriter) writePlan() (io.WriterAt, int) {
	now := time.Now()
	if now.Sub(p.last) >= 100*time.Millisecond {
		before := p.last.Before(p.yieldUntil)
		p.last = now
		reads, ok := deviceReads(p.stat)
		p.observe(now, reads, ok)
		if busy := now.Before(p.yieldUntil); busy != before {
			slog.Debug("Baidu direct write priority", "yielding", busy, "flash", p.flash)
		}
	}
	out := p.directOutput
	out.idle = now.Before(p.yieldUntil)
	depth := sequentialWriteSlots
	if now.Before(p.shallowUntil) {
		depth = 3
	}
	return out, depth
}
