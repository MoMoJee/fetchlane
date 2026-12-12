package store

import (
	"context"
	"path/filepath"
	"testing"
)

func TestE02MigrationHistory(t *testing.T) {
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "metadata.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := RequireCurrent(ctx, db); err == nil {
		t.Fatal("accepted empty schema")
	}
	if _, err := Migrate(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	if err := RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO schema_migrations VALUES('9999_newer.sql','newer')`); err != nil {
		t.Fatal(err)
	}
	if _, err := Migrate(ctx, db, true); err == nil {
		t.Fatal("accepted unknown schema")
	}
	if _, err := db.Exec(`DELETE FROM schema_migrations WHERE name='9999_newer.sql'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE schema_migrations SET sha256='wrong' WHERE name='0001_identity.sql'`); err != nil {
		t.Fatal(err)
	}
	if err := RequireCurrent(ctx, db); err == nil {
		t.Fatal("accepted mismatched checksum")
	}
}
