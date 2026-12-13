package tasks

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

type cancelledReader struct {
	io.Reader
	ctx context.Context
}

func (r cancelledReader) Read(data []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(data)
}

func (s Service) monitorPublish(ctx context.Context, w work) (context.Context, func()) {
	run, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(250 * time.Millisecond)
		defer ticker.Stop()
		for {
			var state string
			err := s.DB.QueryRowContext(run, `SELECT state FROM tasks WHERE id=? AND attempt_id=?`, w.id, w.attempt).Scan(&state)
			if errors.Is(err, sql.ErrNoRows) || (err == nil && state == "cancel_requested") {
				cancel()
				return
			}
			select {
			case <-ticker.C:
			case <-run.Done():
				return
			}
		}
	}()
	return run, func() { cancel(); <-done }
}

type preparedOutput struct {
	Digest         string
	Bytes          int64
	SourceModified int64
	TargetModified int64
}

func preparedReceipt(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	return filepath.Join(filepath.Dir(rel), ".fetchlane-early-"+hex.EncodeToString(sum[:])+".json")
}

func usePreparedOutput(target *os.Root, rel string, size int64, source *os.Root, local string) (string, error) {
	raw, err := target.ReadFile(preparedReceipt(rel))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var receipt preparedOutput
	if json.Unmarshal(raw, &receipt) != nil || receipt.Bytes != size || len(receipt.Digest) != 64 {
		return "", nil
	}
	if _, err := hex.DecodeString(receipt.Digest); err != nil {
		return "", nil
	}
	in, err := source.Lstat(local)
	if err != nil {
		return "", err
	}
	out, err := target.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if !in.Mode().IsRegular() || !out.Mode().IsRegular() || out.Size() != size || in.Size() != size ||
		in.ModTime().UnixNano() != receipt.SourceModified || out.ModTime().UnixNano() != receipt.TargetModified {
		return "", nil
	}
	return receipt.Digest, nil
}

func (s Service) stageVerifiedOutput(ctx context.Context, w work, output downloaders.Output) error {
	name, ok := strings.CutPrefix(output.RelativePath, w.attempt+"/")
	local, err := filepath.Localize(name)
	if !ok || err != nil || !opaqueID.MatchString(w.attempt) || name == "." || path.Clean(name) != name ||
		strings.Contains(name, "\\") || output.Size < 0 {
		return errors.New("invalid verified output path")
	}
	select {
	case s.earlyPublish <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.earlyPublish }()
	var state string
	if err := s.DB.QueryRowContext(ctx, `SELECT state FROM tasks WHERE id=? AND attempt_id=?`, w.id, w.attempt).Scan(&state); err != nil {
		return err
	}
	if state != "dispatching" && state != "running" && state != "reconciling" && state != "finalizing" {
		return context.Canceled
	}
	run, stop := s.monitorPublish(ctx, w)
	defer stop()
	staging, _, err := s.stagingRoot(w.backend, w.volume, w.mapping)
	if err != nil {
		return err
	}
	stagingRoot, err := os.OpenRoot(staging)
	if err != nil {
		return err
	}
	defer stagingRoot.Close()
	source, err := stagingRoot.OpenRoot(w.attempt)
	if err != nil {
		return err
	}
	defer source.Close()
	target, err := os.OpenRoot(s.Persistent)
	if err != nil {
		return err
	}
	defer target.Close()
	rel := filepath.Join(w.attempt, local)
	if reusable, err := usePreparedOutput(target, rel, output.Size, source, local); err != nil || reusable != "" {
		return err
	}
	info, err := source.Lstat(local)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() || info.Size() != output.Size {
		return errors.New("verified output changed before staging")
	}
	if err := target.MkdirAll(filepath.Dir(rel), 0700); err != nil {
		return err
	}
	started := time.Now()
	digest, err := copyPublishedFileContext(run, source, target, local, rel, output.Size)
	if err != nil {
		return err
	}
	copied, err := target.Lstat(rel)
	if err != nil {
		return err
	}
	receipt := preparedReceipt(rel)
	value, err := json.Marshal(preparedOutput{Digest: digest, Bytes: output.Size, SourceModified: info.ModTime().UnixNano(), TargetModified: copied.ModTime().UnixNano()})
	if err != nil {
		return err
	}
	tmp := receipt + ".tmp"
	f, err := target.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer target.Remove(tmp)
	_, err = f.Write(value)
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := target.Rename(tmp, receipt); err != nil {
		return err
	}
	if err := syncDir(target, filepath.Dir(rel)); err != nil {
		return err
	}
	slog.Info("Baidu transfer stage", "task_id", w.id, "attempt_id", w.attempt, "stage", "prepared_output", "bytes", output.Size, "publish_copy_ms", time.Since(started).Milliseconds())
	return nil
}
