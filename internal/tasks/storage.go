package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
	"github.com/MoMoJee/fetchlane/internal/identity"
)

var opaqueID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type fileEntry struct {
	ID        string `json:"id"`
	TaskID    string `json:"task_id"`
	Name      string `json:"name"`
	Bytes     string `json:"bytes"`
	Hash      string `json:"sha256"`
	Expires   string `json:"expires_at"`
	Created   string `json:"created_at"`
	rel       string
	created   int64
	accessed  int64
	Archive   bool   `json:"is_archive"`
	TaskTitle string `json:"task_title,omitempty"`
	InArchive bool   `json:"in_active_archive,omitempty"`
}

func (s Service) cleanAttempt(backend, attempt, volume, mapping string) error {
	if !opaqueID.MatchString(attempt) {
		return errors.New("invalid attempt reference")
	}
	staging, _, err := s.stagingRoot(backend, volume, mapping)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(attempt)
}

// A previous process may have stopped after renaming an output but before publishing its row.
func (s Service) cleanUnpublishedAttempt(attempt string) error {
	if !opaqueID.MatchString(attempt) {
		return errors.New("invalid attempt ID")
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	root, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return err
	}
	defer root.Close()
	return root.RemoveAll(attempt)
}

func (s Service) deliver(ctx context.Context, w work, outputs []downloaders.Output) error {
	if !opaqueID.MatchString(w.attempt) || len(outputs) == 0 {
		return errors.New("invalid output reference")
	}
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	staging, _, err := s.stagingRoot(w.backend, w.volume, w.mapping)
	if err != nil {
		return err
	}
	source, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer source.Close()
	base, err := source.Lstat(w.attempt)
	if err != nil || !base.IsDir() {
		if err != nil {
			return err
		}
		return errors.New("attempt directory is not a regular directory")
	}
	attemptRoot, err := source.OpenRoot(w.attempt)
	if err != nil {
		return err
	}
	defer attemptRoot.Close()
	target, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return err
	}
	defer target.Close()
	if err := target.MkdirAll(w.attempt, 0700); err != nil {
		return err
	}
	var total int64
	seen := map[string]bool{}
	type readyFile struct {
		name, rel, digest, expectedDigest string
		size                              int64
	}
	ready := make([]readyFile, 0, len(outputs))
	for _, out := range outputs {
		name, inside := strings.CutPrefix(out.RelativePath, w.attempt+"/")
		localName, err := filepath.Localize(name)
		if !inside || err != nil || name == "." || path.Clean(name) != name || strings.Contains(name, "\\") {
			return errors.New("output outside the attempt directory")
		}
		if seen[name] || strings.HasSuffix(name, ".fetchlane-part") {
			return errors.New("duplicate or reserved output name")
		}
		seen[name] = true
		info, err := attemptRoot.Lstat(localName)
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() || ((out.ExactSize || out.Size > 0) && info.Size() != out.Size) {
			return errors.New("output is incomplete or unsupported")
		}
		total += info.Size()
		ready = append(ready, readyFile{name: name, rel: filepath.Join(w.attempt, localName), size: info.Size(), expectedDigest: out.SHA256})
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	accepted, err := s.allowReservationGrowth(ctx, tx, w, w.job, total, false)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil || !accepted {
		return err
	}
	copyCtx, stopCopy := s.monitorPublish(ctx, w)
	defer stopCopy()
	publishStarted := time.Now()
	for i := range ready {
		if err := copyCtx.Err(); err != nil {
			return err
		}
		f := &ready[i]
		if err := target.MkdirAll(filepath.Dir(f.rel), 0700); err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
		localName, _ := filepath.Localize(f.name)
		var digest string
		var prepared preparedOutput
		var err error
		if w.backend == "baidu" {
			prepared, err = usePreparedOutput(target, f.rel, f.size, attemptRoot, localName)
			digest = prepared.Digest
		}
		if err == nil && (prepared.TargetModified == 0 || prepared.Indexed && f.expectedDigest != "") {
			digest, err = copyOrdinaryOutput(copyCtx, attemptRoot, target, localName, f.rel, f.size, f.expectedDigest)
		} else if err == nil && prepared.Indexed {
			err = checkIndexedOutput(target, f.rel, w.id, w.owner, f.size, digest)
		}
		if errors.Is(err, downloaders.ErrInvalidOutput) {
			return err
		}
		if err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
		if f.expectedDigest != "" && digest != f.expectedDigest {
			return downloaders.ErrInvalidOutput
		}
		f.digest = digest
	}
	copyFinished := time.Now()
	tx, err = s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET state='ready',progress=100,result_bytes=?,selection_reason=CASE WHEN selection_reason NOT IN ('race_winner','race_winner_rejected') AND EXISTS(SELECT 1 FROM task_races r WHERE r.task_id=tasks.id) THEN 'race_primary_winner' ELSE selection_reason END,reserved_bytes=0,reason='',finished_at=COALESCE(finished_at,?),error_json=NULL,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND state='finalizing'`, total, time.Now().Unix(), time.Now().Unix(), w.id, w.attempt)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return nil
	}
	for _, f := range ready {
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `INSERT INTO files(id,owner_id,task_id,name,relative_path,bytes,sha256,created_at,last_access) VALUES(?,?,?,?,?,?,?,?,?)`, httpapi.RequestID(), w.owner, w.id, f.name, f.rel, f.size, f.digest, now, now); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO staging_cleanup(backend,attempt_id,cleanup_after,staging_volume,staging_map) VALUES(?,?,?,?,?) ON CONFLICT(attempt_id) DO NOTHING`, w.backend, w.attempt, time.Now().Unix(), stagingVolume(w.volume), w.mapping); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json)
		SELECT 'task_race_winner',id,?,json_object('backend',backend,'attempt_id',attempt_id,'bytes',result_bytes) FROM tasks
		WHERE id=? AND EXISTS(SELECT 1 FROM task_races WHERE task_id=?)`, time.Now().Unix(), w.id, w.id); err != nil {
		return err
	}
	if err := s.settle(ctx, tx, w, total, len(outputs) > 0 && outputs[0].Transferred); err != nil {
		return err
	}
	if w.backend == "baidu" {
		published := time.Now()
		if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('baidu_published',?,?,json_object('at_ms',?,'bytes',?,'publish_started_at_ms',?,'publish_copy_ms',?,'publish_ms',?))`, w.id, published.Unix(), published.UnixMilli(), total, publishStarted.UnixMilli(), copyFinished.Sub(publishStarted).Milliseconds(), published.Sub(publishStarted).Milliseconds()); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if w.backend == "baidu" {
		for _, output := range ready {
			_ = target.Remove(preparedReceipt(output.rel))
		}
		published := time.Now()
		slog.Info("Baidu transfer stage", "task_id", w.id, "attempt_id", w.attempt, "stage", "published",
			"published_at_ms", published.UnixMilli(), "publish_started_at_ms", publishStarted.UnixMilli(),
			"publish_copy_ms", copyFinished.Sub(publishStarted).Milliseconds(), "publish_ms", published.Sub(publishStarted).Milliseconds(), "bytes", total)
	}
	return nil
}

