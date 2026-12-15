package tasks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

// Keep a full stripe per write without building a long queue ahead of readers.
const sequentialBlock = 1 << 20
const sequentialWriteSlots = 6
const sequentialAlignment = 4096
const maxSequentialIndex = 16 << 20
const minSequentialSize = 16 << 20

var placementUnavailable = errors.New("sequential placement unavailable")

type sequentialExtent struct {
	Logical  int64  `json:"logical"`
	Physical int64  `json:"physical"`
	Length   int64  `json:"length"`
	Digest   string `json:"sha256"`
}

type sequentialIndex struct {
	Version  int                `json:"version"`
	Task     string             `json:"task_id"`
	Owner    string             `json:"owner_id"`
	Relative string             `json:"relative_path"`
	Size     int64              `json:"size"`
	Digest   string             `json:"sha256"`
	Extents  []sequentialExtent `json:"extents"`
}

func alignedRange(size int64) int64 {
	return (size + sequentialAlignment - 1) &^ int64(sequentialAlignment-1)
}

func sequentialLocation(rel string) (dir, index string) {
	attempt, _, ok := strings.Cut(filepath.ToSlash(rel), "/")
	if !ok || !opaqueID.MatchString(attempt) {
		return "", ""
	}
	dir = filepath.Join(attempt, ".fetchlane-v31")
	digest := sha256.Sum256([]byte(filepath.ToSlash(rel)))
	return dir, filepath.Join(dir, hex.EncodeToString(digest[:])+".json")
}

func sequentialIndexPath(rel string) string { _, index := sequentialLocation(rel); return index }

func loadStorageJSON(root *os.Root, name string, index *sequentialIndex) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxSequentialIndex+1))
	if err != nil {
		return err
	}
	if len(raw) > maxSequentialIndex {
		return downloaders.ErrInvalidOutput
	}
	if err := json.Unmarshal(raw, index); err != nil {
		return errors.Join(downloaders.ErrInvalidOutput, err)
	}
	return nil
}

