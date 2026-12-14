package tasks

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

type archiveInputLabel struct {
	StoredName string `json:"stored_name,omitempty"`
	Name       string `json:"name,omitempty"`
	TaskTitle  string `json:"task_title,omitempty"`
}

// publishMu serializes ZIP writers. Readers never wait for compression or disk I/O.
type archiveMeter struct {
	id        string
	total     int64
	written   atomic.Int64
	completed atomic.Int64
	saving    atomic.Bool
}

type archiveWriter struct {
	dest  io.Writer
	meter *archiveMeter
}

func (w archiveWriter) Write(data []byte) (int, error) {
	n, err := w.dest.Write(data)
	w.meter.written.Add(int64(n))
	return n, err
}

type archiveProgress struct {
	Processed string `json:"processed_bytes"`
	Total     string `json:"total_bytes"`
	Completed int64  `json:"completed_files"`
	Saving    bool   `json:"saving"`
}

func (s Service) attachArchiveProgress(a *archiveEntry) {
	if a.State != "running" {
		return
	}
	m := s.archiveMeter.Load()
	if m == nil || m.id != a.ID {
		return
	}
	progress := &archiveProgress{Saving: m.saving.Load(), Completed: m.completed.Load()}
	progress.Processed = strconv.FormatInt(m.written.Load(), 10)
	progress.Total = strconv.FormatInt(m.total, 10)
	a.Progress = progress
}

type archiveEntry struct {
	Progress *archiveProgress    `json:"progress,omitempty"`
	Inputs   []archiveInputLabel `json:"inputs,omitempty"`
	Created  string              `json:"created_at"`
	Count    int                 `json:"file_count"`
	ID       string              `json:"id"`
	State    string              `json:"status"`
	FileID   string              `json:"file_id,omitempty"`
	Expires  string              `json:"expires_at,omitempty"`
	Error    json.RawMessage     `json:"error,omitempty"`
}

func scanArchive(row scanner) (archiveEntry, error) {
	var a archiveEntry
	var raw []byte
	var expiry sql.NullInt64
	var created int64
	err := row.Scan(&a.ID, &a.State, &a.FileID, &raw, &expiry, &created, &a.Count)
	a.Created = time.Unix(created, 0).UTC().Format(time.RFC3339)
	if expiry.Valid {
		a.Expires = time.Unix(expiry.Int64, 0).UTC().Format(time.RFC3339)
	}
	a.Error = raw
	return a, err
}

func (s Service) getArchive(ctx context.Context, owner, id string) (archiveEntry, error) {
	a, err := scanArchive(s.DB.QueryRowContext(ctx, `SELECT id,state,COALESCE(destination_id,''),error_json,(SELECT last_access+? FROM files WHERE id=destination_id),created_at,(SELECT count(*) FROM archive_inputs WHERE archive_id=archives.id) FROM archives WHERE id=? AND owner_id=?`, s.ZIPTTL, id, owner))
	if errors.Is(err, sql.ErrNoRows) {
		return a, httpapi.NewProblem(404, "archive_not_found", "Archive not found")
	}
	if err == nil {
		s.attachArchiveProgress(&a)
	}
	return a, err
}