func publishFile(source, target *os.Root, rel string, expected int64) (string, error) {
	return copyPublishedFile(source, target, rel, rel, expected)
}

func copyPublishedFile(source, target *os.Root, sourcePath, rel string, expected int64) (string, error) {
	return copyPublishedFileContext(context.Background(), source, target, sourcePath, rel, expected)
}

func copyPublishedFileContext(ctx context.Context, source, target *os.Root, sourcePath, rel string, expected int64) (string, error) {
	return copyVerifiedFileContext(ctx, source, target, sourcePath, rel, expected, "")
}

func copyVerifiedFileContext(ctx context.Context, source, target *os.Root, sourcePath, rel string, expected int64, expectedDigest string) (string, error) {
	in, err := source.Open(sourcePath)
	if err != nil {
		return "", err
	}
	defer in.Close()
	tmp := rel + ".fetchlane-part"
	out, err := target.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = out.Close()
		_ = target.Remove(tmp)
	}()
	hash := sha256.New()
	n, err := io.Copy(io.MultiWriter(out, hash), io.LimitReader(cancelledReader{ctx: ctx, Reader: in}, expected+1))
	if err != nil {
		return "", err
	}
	if n != expected {
		return "", io.ErrUnexpectedEOF
	}
	if expectedDigest != "" && hex.EncodeToString(hash.Sum(nil)) != expectedDigest {
		return "", downloaders.ErrInvalidOutput
	}
	if err := out.Sync(); err != nil {
		return "", err
	}
	if err := out.Close(); err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := target.Rename(tmp, rel); err != nil {
		return "", err
	}
	if err := syncDir(target, filepath.Dir(rel)); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func (s Service) file(ctx context.Context, owner, id string) (fileEntry, error) {
	var f fileEntry
	var size, expires int64
	err := s.DB.QueryRowContext(ctx, `SELECT id,task_id,name,bytes,sha256,relative_path,created_at,last_access,archive_id IS NOT NULL,last_access+CASE WHEN archive_id IS NULL THEN ? ELSE ? END FROM files WHERE owner_id=? AND id=?`, s.FileTTL, s.ZIPTTL, owner, id).Scan(&f.ID, &f.TaskID, &f.Name, &size, &f.Hash, &f.rel, &f.created, &f.accessed, &f.Archive, &expires)
	f.Bytes = strconv.FormatInt(size, 10)
	f.Created = time.Unix(f.created, 0).UTC().Format(time.RFC3339)
	f.Expires = time.Unix(expires, 0).UTC().Format(time.RFC3339)
	if errors.Is(err, sql.ErrNoRows) {
		return fileEntry{}, httpapi.NewProblem(404, "file_not_found", "File not found")
	}
	return f, err
}

