package baidu

import (
	"context"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"io"
	"sync/atomic"
)

type filePhase int

const (
	fileReceiving filePhase = iota
	fileProbing
	fileLink
	fileVerifying
	fileIdle
)

var filePhaseNames = [...]string{"downloading", "probing", "fetching_link", "verifying"}

type rangeActivity struct {
	phases   [fileIdle]atomic.Int32
	body     atomic.Int64
	retry    atomic.Int64
	probe    atomic.Int64
	resumed  atomic.Int64
	handoffs atomic.Int64
}

func (a *rangeActivity) phase() string {
	for i := range a.phases {
		if a.phases[i].Load() > 0 {
			return filePhaseNames[i]
		}
	}
	return ""
}

type fileTransfer struct {
	activity     *rangeActivity
	phase        filePhase
	lanes        func(int) int
	bodyComplete func()
	sharedPool   *dataPool
	stageRanges  func(context.Context, downloaders.RangeStream) error
	output       string
}

func (f *fileTransfer) setPhase(next filePhase) {
	if f.phase == next {
		return
	}
	if next < fileIdle {
		f.activity.phases[next].Add(1)
	}
	if f.phase < fileIdle {
		f.activity.phases[f.phase].Add(-1)
	}
	f.phase = next
}

type observedWriter struct {
	io.Writer
	onWrite func(int)
}

func (w observedWriter) Write(p []byte) (int, error) {
	// Read throughput measures bytes that reached the process, even if the
	// write fails or the interval later needs retrying.
	w.onWrite(len(p))
	return w.Writer.Write(p)
}

func (f *fileTransfer) observe(dst io.Writer, receive, received func(), retry bool) io.Writer {
	first := true
	return observedWriter{Writer: dst, onWrite: func(n int) {
		if first {
			first = false
			receive()
		}
		f.activity.body.Add(int64(n))
		if retry {
			f.activity.retry.Add(int64(n))
		}
		if received != nil {
			received()
		}
	}}
}