func writeStoredJSON(root *os.Root, name string, value any) error {
	temp := name + ".tmp"
	f, err := root.OpenFile(temp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	defer root.Remove(temp)
	if err := errors.Join(json.NewEncoder(f).Encode(value), f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := root.Rename(temp, name); err != nil {
		return err
	}
	return syncStoredAncestors(root, filepath.Dir(name))
}

func syncStoredAncestors(root *os.Root, dir string) error {
	for {
		if err := syncDir(root, dir); err != nil {
			return err
		}
		if dir == "." {
			return nil
		}
		dir = filepath.Dir(dir)
	}
}

func checkIndexedOutput(root *os.Root, rel, task, owner string, size int64, digest string) error {
	f, err := openStoredFile(root, rel, task, owner, size, digest)
	if err != nil {
		return err
	}
	return f.Close()
}

func copyOrdinaryOutput(ctx context.Context, source, target *os.Root, local, rel string, size int64, digest string) (string, error) {
	if err := removeIndexedFile(target, rel); err != nil {
		return "", err
	}
	return copyVerifiedFileContext(ctx, source, target, local, rel, size, digest)
}

func removeStoredFile(root *os.Root, rel string) error {
	if err := root.Remove(rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := removeIndexedFile(root, rel); err != nil {
		return err
	}
	dir, _ := sequentialLocation(rel)
	if dir == "" {
		return nil
	}
	d, err := root.Open(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return err
	}
	for _, name := range names {
		if strings.HasSuffix(name, ".json") {
			return nil
		}
	}
	if err := root.RemoveAll(dir); err != nil {
		return err
	}
	return syncDir(root, filepath.Dir(dir))
}

func removeIndexedFile(root *os.Root, rel string) error {
	dir, name := sequentialLocation(rel)
	if name == "" {
		return nil
	}
	var index sequentialIndex
	err := loadStorageJSON(root, name, &index)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	dataName := filepath.Join(dir, "data")
	body, err := root.OpenFile(dataName, os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer body.Close()
	stat, err := body.Stat()
	if err != nil {
		return err
	}
	current, err := index.validate(index.Task, index.Owner, rel, index.Size, index.Digest, stat.Size())
	if err != nil {
		return err
	}
	listing, err := root.Open(dir)
	if err != nil {
		return err
	}
	names, err := listing.Readdirnames(-1)
	listing.Close()
	if err != nil {
		return err
	}
	sibling := false
	for _, item := range names {
		if !strings.HasSuffix(item, ".json") || item == filepath.Base(name) {
			continue
		}
		var other sequentialIndex
		if err := loadStorageJSON(root, filepath.Join(dir, item), &other); err != nil {
			return err
		}
		_, expected := sequentialLocation(other.Relative)
		intervals, err := other.validate(index.Task, index.Owner, other.Relative, other.Size, other.Digest, stat.Size())
		if err != nil || expected != filepath.Join(dir, item) || overlapsSequential(current, intervals) {
			return downloaders.ErrInvalidOutput
		}
		sibling = true
	}
	if sibling {
		for _, e := range current {
			if err := punchSequential(body, e.Physical, alignedRange(e.Length)); err != nil {
				return err
			}
		}
		if err := body.Sync(); err != nil {
			return err
		}
	}
	if err := body.Close(); err != nil {
		return err
	}
	if err := root.Remove(name); err != nil {
		return err
	}
	if !sibling {
		if err := root.Remove(dataName); err != nil {
			return err
		}
	}
	return syncDir(root, dir)
}

func overlapsSequential(a, b []sequentialExtent) bool {
	for i, j := 0, 0; i < len(a) && j < len(b); {
		x, y := a[i], b[j]
		if x.Physical+alignedRange(x.Length) <= y.Physical {
			i++
			continue
		}
		if y.Physical+alignedRange(y.Length) <= x.Physical {
			j++
			continue
		}
		return true
	}
	return false
}

type storedFile interface {
	io.ReadSeeker
	io.Closer
}

func openStoredFile(root *os.Root, rel, task, owner string, size int64, digest string) (storedFile, error) {
	dir, name := sequentialLocation(rel)
	if name == "" {
		return root.Open(rel)
	}
	var index sequentialIndex
	err := loadStorageJSON(root, name, &index)
	if errors.Is(err, os.ErrNotExist) {
		return root.Open(rel)
	}
	if err != nil {
		return nil, err
	}
	f, err := root.Open(filepath.Join(dir, "data"))
	if err != nil {
		return nil, err
	}
	stat, err := f.Stat()
	if err == nil && !stat.Mode().IsRegular() {
		err = downloaders.ErrInvalidOutput
	}
	if err == nil {
		_, err = index.validate(task, owner, rel, size, digest, stat.Size())
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return &indexedFile{file: f, index: index, cached: -1}, nil
}

func (i sequentialIndex) validate(task, owner, rel string, size int64, digest string, physicalSize int64) ([]sequentialExtent, error) {
	if i.Version != 1 || i.Task != task || i.Owner != owner || i.Relative != filepath.ToSlash(rel) || size <= 0 || i.Size != size || i.Digest != digest || digest != "" && len(digest) != 64 || len(i.Extents) == 0 {
		return nil, downloaders.ErrInvalidOutput
	}
	var next int64
	for _, e := range i.Extents {
		hash, err := hex.DecodeString(e.Digest)
		if e.Logical != next || e.Length <= 0 || e.Length > 32<<20 || e.Length > size-next || e.Physical < 0 || e.Physical%sequentialAlignment != 0 || e.Physical > physicalSize-alignedRange(e.Length) || err != nil || len(hash) != sha256.Size {
			return nil, downloaders.ErrInvalidOutput
		}
		next += e.Length
	}
	if next != size {
		return nil, downloaders.ErrInvalidOutput
	}
	ordered := slices.Clone(i.Extents)
	slices.SortFunc(ordered, func(a, b sequentialExtent) int {
		if a.Physical < b.Physical {
			return -1
		}
		if a.Physical > b.Physical {
			return 1
		}
		return 0
	})
	for n := 1; n < len(ordered); n++ {
		previous := ordered[n-1]
		if ordered[n].Physical < previous.Physical+alignedRange(previous.Length) {
			return nil, downloaders.ErrInvalidOutput
		}
	}
	return ordered, nil
}

type indexedFile struct {
	file   *os.File
	index  sequentialIndex
	offset int64
	cached int
	buffer []byte
}

func (f *indexedFile) Close() error { return f.file.Close() }

func (f *indexedFile) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		offset += f.offset
	case io.SeekEnd:
		offset += f.index.Size
	default:
		return 0, fmt.Errorf("invalid seek origin %d", whence)
	}
	if offset < 0 {
		return 0, errors.New("invalid seek offset")
	}
	f.offset = offset
	return offset, nil
}

func (f *indexedFile) Read(data []byte) (int, error) {
	if len(data) == 0 {
		return 0, nil
	}
	if f.offset >= f.index.Size {
		return 0, io.EOF
	}
	n, _ := slices.BinarySearchFunc(f.index.Extents, f.offset, func(e sequentialExtent, off int64) int {
		if e.Logical+e.Length <= off {
			return -1
		}
		if e.Logical > off {
			return 1
		}
		return 0
	})
	e := f.index.Extents[n]
	if f.cached != n {
		f.cached = -1
		if int64(cap(f.buffer)) < e.Length {
			f.buffer = make([]byte, e.Length)
		}
		if _, err := f.file.ReadAt(f.buffer[:e.Length], e.Physical); err != nil {
			return 0, err
		}
		sum := sha256.Sum256(f.buffer[:e.Length])
		if !strings.EqualFold(e.Digest, hex.EncodeToString(sum[:])) {
			return 0, downloaders.ErrInvalidOutput
		}
		f.cached = n
	}
	count := copy(data, f.buffer[f.offset-e.Logical:e.Length])
	f.offset += int64(count)
	return count, nil
}
