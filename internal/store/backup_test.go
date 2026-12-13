package store

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestE16OfflineBackupAndIsolatedRestore(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	db, err := Open(ctx, filepath.Join(root, "source.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := Migrate(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO users(id,display_name,role,created_at) VALUES('u','Fixture','user',1)`); err != nil {
		t.Fatal(err)
	}
	source := t.TempDir()
	bundle := filepath.Join(root, "backup")
	restore := filepath.Join(root, "restore")
	if err := BackupCreate(ctx, db, source, bundle, func(root *os.Root, path, _, _ string, _ int64, _ string) (io.ReadCloser, error) {
		return root.Open(path)
	}); err != nil {
		t.Fatal(err)
	}
	if err := BackupVerify(bundle); err != nil {
		t.Fatal(err)
	}
	if err := BackupRestore(bundle, restore); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(ctx, filepath.Join(restore, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	if err := RequireCurrent(ctx, restored); err != nil {
		t.Fatal(err)
	}
	var name string
	if err := restored.QueryRow(`SELECT display_name FROM users WHERE id='u'`).Scan(&name); err != nil || name != "Fixture" {
		t.Fatal(name, err)
	}
	if err := os.WriteFile(filepath.Join(bundle, "db.sqlite"), []byte("corrupt"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := BackupVerify(bundle); err == nil {
		t.Fatal("corrupt backup passed verification")
	}
}
