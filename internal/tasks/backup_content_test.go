package tasks

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/store"
)

func TestV31OfflineBackupMaterializesAndRestoresPublishedFiles(t *testing.T) {
	ctx := t.Context()
	s, _, _ := setup(t)
	user, err := s.Identity.CreateLocal(ctx, "v31-backup-user", "fixture-password", "user")
	if err != nil {
		t.Fatal(err)
	}
	w := queueReleaseTask(t, s, user.ID, "v31-backup", "fixture")
	source, err := os.OpenRoot(s.Persistent)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	a := filepath.Join(w.attempt, "first.bin")
	b := filepath.Join(w.attempt, "nested", "second.bin")
	plain := filepath.Join(w.attempt, "ordinary.zip")
	dir, firstIndex := sequentialLocation(a)
	if err := source.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}

	const head = "first logical range"
	const tail = "second logical range"
	const sibling = "second file in same container"
	blocks := bytes.Repeat([]byte{0xfa}, 3*sequentialAlignment)
	copy(blocks[0:], tail)
	copy(blocks[sequentialAlignment:], sibling)
	copy(blocks[2*sequentialAlignment:], head)
	bodyName := filepath.Join(dir, "data")
	if err := source.WriteFile(bodyName, blocks, 0600); err != nil {
		t.Fatal(err)
	}
	digest := func(text string) string {
		sum := sha256.Sum256([]byte(text))
		return hex.EncodeToString(sum[:])
	}
	first := sequentialIndex{Version: 1, Task: w.id, Owner: user.ID, Relative: filepath.ToSlash(a), Size: int64(len(head + tail)), Extents: []sequentialExtent{
		{Logical: 0, Physical: 2 * sequentialAlignment, Length: int64(len(head)), Digest: digest(head)},
		{Logical: int64(len(head)), Physical: 0, Length: int64(len(tail)), Digest: digest(tail)},
	}}
	second := sequentialIndex{Version: 1, Task: w.id, Owner: user.ID, Relative: filepath.ToSlash(b), Size: int64(len(sibling)), Extents: []sequentialExtent{
		{Logical: 0, Physical: sequentialAlignment, Length: int64(len(sibling)), Digest: digest(sibling)},
	}}
	if err := writeStoredJSON(source, firstIndex, first); err != nil {
		t.Fatal(err)
	}
	if err := writeStoredJSON(source, sequentialIndexPath(b), second); err != nil {
		t.Fatal(err)
	}
	const ordinary = "regular stored artifact"
	if err := source.WriteFile(plain, []byte(ordinary), 0600); err != nil {
		t.Fatal(err)
	}
	items := []struct{ path, data, hash string }{{a, head + tail, ""}, {b, sibling, ""}, {plain, ordinary, digest(ordinary)}}
	for _, item := range items {
		if _, err := s.DB.ExecContext(ctx, `INSERT INTO files (id,owner_id,task_id,name,relative_path,bytes,sha256,created_at,last_access) VALUES (?,?,?,?,?,?,?,1,2)`, filepath.Base(item.path), user.ID, w.id, filepath.Base(item.path), item.path, len(item.data), item.hash); err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	bundle := filepath.Join(root, "bundle")
	restored := filepath.Join(root, "restored")
	if err := store.BackupCreate(ctx, s.DB, s.Persistent, bundle, OpenBackupContent); err != nil {
		t.Fatal(err)
	}
	if err := store.BackupVerify(bundle); err != nil {
		t.Fatal(err)
	}
	if err := store.BackupRestore(bundle, restored); err != nil {
		t.Fatal(err)
	}
	restoredDB, err := store.Open(ctx, filepath.Join(restored, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer restoredDB.Close()
	for _, item := range items {
		got, err := os.ReadFile(filepath.Join(restored, "files", item.path))
		if err != nil || string(got) != item.data {
			t.Fatalf("restored %s: %q %v", item.path, got, err)
		}
		var owner, task, hash, liveHash string
		var accessed int64
		err = restoredDB.QueryRow(`SELECT owner_id,task_id,sha256,last_access FROM files WHERE relative_path=?`, item.path).Scan(&owner, &task, &hash, &accessed)
		if err != nil || owner != user.ID || task != w.id || hash != digest(item.data) || accessed != 2 {
			t.Fatalf("restored row %s: %s %s %s %d %v", item.path, owner, task, hash, accessed, err)
		}
		if err := s.DB.QueryRow(`SELECT sha256 FROM files WHERE relative_path=?`, item.path).Scan(&liveHash); err != nil || liveHash != item.hash {
			t.Fatalf("live hash changed: %q %v", liveHash, err)
		}
	}
	if _, err := os.Stat(filepath.Join(restored, "files", dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("container or padding copied: %v", err)
	}
	if err := store.BackupCreate(ctx, restoredDB, filepath.Join(restored, "files"), filepath.Join(root, "second-backup"), OpenBackupContent); err != nil {
		t.Fatal(err)
	}

	// A catalog path must not silently succeed if either the index binding
	// or the private range bytes no longer agree with the published artifact.
	first.Owner = "another-user"
	if err := writeStoredJSON(source, firstIndex, first); err != nil {
		t.Fatal(err)
	}
	if err := store.BackupCreate(ctx, s.DB, s.Persistent, filepath.Join(root, "bad-owner"), OpenBackupContent); !errors.Is(err, downloaders.ErrInvalidOutput) {
		t.Fatalf("bad owner was archived: %v", err)
	}
	first.Owner = user.ID
	if err := writeStoredJSON(source, firstIndex, first); err != nil {
		t.Fatal(err)
	}
	blocks[2*sequentialAlignment] ^= 0xff
	if err := source.WriteFile(bodyName, blocks, 0600); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(root, "bad-payload")
	if err := store.BackupCreate(ctx, s.DB, s.Persistent, bad, OpenBackupContent); !errors.Is(err, downloaders.ErrInvalidOutput) {
		t.Fatalf("corrupt bytes were archived: %v", err)
	}
	if err := store.BackupVerify(bad); err == nil {
		t.Fatal("partial corrupt bundle passed verification")
	}
	if err := os.WriteFile(filepath.Join(bundle, "files", a), []byte(strings.Repeat("!", len(head+tail))), 0600); err != nil {
		t.Fatal(err)
	}
	if err := store.BackupVerify(bundle); err == nil {
		t.Fatal("materialized corruption passed verification")
	}
}
