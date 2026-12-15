//go:build linux || darwin || windows

package tasks

import (
	"path/filepath"
	"testing"
)

func TestVolumeSpaceUsesRequestedDirectory(t *testing.T) {
	dir := t.TempDir()
	if n, err := availableSpace(dir); err != nil || n < 0 {
		t.Fatal(n, err)
	}
	if n, err := availableSpace(filepath.Join(dir, "absent")); err == nil || n != 0 {
		t.Fatalf("missing volume reported %d free bytes, err=%v", n, err)
	}
}