// Keep the potentially large torrent body out of list and archive queries.
// Only taskTitle's display label is included in the response.
const displaySourceSQL = `(SELECT CASE WHEN json_valid(CAST(source_json AS TEXT)) THEN json_remove(CAST(source_json AS TEXT),'$.torrent') END FROM tasks WHERE tasks.id=f.task_id AND tasks.owner_id=f.owner_id AND f.archive_id IS NULL)`

const activeInputSQL = `EXISTS(SELECT 1 FROM archive_inputs i JOIN archives a ON a.id=i.archive_id WHERE a.owner_id=f.owner_id AND i.file_id=f.id AND a.state IN ('queued','running'))`

func (s Service) registerFiles(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/quota", s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
		var used, limit, inFlight int64
		if err := s.DB.QueryRowContext(r.Context(), `SELECT COALESCE((SELECT sum(bytes) FROM files WHERE owner_id=?),0),COALESCE((SELECT quota_bytes FROM user_policies WHERE user_id=?),?),(SELECT COALESCE(sum(reserved_bytes),0) FROM tasks WHERE owner_id=?)+(SELECT COALESCE(sum(reserved_bytes),0) FROM archives WHERE owner_id=?)+(SELECT COALESCE(sum(r.reserved_bytes),0) FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE t.owner_id=?)`, p.ID, p.ID, s.QuotaBytes, p.ID, p.ID, p.ID).Scan(&used, &limit, &inFlight); err != nil {
			return err
		}
		httpapi.WriteJSON(w, 200, map[string]string{"used_bytes": strconv.FormatInt(used, 10), "quota_bytes": strconv.FormatInt(limit, 10), "reserved_bytes": strconv.FormatInt(inFlight, 10), "remaining_bytes": strconv.FormatInt(max(int64(0), limit-used-inFlight), 10)})
		return nil
	}))
	mux.HandleFunc("DELETE /api/v1/files/{id}", s.authorized(s.removeOwnedFile))
	mux.HandleFunc("GET /api/v1/files", s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
		query := r.URL.Query()
		taskID, cursor := query.Get("task_id"), query.Get("cursor")
		var cutoff int64
		var cursorID string
		if cursor != "" {
			timestamp, id, ok := strings.Cut(cursor, ".")
			var err error
			cutoff, err = strconv.ParseInt(timestamp, 10, 64)
			if !ok || err != nil || cutoff < 0 || !opaqueID.MatchString(id) {
				return httpapi.NewProblem(400, "file_cursor", "Invalid file list cursor")
			}
			cursorID = id
		}
		rows, err := s.DB.QueryContext(r.Context(), `SELECT id,task_id,name,bytes,sha256,created_at,archive_id IS NOT NULL,`+displaySourceSQL+`,`+activeInputSQL+`,last_access+CASE WHEN archive_id IS NULL THEN ? ELSE ? END FROM files f WHERE owner_id=? AND (?='' OR (task_id=? AND archive_id IS NULL)) AND (?='' OR (created_at,id)<(?,?)) ORDER BY created_at DESC,id DESC LIMIT 101`, s.FileTTL, s.ZIPTTL, p.ID, taskID, taskID, cursor, cutoff, cursorID)
		if err != nil {
			return err
		}
		defer rows.Close()
		result := make([]fileEntry, 0)
		for rows.Next() {
			var f fileEntry
			var bytes, expires int64
			var source []byte
			if err := rows.Scan(&f.ID, &f.TaskID, &f.Name, &bytes, &f.Hash, &f.created, &f.Archive, &source, &f.InArchive, &expires); err != nil {
				return err
			}
			if len(source) > 0 {
				f.TaskTitle = taskTitle(source)
			}
			f.Bytes = strconv.FormatInt(bytes, 10)
			f.Created = time.Unix(f.created, 0).UTC().Format(time.RFC3339)
			f.Expires = time.Unix(expires, 0).UTC().Format(time.RFC3339)
			result = append(result, f)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		next := ""
		if len(result) > 100 {
			result = result[:100]
			last := result[len(result)-1]
			next = strconv.FormatInt(last.created, 10) + "." + last.ID
		}
		httpapi.WriteJSON(w, 200, map[string]any{"items": result, "next_cursor": next})
		return nil
	}))
	mux.HandleFunc("GET /api/v1/files/{id}", s.authorized(func(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
		f, err := s.file(r.Context(), p.ID, r.PathValue("id"))
		if err != nil {
			return err
		}
		httpapi.WriteJSON(w, 200, f)
		return nil
	}))
	mux.HandleFunc("GET /api/v1/files/{id}/content", s.authorized(s.content))
}