func (s Service) createArchive(ctx context.Context, owner, key string, ids []string) (archiveEntry, error) {
	if !validKey.MatchString(key) || len(ids) == 0 || len(ids) > 200 {
		return archiveEntry{}, httpapi.NewProblem(400, "archive_input", "Valid Idempotency-Key and 1 to 200 file IDs are required")
	}
	unique := map[string]bool{}
	for _, id := range ids {
		if !opaqueID.MatchString(id) || unique[id] {
			return archiveEntry{}, httpapi.NewProblem(400, "archive_input", "File IDs must be unique and valid")
		}
		unique[id] = true
	}
	sum := sha256.Sum256([]byte(strings.Join(ids, "\n")))
	digest := hex.EncodeToString(sum[:])
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return archiveEntry{}, err
	}
	defer tx.Rollback()
	var id, stored string
	err = tx.QueryRowContext(ctx, `SELECT id,digest FROM archives WHERE owner_id=? AND key=?`, owner, key).Scan(&id, &stored)
	if err == nil {
		if stored != digest {
			return archiveEntry{}, httpapi.NewProblem(409, "idempotency_conflict", "Archive key is already used")
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return archiveEntry{}, err
	} else {
		var existing int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM archives WHERE owner_id=? AND state IN ('queued','running')`, owner).Scan(&existing); err != nil {
			return archiveEntry{}, err
		}
		if existing > 0 {
			return archiveEntry{}, httpapi.NewProblem(409, "archive_capacity", "User already has an active archive")
		}
		id = httpapi.RequestID()
		if _, err = tx.ExecContext(ctx, `INSERT INTO archives(id,owner_id,state,key,digest,created_at) VALUES(?,?,'queued',?,?,?)`, id, owner, key, digest, time.Now().Unix()); err != nil {
			return archiveEntry{}, err
		}
		for pos, file := range ids {
			var owned string
			if err = tx.QueryRowContext(ctx, `SELECT id FROM files WHERE owner_id=? AND id=? AND archive_id IS NULL`, owner, file).Scan(&owned); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return archiveEntry{}, httpapi.NewProblem(404, "file_not_found", "One or more files are unavailable")
				}
				return archiveEntry{}, err
			}
			if _, err = tx.ExecContext(ctx, `INSERT INTO archive_inputs VALUES(?,?,?)`, id, file, pos); err != nil {
				return archiveEntry{}, err
			}
		}
	}
	if err = tx.Commit(); err != nil {
		return archiveEntry{}, err
	}
	return s.getArchive(ctx, owner, id)
}

func (s Service) registerArchives(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/archives", s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
		var payload struct {
			IDs []string `json:"file_ids"`
		}
		if err := httpapi.ReadJSON(w, r, &payload); err != nil {
			return err
		}
		a, err := s.createArchive(r.Context(), p.ID, r.Header.Get("Idempotency-Key"), payload.IDs)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, 202, a)
		return nil
	}))
	mux.HandleFunc("GET /api/v1/archives", s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
		rows, err := s.DB.QueryContext(r.Context(), `SELECT id,state,COALESCE(destination_id,''),error_json,(SELECT last_access+? FROM files WHERE id=destination_id),created_at,(SELECT count(*) FROM archive_inputs WHERE archive_id=archives.id) FROM archives WHERE owner_id=? ORDER BY created_at DESC,id DESC LIMIT 100`, s.ZIPTTL, p.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		result := make([]archiveEntry, 0)
		for rows.Next() {
			a, err := scanArchive(rows)
			if err != nil {
				return err
			}
			s.attachArchiveProgress(&a)
			result = append(result, a)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		httpapi.WriteJSON(w, 200, map[string]any{"items": result})
		return nil
	}))
	mux.HandleFunc("GET /api/v1/archives/{id}", s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
		a, err := s.getArchive(r.Context(), p.ID, r.PathValue("id"))
		if err != nil {
			return err
		}
		rows, err := s.DB.QueryContext(r.Context(), `SELECT COALESCE(f.name,''),`+displaySourceSQL+` FROM archive_inputs i LEFT JOIN files f ON i.file_id=f.id AND f.owner_id=? WHERE i.archive_id=? ORDER BY i.position`, p.ID, a.ID)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var item archiveInputLabel
			var source []byte
			if err := rows.Scan(&item.Name, &source); err != nil {
				return err
			}
			if len(source) > 0 {
				item.TaskTitle = taskTitle(source)
			}
			a.Inputs = append(a.Inputs, item)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if a.State == "ready" && a.FileID != "" {
			names := make(map[string]bool)
			for i, item := range a.Inputs {
				// Without an earlier input we cannot reconstruct later duplicate suffixes.
				if item.Name == "" {
					break
				}
				name, err := archiveMemberName(item.Name, names)
				if err != nil {
					break
				}
				a.Inputs[i].StoredName = name
			}
		}
		httpapi.WriteJSON(w, 200, a)
		return nil
	}))
	mux.HandleFunc("POST /api/v1/archives/{id}/cancel", s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
		id := r.PathValue("id")
		if _, err := s.DB.ExecContext(r.Context(), `UPDATE archives SET state='cancelled' WHERE id=? AND owner_id=? AND state IN ('queued','running')`, id, p.ID); err != nil {
			return err
		}
		a, err := s.getArchive(r.Context(), p.ID, id)
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, 202, a)
		return nil
	}))
}

func (s Service) archiveTick(ctx context.Context) error {
	var stale string
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM archives WHERE reserved_bytes>0 AND state IN ('ready','failed','cancelled') ORDER BY created_at,id LIMIT 1`).Scan(&stale)
	if err == nil {
		if err := s.releaseArchiveStorage(ctx, stale); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var id, owner string
	err = s.DB.QueryRowContext(ctx, `UPDATE archives SET state='running' WHERE id=(SELECT id FROM archives WHERE state IN ('queued','running') ORDER BY created_at,id LIMIT 1) RETURNING id,owner_id`).Scan(&id, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	err = s.buildArchive(ctx, id, owner)
	if err == nil || ctx.Err() != nil {
		return err
	}
	_, updateErr := s.DB.ExecContext(ctx, `UPDATE archives SET state='failed',error_json=? WHERE id=? AND state='running'`, encodeDiagnostic(err, id), id)
	return updateErr
}

type archiveInput struct {
	id, name, rel, task, hash string
	bytes                     int64
}

func (s Service) archiveInputs(ctx context.Context, id, owner string) ([]archiveInput, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT f.id,f.name,f.relative_path,f.task_id,f.bytes,f.sha256 FROM archive_inputs a LEFT JOIN files f ON f.id=a.file_id AND f.owner_id=? WHERE a.archive_id=? ORDER BY a.position`, owner, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []archiveInput
	for rows.Next() {
		var input archiveInput
		if err := rows.Scan(&input.id, &input.name, &input.rel, &input.task, &input.bytes, &input.hash); err != nil {
			return nil, httpapi.NewProblem(404, "archive_source_missing", "An archive input no longer exists")
		}
		items = append(items, input)
	}
	if len(items) == 0 {
		return nil, errors.New("archive has no inputs")
	}
	return items, rows.Err()
}

type cappedWriter struct {
	Writer    io.Writer
	Remaining int64
}

func (c *cappedWriter) Write(data []byte) (int, error) {
	if int64(len(data)) > c.Remaining {
		return 0, httpapi.NewProblem(409, "storage_quota", "Archive exceeds the storage budget")
	}
	n, err := c.Writer.Write(data)
	c.Remaining -= int64(n)
	return n, err
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(data []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(data)
}

func archiveMemberName(name string, names map[string]bool) (string, error) {
	storedName := filepath.Base(name)
	if storedName == "." || storedName == ".." || strings.ContainsAny(storedName, "/\\") {
		return "", httpapi.NewProblem(422, "archive_filename", "Unsupported ZIP filename")
	}
	for n := 2; names[strings.ToLower(storedName)]; n++ {
		storedName = fmt.Sprintf("%d-%s", n, filepath.Base(name))
	}
	names[strings.ToLower(storedName)] = true
	return storedName, nil
}

func (s Service) buildArchive(ctx context.Context, id, owner string) error {
	if !opaqueID.MatchString(id) {
		return errors.New("invalid archive ID")
	}
	s.fileMu.RLock()
	defer s.fileMu.RUnlock()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	items, err := s.archiveInputs(ctx, id, owner)
	if err != nil {
		return err
	}
	if err := s.checkAttemptStorage(ssdVolume); err != nil {
		return err
	}
	limit, err := s.reserveArchiveStorage(ctx, id, owner, items)
	if err != nil || limit == 0 {
		return err
	}
	defer func() { _ = s.releaseArchiveStorage(context.WithoutCancel(ctx), id) }()
	disk, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return err
	}
	defer disk.Close()
	scratch, err := os.OpenRoot(s.SSD)
	if err != nil {
		return err
	}
	defer scratch.Close()
	folder := "zip-" + id
	if err := scratch.MkdirAll(folder, 0700); err != nil {
		return err
	}
	name := "archive-" + id[:8] + ".zip"
	rel := filepath.Join(folder, name)
	out, err := scratch.OpenFile(rel, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer out.Close()
	limited := &cappedWriter{Writer: out, Remaining: limit}
	meter := &archiveMeter{id: id}
	for _, item := range items {
		meter.total += item.bytes
	}
	s.archiveMeter.Store(meter)
	defer s.archiveMeter.Store(nil)
	zipper := zip.NewWriter(limited)
	names := make(map[string]bool)
	for _, f := range items {
		storedName, err := archiveMemberName(f.name, names)
		if err != nil {
			return err
		}
		dest, err := zipper.Create(storedName)
		if err != nil {
			return err
		}
		src, err := openStoredFile(disk, f.rel, f.task, owner, f.bytes, f.hash)
		if err != nil {
			return err
		}
		written, copyErr := io.Copy(archiveWriter{dest, meter}, contextReader{ctx, src})
		src.Close()
		if copyErr != nil {
			return copyErr
		}
		if written != f.bytes {
			return io.ErrUnexpectedEOF
		}
		meter.completed.Add(1)
	}
	meter.saving.Store(true)
	if err := zipper.Close(); err != nil {
		return err
	}
	if err := out.Sync(); err != nil {
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	if err := disk.MkdirAll(folder, 0700); err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			_ = disk.RemoveAll(folder)
		}
	}()
	count := limit - limited.Remaining
	hash, err := publishFile(scratch, disk, rel, count)
	if err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var state string
	if err := tx.QueryRowContext(ctx, `SELECT state FROM archives WHERE id=?`, id).Scan(&state); err != nil {
		return err
	}
	if state != "running" {
		return nil
	}
	now := time.Now().Unix()
	fileID := httpapi.RequestID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO files(id,owner_id,task_id,name,relative_path,bytes,sha256,created_at,last_access,archive_id) VALUES(?,?,?,?,?,?,?,?,?,?)`, fileID, owner, items[0].task, name, rel, count, hash, now, now, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE archives SET state='ready',destination_id=? WHERE id=?`, fileID, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE files SET last_access=max(last_access,?) WHERE id IN (SELECT file_id FROM archive_inputs WHERE archive_id=?)`, now, id); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	keep = true
	return nil
}

func (s Service) cleanExpired(ctx context.Context) error {
	if !s.fileMu.TryLock() {
		return nil
	}
	defer s.fileMu.Unlock()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	cutoff := time.Now().Unix()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id, rel string
	err = tx.QueryRowContext(ctx, `SELECT f.id,f.relative_path FROM files f WHERE ((f.archive_id IS NULL AND f.last_access<=?) OR (f.archive_id IS NOT NULL AND f.last_access<=?)) AND NOT EXISTS(SELECT 1 FROM archive_inputs ai JOIN archives a ON a.id=ai.archive_id WHERE ai.file_id=f.id AND a.state IN ('queued','running')) ORDER BY f.created_at LIMIT 1`, cutoff-s.FileTTL, cutoff-s.ZIPTTL).Scan(&id, &rel)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = removeStoredFile(root, rel); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if _, err = tx.ExecContext(ctx, `DELETE FROM files WHERE id=?`, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at) VALUES('file_expired',?,?)`, id, cutoff); err != nil {
		return err
	}
	return tx.Commit()
}
