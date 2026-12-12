package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"fmt"
	"net/url"
	"path/filepath"
	"sort"

	_ "modernc.org/sqlite"
)

//go:embed migrations/*.sql
var files embed.FS

func Open(ctx context.Context, path string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	slash := filepath.ToSlash(absolute)
	if slash[0] != '/' {
		slash = "/" + slash
	}
	u := url.URL{Scheme: "file", Path: slash}
	q := u.Query()
	for _, pragma := range []string{"busy_timeout(5000)", "foreign_keys(1)", "journal_mode(WAL)", "synchronous(FULL)"} {
		q.Add("_pragma", pragma)
	}
	q.Set("_txlock", "immediate")
	u.RawQuery = q.Encode()
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

type Migration struct {
	Name    string `json:"name"`
	Digest  string `json:"sha256"`
	Applied bool   `json:"applied"`
}

func Migrate(ctx context.Context, db *sql.DB, apply bool) ([]Migration, error) {
	items, err := files.ReadDir("migrations")
	if err != nil {
		return nil, err
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Name() < items[j].Name() })
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	known := map[string]string{}
	var exists int
	if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='schema_migrations'").Scan(&exists); err != nil {
		return nil, err
	}
	if exists != 0 {
		rows, err := tx.QueryContext(ctx, "SELECT name, sha256 FROM schema_migrations")
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var name, digest string
			if err := rows.Scan(&name, &digest); err != nil {
				rows.Close()
				return nil, err
			}
			known[name] = digest
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	} else if apply {
		if _, err := tx.ExecContext(ctx, "CREATE TABLE schema_migrations(name TEXT PRIMARY KEY, sha256 TEXT NOT NULL)"); err != nil {
			return nil, err
		}
	}
	result := make([]Migration, 0, len(items))
	gap := false
	for _, item := range items {
		name := item.Name()
		content, err := files.ReadFile("migrations/" + name)
		if err != nil {
			return nil, err
		}
		content = bytes.ReplaceAll(content, []byte("\r\n"), []byte("\n"))
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		saved, applied := known[name]
		if applied {
			if saved != digest {
				// Older builds hashed the checkout bytes before normalizing line endings.
				legacy := sha256.Sum256(bytes.ReplaceAll(content, []byte("\n"), []byte("\r\n")))
				if saved != hex.EncodeToString(legacy[:]) {
					return nil, fmt.Errorf("migration history mismatch: %s", name)
				}
			}
			if gap {
				return nil, fmt.Errorf("migration history mismatch: %s", name)
			}
			digest = saved
		}
		if !applied {
			gap = true
		}
		delete(known, name)
		if !applied && apply {
			if _, err := tx.ExecContext(ctx, string(content)); err != nil {
				return nil, fmt.Errorf("apply %s: %w", name, err)
			}
			if _, err := tx.ExecContext(ctx, "INSERT INTO schema_migrations(name,sha256) VALUES(?,?)", name, digest); err != nil {
				return nil, err
			}
			applied = true
		}
		result = append(result, Migration{Name: name, Digest: digest, Applied: applied})
	}
	if len(known) != 0 {
		return nil, fmt.Errorf("database contains migrations unknown to this build")
	}
	return result, tx.Commit()
}

func RequireCurrent(ctx context.Context, db *sql.DB) error {
	migrations, err := Migrate(ctx, db, false)
	if err != nil {
		return err
	}
	for _, m := range migrations {
		if !m.Applied {
			return fmt.Errorf("pending migration %s", m.Name)
		}
	}
	return nil
}
