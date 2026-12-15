package baidu

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

func TestCheckpointSnapshotDrainsBeforeClose(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	meta := file{ID: json.RawMessage("42"), Path: "/snapshot", Size: 130}
	r, err := openRangeFile(t.Context(), root, meta, 1, func(int64) {})
	if err != nil {
		t.Fatal(err)
	}
	defer r.data.Close()
	for i := range 130 {
		if err := r.commit(i, "digest"); err != nil {
			t.Fatal(err)
		}
		if i == 63 && r.pending == nil {
			t.Fatal("missing background checkpoint")
		}
	}
	if err := r.flushLocked(); err != nil {
		t.Fatal(err)
	}
	raw, err := root.ReadFile(r.manifest)
	if err != nil {
		t.Fatal(err)
	}
	var restored rangeManifest
	if json.Unmarshal(raw, &restored) != nil || len(restored.Parts) != 130 || r.pending != nil || r.dirty != 0 {
		t.Fatal("last durable receipt did not cover all commits")
	}
	r.flushed = time.Time{}
	r.manifest = "missing/receipt"
	if err := r.commit(0, "digest"); err != nil {
		t.Fatal(err)
	}
	if r.flushLocked() == nil || r.commit(1, "digest") == nil {
		t.Fatal("lost asynchronous checkpoint error")
	}
}
