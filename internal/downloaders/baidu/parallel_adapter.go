package baidu

import (
	"context"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func (a *CLIAdapter) fetchOfficial(ctx context.Context, attempt downloaders.Attempt, j *cliJob, folder *os.Root, entry preparedFile, index int, ownShare bool, refusal *httpapi.Problem, schedule *fileSchedule, bodyComplete func()) (transferReport, string, error) {
	started := time.Now()
	transfer := &fileTransfer{activity: &j.activity, phase: fileIdle, bodyComplete: bodyComplete, lanes: func(pending int) int { return schedule.lanes(index, pending) }}
	if refusal == nil {
		transfer.stageRanges = j.stageRanges
		transfer.output = attempt.Folder + "/" + filepath.ToSlash(entry.local)
	}
	if entry.Size <= 4*a.official.chunkSize {
		transfer.sharedPool = schedule.smallPool
	}
	transfer.setPhase(fileLink)
	defer transfer.setPhase(fileIdle)
	id := entry.StringID
	if id == "" {
		id = strings.Trim(string(entry.ID), `"`)
	}
	c := a.official.api
	if id == "" || id == "null" {
		var err error
		id, err = c.pathID(ctx, entry.Path)
		if err != nil {
			return transferReport{}, "", err
		}
	}
	meta, ok := schedule.prefetched(entry, id)
	var err error
	if !ok {
		meta, err = c.fileMetadata(ctx, id, entry.Path, ownShare && refusal == nil, false)
	}
	if err != nil {
		if ctx.Err() != nil {
			return transferReport{}, "", ctx.Err()
		}
		if refusal != nil {
			return transferReport{}, "", refusal
		}
		return transferReport{}, "", err
	}
	if refusal != nil && (!meta.hasSize || meta.IsDir == nil || !matchesOriginalName(path.Base(meta.Path), meta.Name, meta.Filename)) {
		return transferReport{}, "", refusal
	}
	if meta.Size != entry.Size || (isMD5(entry.MD5) && isMD5(meta.MD5) && !strings.EqualFold(entry.MD5, meta.MD5)) {
		if refusal != nil {
			return transferReport{}, "", refusal
		}
		return transferReport{}, "", rangeProblem("baidu_file_identity", "Baidu official API and transfer metadata differ")
	}
	if !schedule.claim(id) {
		return transferReport{}, "", rangeProblem("baidu_file_identity", "Baidu returned the same file identifier for different paths")
	}
	logBaiduStage(attempt, "official_metadata", map[string]any{"duration_ms": time.Since(started).Milliseconds(), "bytes": meta.Size})
	var committed int64 // Range commits call progress under the file receipt lock.
	report, err := a.official.downloadFile(ctx, folder, entry.local, meta, attempt.Priority, func(n int64) { committed += n; j.bytes.Add(n) }, transfer)
	if err != nil {
		j.bytes.Add(-committed)
		return report, id, err
	}
	if refusal != nil && isMD5(entry.MD5) && !isMD5(meta.MD5) && !matchesCLIFile(ctx, folder, entry.local, entry.cliFile) {
		j.bytes.Add(-committed)
		if ctx.Err() != nil {
			return report, id, ctx.Err()
		}
		return report, id, rangeProblem("baidu_integrity", "Baidu original did not match the verified checksum")
	}
	return report, id, nil
}

func mergeTransferReport(total *transferReport, report transferReport) {
	total.Bytes += report.Bytes
	total.Ranges += report.Ranges
	total.Retries += report.Retries
	if report.Verified.After(total.Verified) {
		total.Verified = report.Verified
	}
	if total.First.IsZero() || !report.First.IsZero() && report.First.Before(total.First) {
		total.First = report.First
	}
	if report.Last.After(total.Last) {
		total.Last = report.Last
	}
	for _, ip := range report.Nodes {
		if len(total.Nodes) < 32 && !containsNode(total.Nodes, ip) {
			total.Nodes = append(total.Nodes, ip)
		}
	}
	if len(total.Measurements) < 32 {
		total.Measurements = append(total.Measurements, report.Measurements[:min(len(report.Measurements), 32-len(total.Measurements))]...)
	}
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
	if err != nil || (!m.TransferDone && m.SelfShareRefusal == nil && (m.Selection == nil || len(m.Selection.Pending) != 0 && !m.Selection.Terminal)) {
		return err
	}
	// bdpan may create the isolated inbox before rejecting a self-transfer.
	// The removal target is always derived from the attempt, never the original.
	_, err = a.execute(ctx, 45*time.Second, nil, "rm", "--force", path.Join(cliInbox, id))
	var native *httpapi.Problem
	if errors.As(err, &native) && nativeNumber(native.Errno) == "-9" {
		return nil
	}
	return err
}
