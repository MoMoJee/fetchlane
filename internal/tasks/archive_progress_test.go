package tasks

import (
	"errors"
	"io"
	"testing"
)

func TestArchiveProgressTracksAcceptedBytesAndOnlyMatchingRunningJob(t *testing.T) {
	s := New(Service{})
	meter := &archiveMeter{id: "current", total: 12}
	s.archiveMeter.Store(meter)
	writer := archiveWriter{io.Discard, meter}
	if n, err := writer.Write([]byte("part")); n != 4 || err != nil {
		t.Fatal(n, err)
	}
	for _, a := range []archiveEntry{{ID: "other", State: "running"}, {ID: "current", State: "cancelled"}, {ID: "current", State: "ready"}} {
		s.attachArchiveProgress(&a)
		if a.Progress != nil {
			t.Fatalf("unexpected progress for %+v", a)
		}
	}
	a := archiveEntry{ID: "current", State: "running"}
	s.attachArchiveProgress(&a)
	if a.Progress == nil || *a.Progress != (archiveProgress{Processed: "4", Total: "12"}) {
		t.Fatalf("unexpected progress %+v", a.Progress)
	}
	writer.dest = shortArchiveWriter{}
	if _, err := writer.Write([]byte("more")); !errors.Is(err, io.ErrShortWrite) || meter.written.Load() != 6 {
		t.Fatalf("incorrect short write: %v %d", err, meter.written.Load())
	}
	meter.written.Store(12)
	meter.completed.Store(2)
	meter.saving.Store(true)
	s.attachArchiveProgress(&a)
	if *a.Progress != (archiveProgress{Processed: "12", Total: "12", Completed: 2, Saving: true}) {
		t.Fatalf("unexpected finalization %+v", a.Progress)
	}
}

type shortArchiveWriter struct{}

func (shortArchiveWriter) Write([]byte) (int, error) { return 2, io.ErrShortWrite }
