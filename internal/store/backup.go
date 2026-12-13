package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type backupEntry struct {
	Path   string `json:"path"`
	Size   int64  `json:"bytes"`
	Digest string `json:"sha256"`
}
type backupManifest struct {
	Format  int           `json:"format"`
	Entries []backupEntry `json:"entries"`
}

// BackupContentOpener opens a published artifact by its logical catalog entry.
type BackupContentOpener func(root *os.Root, path, task, owner string, size int64, digest string) (io.ReadCloser, error)

type catalogEntry struct {
	backupEntry
	Task, Owner string
}

// BackupCreate is an offline operation. Stop writers before selecting the database and content root.
func BackupCreate(ctx context.Context, db *sql.DB, content, destination string, openContent BackupContentOpener) error {
	base, err := filepath.Abs(destination)
	if err != nil {
		return err
	}
	storage, err := filepath.EvalSymlinks(content)
	if err != nil {
		return err
	}
	storage, err = filepath.Abs(storage)
	if err != nil {
		return err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(base))
	if err != nil {
		return err
	}
	base = filepath.Join(parent, filepath.Base(base))
	if rel, err := filepath.Rel(storage, base); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return errors.New("backup destination must be outside live content")
	}
	if err := os.Mkdir(base, 0700); err != nil {
		return err
	}
	target, err := os.OpenRoot(base)
	if err != nil {
		return err
	}
	defer target.Close()
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", filepath.Join(base, "db.sqlite")); err != nil {
		return err
	}
	source, err := os.OpenRoot(content)
	if err != nil {
		return err
	}
	defer source.Close()
	rows, err := db.QueryContext(ctx, `SELECT relative_path,bytes,sha256,task_id,owner_id FROM files ORDER BY relative_path`)
	if err != nil {
		return err
	}
	var entries []catalogEntry
	for rows.Next() {
		var entry catalogEntry
		if err := rows.Scan(&entry.Path, &entry.Size, &entry.Digest, &entry.Task, &entry.Owner); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	manifest := backupManifest{Format: 1}
	var missingDigests []backupEntry
	for _, entry := range entries {
		if !filepath.IsLocal(entry.Path) || filepath.Clean(entry.Path) != entry.Path || entry.Path == "." {
			return errors.New("invalid content reference")
		}
		filename := filepath.Join("files", entry.Path)
		if err := target.MkdirAll(filepath.Dir(filename), 0700); err != nil {
			return err
		}
		got, err := copyCatalogContent(source, target, entry, filename, openContent)
		if err != nil {
			return fmt.Errorf("backup content %s: %w", entry.Path, err)
		}
		if got.Size != entry.Size || (entry.Digest != "" && got.Digest != entry.Digest) {
			return fmt.Errorf("live content checksum mismatch: %s", entry.Path)
		}
		if entry.Digest == "" {
			missingDigests = append(missingDigests, backupEntry{Path: entry.Path, Size: got.Size, Digest: got.Digest})
		}
		manifest.Entries = append(manifest.Entries, got)
	}
	if err := supplementBackupDigests(ctx, filepath.Join(base, "db.sqlite"), missingDigests); err != nil {
		return err
	}
	database, err := hashFile(target, "db.sqlite")
	if err != nil {
		return err
	}
	manifest.Entries = append(manifest.Entries, database)
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	f, err := target.OpenFile("manifest.json", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err = f.Write(encoded); err != nil {
		return err
	}
	return f.Sync()
}

func copyCatalogContent(source, target *os.Root, entry catalogEntry, to string, openContent BackupContentOpener) (backupEntry, error) {
	in, err := openContent(source, entry.Path, entry.Task, entry.Owner, entry.Size, entry.Digest)
	if err != nil {
		return backupEntry{}, err
	}
	defer in.Close()
	return copyBackupReader(in, target, to)
}

// Materialized artifacts are ordinary files on restore. Store their real
// whole-file hashes in the snapshot only, so those files can be backed up again.
func supplementBackupDigests(ctx context.Context, snapshot string, entries []backupEntry) error {
	if len(entries) == 0 {
		return nil
	}
	db, err := Open(ctx, snapshot)
	if err != nil {
		return err
	}
	defer db.Close()
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return errors.New("backup digest changes require a single-file SQLite snapshot")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, entry := range entries {
		result, err := tx.ExecContext(ctx, `UPDATE files SET sha256=? WHERE relative_path=? AND bytes=? AND sha256=''`, entry.Digest, entry.Path, entry.Size)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("backup database content entry changed: %s", entry.Path)
		}
	}
	return tx.Commit()
}

