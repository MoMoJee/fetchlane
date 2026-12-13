package tasks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

func TestIndexedFileChecksBindingLayoutAndPayload(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rel := filepath.Join(strings.Repeat("b", 32), "example.bin")
	dir, name := sequentialLocation(rel)
	if err := root.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data := bytes.Repeat([]byte{0xab}, 2*sequentialAlignment)
	copy(data[sequentialAlignment:], "hello")
	var first, second = sha256.Sum256([]byte("hello")), sha256.Sum256(data[:sequentialAlignment])
	whole := sha256.Sum256(append([]byte("hello"), data[:sequentialAlignment]...))
	idx := sequentialIndex{Version: 1, Task: "task", Owner: "owner", Relative: filepath.ToSlash(rel), Size: sequentialAlignment + 5, Digest: hex.EncodeToString(whole[:]), Extents: []sequentialExtent{
		{0, sequentialAlignment, 5, hex.EncodeToString(first[:])},
		{5, 0, sequentialAlignment, hex.EncodeToString(second[:])},
	}}
	body := filepath.Join(dir, "data")
	if err := root.WriteFile(body, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeStoredJSON(root, name, idx); err != nil {
		t.Fatal(err)
	}
	if f, err := openStoredFile(root, rel, "task", "another", idx.Size, idx.Digest); !errors.Is(err, downloaders.ErrInvalidOutput) || f != nil {
		t.Fatalf("cross-owner open %v %v", f, err)
	}
	f, err := openStoredFile(root, rel, "task", "owner", idx.Size, idx.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Seek(2, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	part := make([]byte, 6)
	if _, err := io.ReadFull(f, part); err != nil || string(part[:3]) != "llo" || !bytes.Equal(part[3:], bytes.Repeat([]byte{0xab}, 3)) {
		t.Fatalf("range %x %v", part, err)
	}
	f.Close()
	data[sequentialAlignment] = 0
	if err := root.WriteFile(body, data, 0600); err != nil {
		t.Fatal(err)
	}
	f, err = openStoredFile(root, rel, "task", "owner", idx.Size, idx.Digest)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.Read(part); !errors.Is(err, downloaders.ErrInvalidOutput) {
		t.Fatalf("corruption returned %v", err)
	}
	f.Close()
	idx.Extents[1].Physical = sequentialAlignment
	if err := writeStoredJSON(root, name, idx); err != nil {
		t.Fatal(err)
	}
	if f, err := openStoredFile(root, rel, "task", "owner", idx.Size, idx.Digest); !errors.Is(err, downloaders.ErrInvalidOutput) || f != nil {
		t.Fatalf("overlapping extents accepted: %v", err)
	}
}
