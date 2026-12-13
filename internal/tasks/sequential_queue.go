package tasks

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

const sequenceWriteQuantum = 128 << 20

type sequenceQueue struct {
	verify    chan struct{}
	writes    chan struct{}
	placement chan struct{}
	mu        sync.Mutex
	pending   []*sequenceWrite
	draining  bool
}

func newSequenceQueue() *sequenceQueue {
	return &sequenceQueue{verify: make(chan struct{}, 16), writes: make(chan struct{}, 6), placement: make(chan struct{}, 1)}
}

type sequenceWrite struct {
	batch *sequenceBatch
	ctx   context.Context
	data  []byte
	chunk downloaders.RangeChunk
	done  chan sequenceWriteResult
}

type sequenceWriteResult struct {
	extent sequentialExtent
	err    error
}

func (q *sequenceQueue) write(ctx context.Context, batch *sequenceBatch, data []byte, chunk downloaders.RangeChunk) (sequentialExtent, error) {
	w := &sequenceWrite{batch: batch, ctx: ctx, data: data, chunk: chunk, done: make(chan sequenceWriteResult, 1)}
	q.mu.Lock()
	q.pending = append(q.pending, w)
	if !q.draining {
		q.draining = true
		go q.drain()
	}
	q.mu.Unlock()
	// Even a canceled caller must keep its buffer resident until the writer
	// explicitly releases it. O_DIRECT may still be reading from the buffer.
	result := <-w.done
	return result.extent, result.err
}

// chooseSequenceWrite continues the current physical stream up to its quantum.
// It only considers verified buffers already queued. An idle task reserves no
// place in the rotation, and the oldest waiting peer gets the next turn.
func chooseSequenceWrite(pending []*sequenceWrite, current *sequenceBatch, used int64) int {
	if current == nil {
		return 0
	}
	if used < sequenceWriteQuantum {
		for i, w := range pending {
			if w.batch == current {
				return i
			}
		}
	}
	for i, w := range pending {
		if w.batch != current {
			return i
		}
	}
	return 0
}

func (q *sequenceQueue) drain() {
	var current *sequenceBatch
	var written int64
	var inFlight sync.WaitGroup
	for {
		q.mu.Lock()
		if len(q.pending) == 0 {
			// Keep the writer open while requests are in flight. Verification
			// can add work in the meantime and retain the current disk stream.
			q.mu.Unlock()
			inFlight.Wait()
			q.mu.Lock()
			if len(q.pending) == 0 {
				q.draining = false
				q.mu.Unlock()
				return
			}
		}
		index := chooseSequenceWrite(q.pending, current, written)
		if current != nil && q.pending[index].batch != current {
			// Before switching between task regions, drain the previous
			// direct writes. Verification can replenish the current turn
			// while they finish, so consider the ready queue once more.
			q.mu.Unlock()
			inFlight.Wait()
			q.mu.Lock()
			index = chooseSequenceWrite(q.pending, current, written)
		}
		w := q.pending[index]
		copy(q.pending[index:], q.pending[index+1:])
		q.pending[len(q.pending)-1] = nil
		q.pending = q.pending[:len(q.pending)-1]
		q.mu.Unlock()
		if err := w.ctx.Err(); err != nil {
			w.done <- sequenceWriteResult{err: err}
			continue
		}
		if w.batch != current {
			current, written = w.batch, 0
			current.writeTurns.Add(1)
		}
		if q.issue(w, &inFlight) {
			written = min(sequenceWriteQuantum, written+int64(len(w.data)))
		}
	}
}

func (q *sequenceQueue) issue(w *sequenceWrite, inFlight *sync.WaitGroup) bool {
	batch := w.batch
	offset := batch.next
	if offset > batch.allocated-int64(len(w.data)) {
		w.done <- sequenceWriteResult{err: downloaders.ErrInvalidOutput}
		return false
	}
	batch.next += int64(len(w.data))
	extent := sequentialExtent{w.chunk.Offset, offset, w.chunk.Length, w.chunk.SHA256}
	var rangeDone sync.WaitGroup
	faults := make([]error, (len(w.data)-1)/sequentialBlock+1)
	for start := 0; start < len(w.data); start += sequentialBlock {
		q.writes <- struct{}{}
		inFlight.Add(1)
		rangeDone.Go(func() {
			defer inFlight.Done()
			defer func() { <-q.writes }()
			data := w.data[start:min(len(w.data), start+sequentialBlock)]
			n, err := batch.direct.WriteAt(data, offset+int64(start))
			if err == nil && n != len(data) {
				err = io.ErrShortWrite
			}
			faults[start/sequentialBlock] = err
		})
	}
	go func() {
		rangeDone.Wait()
		err := errors.Join(faults...)
		if err == nil {
			batch.received.Add(w.chunk.Length)
		}
		w.done <- sequenceWriteResult{extent: extent, err: err}
	}()
	return true
}