func (s Service) removeOwnedFile(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
	if !s.fileMu.TryLock() {
		return httpapi.NewProblem(409, "file_busy", "A read or archive is in progress; retry later")
	}
	defer s.fileMu.Unlock()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	if err := s.checkAttemptStorage(ssdVolume); err != nil {
		return err
	}
	ctx := r.Context()
	id := r.PathValue("id")
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var relative string
	var busy bool
	err = tx.QueryRowContext(ctx, `SELECT relative_path,`+activeInputSQL+` FROM files f WHERE id=? AND owner_id=?`, id, p.ID).Scan(&relative, &busy)
	if errors.Is(err, sql.ErrNoRows) {
		return httpapi.NewProblem(404, "file_not_found", "File not found")
	}
	if err != nil {
		return err
	}
	if busy {
		return httpapi.NewProblem(409, "file_busy", "File is required by an active archive")
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM files WHERE id=? AND owner_id=?`, id, p.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO file_cleanup(relative_path,file_id) VALUES(?,?)`, relative, id); err != nil {
		return err
	}
	if err := writeAudit(r, tx, p.ID, "file_removed", id, nil); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(204)
	return nil
}

func (s Service) cleanupRemovedFile(ctx context.Context) error {
	if !s.fileMu.TryLock() {
		return nil
	}
	defer s.fileMu.Unlock()
	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	var relative string
	err := s.DB.QueryRowContext(ctx, `SELECT relative_path FROM file_cleanup ORDER BY rowid LIMIT 1`).Scan(&relative)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.checkAttemptStorage(ssdVolume); err != nil {
		return err
	}
	root, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := removeStoredFile(root, relative); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	_, err = s.DB.ExecContext(ctx, `DELETE FROM file_cleanup WHERE relative_path=?`, relative)
	return err
}

func (s Service) content(w http.ResponseWriter, r *http.Request, p identity.Principal) error {
	s.fileMu.RLock()
	defer s.fileMu.RUnlock()
	f, err := s.file(r.Context(), p.ID, r.PathValue("id"))
	if err != nil {
		return err
	}
	if strings.Contains(r.Header.Get("Range"), ",") {
		return httpapi.NewProblem(416, "multiple_ranges", "Only one range is supported")
	}
	root, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return err
	}
	defer root.Close()
	size, err := strconv.ParseInt(f.Bytes, 10, 64)
	if err != nil {
		return err
	}
	content, err := openStoredFile(root, f.rel, f.TaskID, p.ID, size, f.Hash)
	if err != nil {
		return err
	}
	defer content.Close()
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+escapeFilename(f.Name))
	if f.Hash != "" {
		w.Header().Set("ETag", `"`+f.Hash+`"`)
	}
	w.Header().Set("Cache-Control", "private, no-store")
	writer := &downloadResponse{ResponseWriter: w}
	if r.Method == http.MethodGet {
		writer.onBytes = func(bytes uint64) {
			s.traffic.retrieved.Add(bytes)
			if f.Archive {
				s.traffic.archives.Add(bytes)
			}
		}
	}
	http.ServeContent(writer, r, f.Name, time.Unix(f.created, 0), content)
	expect, _ := strconv.ParseInt(w.Header().Get("Content-Length"), 10, 64)
	if r.Method == http.MethodGet && (writer.status == 200 || writer.status == 206) && !writer.failed && writer.bytes == expect && r.Context().Err() == nil {
		_, _ = s.DB.ExecContext(context.WithoutCancel(r.Context()), `UPDATE files SET last_access=max(last_access,?),retrieved_at=CASE WHEN bytes=? AND bytes>0 THEN unixepoch() ELSE retrieved_at END WHERE id=? AND owner_id=?`, time.Now().Unix(), writer.bytes, f.ID, p.ID)
	}
	return nil
}

