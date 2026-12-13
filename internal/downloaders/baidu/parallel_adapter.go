package baidu

import (
	"context"
	"errors"
	"os"
	"path"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func (a *CLIAdapter) fetchOfficial(ctx context.Context, attempt downloaders.Attempt, j *cliJob, folder *os.Root, name string, entry cliFile, ownShare bool, m *cliManifest) error {
	started := time.Now()
	id := entry.StringID
	if id == "" {
		id = strings.Trim(string(entry.ID), `"`)
	}
	c := a.official.api
	if id == "" || id == "null" {
		var err error
		id, err = c.pathID(ctx, entry.Path)
		if err != nil {
			return err
		}
	}
	meta, err := c.fileMetadata(ctx, id, entry.Path, ownShare, false)
	if err != nil {
		return err
	}
	if meta.Size != entry.Size || (isMD5(entry.MD5) && isMD5(meta.MD5) && !strings.EqualFold(entry.MD5, meta.MD5)) {
		return rangeProblem("baidu_file_identity", "Baidu official API and transfer metadata differ")
	}
	logBaiduStage(attempt, "official_metadata", map[string]any{"duration_ms": time.Since(started).Milliseconds(), "bytes": meta.Size})
	progress := j.bytes.Load()
	j.state.Store(new("downloading"))
	report, err := a.official.downloadFile(ctx, folder, name, meta, attempt.Priority, func(n int64) { j.bytes.Add(n) }, func() { j.state.Store(new("verifying")) })
	if err != nil {
		j.bytes.Store(progress)
		return err
	}
	m.Report.Bytes += report.Bytes
	m.Report.Ranges += report.Ranges
	m.Report.Retries += report.Retries
	m.Report.Verified = report.Verified
	if m.Report.First.IsZero() || !report.First.IsZero() && report.First.Before(m.Report.First) {
		m.Report.First = report.First
	}
	if report.Last.After(m.Report.Last) {
		m.Report.Last = report.Last
	}
	for _, ip := range report.Nodes {
		if len(m.Report.Nodes) < 32 && !containsNode(m.Report.Nodes, ip) {
			m.Report.Nodes = append(m.Report.Nodes, ip)
		}
	}
	if len(m.Report.Measurements) < 32 {
		m.Report.Measurements = append(m.Report.Measurements, report.Measurements[:min(len(report.Measurements), 32-len(m.Report.Measurements))]...)
	}
	return saveCLIManifest(folder, *m)
}

func isMD5(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range strings.ToLower(s) {
		if !strings.ContainsRune("0123456789abcdef", c) {
			return false
		}
	}
	return true
}

// An explicit upstream authorization, entitlement, or throttling denial stays visible.
func mayCLIFallback(err error) bool {
	var p *httpapi.Problem
	if !errors.As(err, &p) {
		return false
	}
	switch p.Code {
	case "baidu_range", "baidu_download_link", "baidu_range_length", "baidu_range_transport":
		return true
	default:
		return false
	}
}

func diagnosticForLog(err error) map[string]any {
	var p *httpapi.Problem
	if !errors.As(err, &p) {
		return nil
	}
	return map[string]any{"code": p.Code, "http_status": p.HTTPStatus, "hitcode": p.HitCode, "request_id": p.UpstreamRequestID}
}

func dropRangePartial(folder *os.Root) error {
	directory, err := folder.Open(".")
	if err != nil {
		return err
	}
	entries, err := directory.ReadDir(-1)
	directory.Close()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".fetchlane-baidu-range-") {
			if err := folder.Remove(entry.Name()); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func (a *CLIAdapter) CleanupAttempt(ctx context.Context, id string) error {
	if a.official == nil || !a.cleanup || !attemptName.MatchString(id) {
		return nil
	}
	root, err := os.OpenRoot(a.ssd)
	if err != nil {
		return err
	}
	defer root.Close()
	folder, err := root.OpenRoot(id)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer folder.Close()
	m, err := loadCLIManifest(folder)
	if err != nil || !m.TransferDone {
		return err
	}
	_, err = a.execute(ctx, 45*time.Second, nil, "rm", "--force", path.Join(cliInbox, id))
	var native *httpapi.Problem
	if errors.As(err, &native) && nativeNumber(native.Errno) == "-9" {
		return nil
	}
	return err
}
