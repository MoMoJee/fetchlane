package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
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
	const migration = "0001_identity.sql"
	content, err := files.ReadFile("migrations/" + migration)
	if err != nil {
		t.Fatal(err)
	}
	canonical := bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
	legacy := sha256.Sum256(bytes.ReplaceAll(canonical, []byte("\n"), []byte("\r\n")))
	if _, err := db.Exec(`UPDATE schema_migrations SET sha256=? WHERE name=?`, fmt.Sprintf("%x", legacy), migration); err != nil {
		t.Fatal(err)
	}
	if err := RequireCurrent(ctx, db); err != nil {
		t.Fatal("legacy CRLF checksum failed", err)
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

func TestSmartRaceMigrationPreservesActiveAttempt(t *testing.T) {
	ctx := t.Context()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "legacy.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE schema_migrations(name TEXT PRIMARY KEY, sha256 TEXT NOT NULL)`)
	entries, err := files.ReadDir("migrations")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() >= "0019" {
			break
		}
		content, err := files.ReadFile("migrations/" + entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
		exec(string(content))
		exec(`INSERT INTO schema_migrations VALUES(?,?)`, entry.Name(), fmt.Sprintf("%x", sha256.Sum256(content)))
	}
	exec(`INSERT INTO users(id,display_name,role,created_at) VALUES('u','Fixture owner','user',1)`)
	exec(`INSERT INTO tasks(id,owner_id,source_json,attempt_id,state,created_at,updated_at,backend,job_id,reserved_bytes) VALUES('t','u','{}','p','running',1,1,'aria2','old-primary',4)`)
	exec(`INSERT INTO task_races(task_id,attempt_id,backend,job_id,phase,submit_started,staging_volume,staging_map,reserved_bytes,started_at,received_bytes,surge_node_id) VALUES('t','r','surge','old-remote','running',1,'ssd','mapped',8,2,3,'existing-node')`)
	if _, err := Migrate(ctx, db, true); err != nil {
		t.Fatal(err)
	}
	if err := RequireCurrent(ctx, db); err != nil {
		t.Fatal(err)
	}
	var reserved, received int
	var job, node, mode string
	var tried bool
	err = db.QueryRowContext(ctx, `SELECT r.job_id,r.received_bytes,r.reserved_bytes,r.surge_node_id,r.attempted,t.routing_mode FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE r.attempt_id='r'`).Scan(&job, &received, &reserved, &node, &tried, &mode)
	if err != nil || job != "old-remote" || node != "existing-node" || received != 3 || reserved != 8 || !tried || mode != "" {
		t.Fatalf("old race lost: %q %d %d %q %v %q (%v)", job, received, reserved, node, tried, mode, err)
	}
	exec(`INSERT INTO task_races(task_id,attempt_id,backend,phase,staging_volume,staging_map,reserved_bytes,started_at) VALUES('t','r2','xunlei','dispatching','ssd','mapped',4,3)`)
}