func BackupVerify(folder string) error {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	manifest, err := readManifest(root)
	if err != nil {
		return err
	}
	for _, item := range manifest.Entries {
		got, err := hashFile(root, item.Path)
		if err != nil {
			return err
		}
		if item != got {
			return fmt.Errorf("backup checksum mismatch: %s", item.Path)
		}
	}
	return nil
}

func BackupRestore(folder, target string) error {
	if err := BackupVerify(folder); err != nil {
		return err
	}
	if err := os.Mkdir(target, 0700); err != nil {
		return err
	}
	source, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer source.Close()
	destination, err := os.OpenRoot(target)
	if err != nil {
		return err
	}
	defer destination.Close()
	manifest, err := readManifest(source)
	if err != nil {
		return err
	}
	for _, item := range manifest.Entries {
		if err := destination.MkdirAll(filepath.Dir(item.Path), 0700); err != nil {
			return err
		}
		got, err := copyChecked(source, destination, item.Path, item.Path)
		if err != nil {
			return err
		}
		if item != got {
			return fmt.Errorf("restore checksum mismatch: %s", item.Path)
		}
	}
	return nil
}

func readManifest(root *os.Root) (backupManifest, error) {
	var manifest backupManifest
	f, err := root.Open("manifest.json")
	if err != nil {
		return manifest, err
	}
	defer f.Close()
	if err := json.NewDecoder(io.LimitReader(f, 64<<20)).Decode(&manifest); err != nil {
		return manifest, err
	}
	if manifest.Format != 1 || !slices.ContainsFunc(manifest.Entries, func(e backupEntry) bool { return e.Path == "db.sqlite" }) {
		return manifest, errors.New("invalid backup manifest")
	}
	seen := map[string]bool{}
	for _, entry := range manifest.Entries {
		if (!filepath.IsLocal(entry.Path) || (entry.Path != "db.sqlite" && !strings.HasPrefix(entry.Path, "files"+string(os.PathSeparator)))) || seen[entry.Path] {
			return manifest, errors.New("unsafe or duplicate backup entry")
		}
		seen[entry.Path] = true
	}
	return manifest, nil
}

func hashFile(root *os.Root, path string) (backupEntry, error) {
	file, err := root.Open(path)
	if err != nil {
		return backupEntry{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return backupEntry{}, errors.New("backup entry is not a regular file")
	}
	hash := sha256.New()
	n, err := io.Copy(hash, file)
	return backupEntry{Path: path, Size: n, Digest: hex.EncodeToString(hash.Sum(nil))}, err
}

func copyChecked(source, target *os.Root, from, to string) (backupEntry, error) {
	in, err := source.Open(from)
	if err != nil {
		return backupEntry{}, err
	}
	defer in.Close()
	return copyBackupReader(in, target, to)
}

func copyBackupReader(in io.Reader, target *os.Root, to string) (backupEntry, error) {
	out, err := target.OpenFile(to, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return backupEntry{}, err
	}
	defer out.Close()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), in)
	if err != nil {
		return backupEntry{}, err
	}
	if err := out.Sync(); err != nil {
		return backupEntry{}, err
	}
	if err := out.Close(); err != nil {
		return backupEntry{}, err
	}
	return backupEntry{Path: to, Size: n, Digest: hex.EncodeToString(hash.Sum(nil))}, nil
}