func escapeFilename(filename string) string {
	var b strings.Builder
	for _, x := range []byte(filename) {
		if (x >= 'a' && x <= 'z') || (x >= 'A' && x <= 'Z') || (x >= '0' && x <= '9') || x == '.' || x == '-' || x == '_' {
			b.WriteByte(x)
		} else {
			b.WriteString("%" + strings.ToUpper(hex.EncodeToString([]byte{x})))
		}
	}
	return b.String()
}

type downloadResponse struct {
	http.ResponseWriter
	status  int
	bytes   int64
	failed  bool
	onBytes func(uint64)
}

func (w *downloadResponse) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}
func (w *downloadResponse) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	n, err := w.ResponseWriter.Write(b)
	w.bytes += int64(n)
	if w.onBytes != nil && n > 0 && (w.status == 200 || w.status == 206) {
		w.onBytes(uint64(n))
	}
	w.failed = w.failed || err != nil
	return n, err
}

func (s Service) cleanupStaleAttempts(ctx context.Context) error {
	var backend, attempt, volume, mapping string
	err := s.DB.QueryRowContext(ctx, `SELECT backend,attempt_id,staging_volume,staging_map FROM staging_cleanup WHERE cleanup_after<=? ORDER BY cleanup_after LIMIT 1`, time.Now().Unix()).Scan(&backend, &attempt, &volume, &mapping)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := s.checkAttemptStorage(volume); err != nil {
		return err
	}
	if backend == "baidu" {
		var attached bool
		if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM files WHERE substr(relative_path,1,32)=?)`, attempt).Scan(&attached); err != nil {
			return err
		}
		if !attached {
			if err := s.cleanUnpublishedAttempt(attempt); err != nil {
				_, _ = s.DB.ExecContext(ctx, `UPDATE staging_cleanup SET cleanup_after=? WHERE attempt_id=?`, time.Now().Add(time.Minute).Unix(), attempt)
				return err
			}
		}
	}
	if err := s.cleanupProviderAttempt(ctx, work{backend: backend, attempt: attempt, volume: volume}); err != nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE staging_cleanup SET cleanup_after=? WHERE attempt_id=?`, time.Now().Add(time.Minute).Unix(), attempt)
		return err
	}
	if err := s.cleanAttempt(backend, attempt, volume, mapping); err != nil {
		_, _ = s.DB.ExecContext(ctx, `UPDATE staging_cleanup SET cleanup_after=? WHERE attempt_id=?`, time.Now().Add(time.Minute).Unix(), attempt)
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.ExecContext(ctx, `DELETE FROM staging_cleanup WHERE attempt_id=?`, attempt); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at) VALUES('staging_reclaimed',?,?)`, attempt, time.Now().Unix()); err != nil {
		return err
	}
	return tx.Commit()
}

func (s Service) cleanupProviderAttempt(ctx context.Context, w work) error {
	adapter := s.attemptAdapter(w)
	if cleaner, ok := adapter.(downloaders.JobCleaner); ok {
		return cleaner.CleanupJob(ctx, w.attempt, w.job)
	}
	if w.backend == "surge" && w.job != "" && w.job != w.attempt {
		return errors.New("Surge job cleanup unavailable")
	}
	if cleaner, ok := adapter.(downloaders.AttemptCleaner); ok {
		return cleaner.CleanupAttempt(ctx, w.attempt)
	}
	return nil
}
