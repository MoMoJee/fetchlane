package baidu

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const cliReceipt = ".fetchlane-baidu.json"
const cliPart = ".fetchlane-baidu.partial"

// CLIAdapter transfers shares and can use the official API for scoped downloads.
type CLIAdapter struct {
	execute  func(context.Context, time.Duration, []string, ...string) (json.RawMessage, error)
	ssd      string
	cleanup  bool
	official *parallelEngine
	fallback bool
	mu       sync.Mutex
	jobs     map[string]*cliJob
}

type cliJob struct {
	stageRanges  func(context.Context, downloaders.RangeStream) error
	done         chan struct{}
	cancel       context.CancelFunc
	state        atomic.Pointer[string]
	bytes        atomic.Int64
	total        atomic.Int64
	sampleMu     sync.Mutex
	activity     rangeActivity
	sampleBytes  int64
	sampleSpeed  *int64
	sampleSource string
	sampleTime   time.Time
	err          error
}

type cliFile struct {
	Path     string          `json:"path"`
	ID       json.RawMessage `json:"fs_id,omitempty"`
	StringID string          `json:"fsid,omitempty"`
	Size     int64           `json:"size"`
	MD5      string          `json:"md5"`
	Dir      bool            `json:"isdir"`
}

type cliManifest struct {
	Selection        *shareTransfer       `json:"selected_transfer,omitempty"`
	Report           transferReport       `json:"report,omitzero"`
	UsedCLI          bool                 `json:"used_cli,omitempty"`
	TransferStarted  bool                 `json:"transfer_started"`
	TransferDone     bool                 `json:"transfer_done"`
	Files            []cliFile            `json:"files,omitempty"`
	Outputs          []downloaders.Output `json:"outputs,omitempty"`
	VerifiedFiles    map[string]bool      `json:"verified_files,omitempty"`
	Failure          *httpapi.Problem     `json:"failure,omitempty"`
	SelfShareRefusal *httpapi.Problem     `json:"self_share_refusal,omitempty"`
}

func NewCLIAdapter(executable, config, ssd string, cleanup bool) *CLIAdapter {
	cli := CLI{Path: executable, Config: config}
	return &CLIAdapter{execute: cli.run, ssd: ssd, cleanup: cleanup, jobs: make(map[string]*cliJob)}
}

func NewParallelAdapter(client *Client, executable, config, ssd string, cleanup, fallback bool) *CLIAdapter {
	a := NewCLIAdapter(executable, config, ssd, cleanup)
	if executable != "" {
		client.transferRoot = cliInbox
	}
	a.official = newParallelEngine(client, &productionBudget)
	a.fallback = fallback
	return a
}

// EnableDynamicScheduler must be called before starting the adapter.
func (a *CLIAdapter) EnableDynamicScheduler() {
	a.official.requests = &productionRequests
	a.official.chunkSize = 16 << 20
}

func (a *CLIAdapter) Submit(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if !attemptName.MatchString(attempt.ID) || attempt.ID != attempt.Folder || (attempt.Source.Kind != "baidu_share" && (a.official == nil || (attempt.Source.Kind != "baidu_path" && attempt.Source.Kind != "baidu_file_id"))) {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: errors.New("invalid Baidu share attempt")}
	}
	if attempt.Source.Kind == "baidu_share" {
		u, err := url.Parse(attempt.Source.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
			return downloaders.Observation{}, &downloaders.Unsubmitted{Err: errors.New("invalid Baidu share URL")}
		}
	}

	a.mu.Lock()
	if a.jobs[attempt.ID] != nil {
		a.mu.Unlock()
		return a.Query(ctx, attempt.ID)
	}
	run, cancel := context.WithCancel(ctx)
	j := &cliJob{done: make(chan struct{}), cancel: cancel}
	a.jobs[attempt.ID] = j
	a.mu.Unlock()
	go func() {
		defer cancel()
		j.err = a.downloadShare(run, attempt, j)
		close(j.done)
	}()
	return downloaders.Observation{JobID: attempt.ID, Phase: "running", NativeState: "transferring"}, nil
}

func (a *CLIAdapter) Reconcile(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	return a.Submit(ctx, attempt)
}

func (a *CLIAdapter) Query(_ context.Context, id string) (downloaders.Observation, error) {
	a.mu.Lock()
	j := a.jobs[id]
	a.mu.Unlock()
	if j == nil {
		return downloaders.Observation{}, downloaders.ErrJobMissing
	}
	o := downloaders.Observation{JobID: id, Phase: "running", Bytes: j.bytes.Load(), Total: j.total.Load()}
	if state := j.state.Load(); state != nil {
		o.NativeState = *state
		if *state == "cli_downloading" || (a.official == nil && *state == "downloading") {
			if info, err := os.Lstat(filepath.Join(a.ssd, id, cliPart)); err == nil && info.Mode().IsRegular() {
				o.Bytes = min(o.Total, o.Bytes+info.Size())
			}
		}
	}
	if phase := j.activity.phase(); phase != "" {
		o.NativeState = phase
	}
	if o.Total > 0 {
		o.Progress = 100 * float64(o.Bytes) / float64(o.Total)
	}
	j.sampleMu.Lock()
	now := time.Now()
	bytes, source := o.Bytes, ""
	if a.official != nil && o.NativeState == "downloading" && j.activity.phase() == "downloading" {
		bytes, source = j.activity.body.Load(), "baidu_range_stream"
	} else if (a.official == nil && o.NativeState == "downloading") || o.NativeState == "cli_downloading" {
		bytes, source = o.Bytes, "staging_delta"
	}
	if source != j.sampleSource {
		j.sampleTime, j.sampleBytes, j.sampleSpeed, j.sampleSource = now, bytes, nil, source
	} else if source != "" && now.Sub(j.sampleTime) >= 500*time.Millisecond {
		speed := int64(float64(max(0, bytes-j.sampleBytes)) / now.Sub(j.sampleTime).Seconds())
		j.sampleTime, j.sampleBytes, j.sampleSpeed = now, bytes, &speed
	}
	o.Speed, o.SpeedSource = j.sampleSpeed, j.sampleSource
	j.sampleMu.Unlock()
	select {
	case <-j.done:
		a.mu.Lock()
		if a.jobs[id] == j {
			delete(a.jobs, id)
		}
		a.mu.Unlock()
		o.Speed, o.SpeedSource = nil, ""
		if errors.Is(j.err, context.Canceled) {
			o.Phase = "cancelled"
			return o, nil
		}
		if j.err != nil {
			o.Phase = "failed"
			return o, j.err
		}
		o.Phase, o.NativeState, o.Progress, o.Bytes = "complete", "complete", 100, o.Total
		return o, nil
	default:
		return o, nil
	}
}

func (a *CLIAdapter) Cancel(ctx context.Context, id string) error {
	a.mu.Lock()
	j := a.jobs[id]
	a.mu.Unlock()
	// After a service restart the old process group no longer writes to SSD.
	// An unconfirmed server-side transfer is left for operator review.
	if j == nil {
		return nil
	}
	j.cancel()
	select {
	case <-j.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *CLIAdapter) Outputs(ctx context.Context, attempt downloaders.Attempt, id string) ([]downloaders.Output, error) {
	if !attemptName.MatchString(id) || id != attempt.ID || id != attempt.Folder {
		return nil, errors.New("invalid Baidu output identifier")
	}
	folder, err := os.OpenRoot(filepath.Join(a.ssd, id))
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	m, err := loadCLIManifest(folder)
	if err != nil {
		return nil, err
	}
	if m.Failure != nil {
		return nil, m.Failure
	}
	if len(m.Outputs) == 0 {
		return nil, errors.New("Baidu download has no verified output")
	}
	if m.SelfShareRefusal != nil {
		if err := a.validateSelfShare(ctx, attempt, &m); err != nil {
			return nil, err
		}
	}
	if m.TransferDone && m.SelfShareRefusal == nil {
		m.Outputs[0].Transferred = true
	}
	return m.Outputs, nil
}

func loadCLIManifest(folder *os.Root) (cliManifest, error) {
	var m cliManifest
	raw, err := folder.ReadFile(cliReceipt)
	if errors.Is(err, os.ErrNotExist) {
		return m, nil
	}
	if err == nil {
		err = json.Unmarshal(raw, &m)
	}
	return m, err
}

func saveCLIManifest(folder *os.Root, m cliManifest) error {
	return saveAtomicJSON(folder, cliReceipt, m)
}

func (a *CLIAdapter) downloadShare(ctx context.Context, attempt downloaders.Attempt, j *cliJob) error {
	root, err := os.OpenRoot(a.ssd)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := root.MkdirAll(attempt.Folder, 0700); err != nil {
		return err
	}
	folder, err := root.OpenRoot(attempt.Folder)
	if err != nil {
		return err
	}
	defer folder.Close()
	m, err := loadCLIManifest(folder)
	if err != nil {
		return err
	}
	if m.Failure != nil {
		return m.Failure
	}
	if len(m.Outputs) > 0 {
		if m.SelfShareRefusal != nil {
			if err := a.prepareSelfShare(ctx, attempt, j, folder, &m); err != nil {
				return err
			}
		}

		for _, output := range m.Outputs {
			j.total.Add(output.Size)
		}
		return nil
	}
	remote := cliInbox + "/" + attempt.ID
	isShare := attempt.Source.Kind == "baidu_share"
	if isShare {
		if err := a.prepareShare(ctx, attempt, j, folder, &m, remote); err != nil {
			return err
		}
		if m.SelfShareRefusal != nil {
			remote = path.Dir(m.Files[0].Path)
		}
	} else {
		f, err := a.official.api.metadata(ctx, attempt.Source, attempt.ID, false)
		if err != nil {
			return err
		}
		remote = path.Dir(f.Path)
		m.Files = []cliFile{{Path: f.Path, Size: f.Size, MD5: f.MD5, ID: f.ID}}
	}

	for _, f := range m.Files {
		if f.Size < 0 || f.Size > math.MaxInt64-j.total.Load() {
			return httpapi.NewProblem(502, "baidu_file_size", "Baidu returned an invalid file size")
		}
		j.total.Add(f.Size)
	}
	if attempt.ReserveBytes != nil {
		if err := attempt.ReserveBytes(ctx, j.total.Load()); err != nil {
			return err
		}
	}
	files := make([]preparedFile, 0, len(m.Files))
	outputs := make([]downloaders.Output, 0, len(m.Files))
	seen := make(map[string]bool, len(m.Files))
	for _, f := range m.Files {
		var name string
		var err error
		if isShare && m.Selection != nil && m.SelfShareRefusal == nil {
			name, err = m.Selection.localPath(remote, f.Path)
		} else {
			name, err = localCLIPath(remote, f.Path)
		}
		if err != nil {
			return err
		}
		if seen[name] {
			return rangeProblem("baidu_file_path", "Baidu returned duplicate local output paths")
		}
		seen[name] = true
		files = append(files, preparedFile{cliFile: f, local: name})
		outputs = append(outputs, downloaders.Output{RelativePath: attempt.Folder + "/" + filepath.ToSlash(name), Size: f.Size})
	}
	if a.official != nil {
		if err := a.downloadOfficialFiles(ctx, attempt, j, folder, files, &m, isShare); err != nil {
			return err
		}
	} else {
		j.state.Store(new("downloading"))
		for _, f := range files {
			if !matchesCLIFile(ctx, folder, f.local, f.cliFile) {
				if err := a.fetchFile(ctx, folder, filepath.Join(a.ssd, attempt.Folder, cliPart), f.local, f.cliFile); err != nil {
					return err
				}
			}
			j.bytes.Add(f.Size)
		}
	}

	m.Outputs = outputs
	if err := saveCLIManifest(folder, m); err != nil {
		return err
	}
	if a.cleanup && m.TransferDone && isShare && a.official == nil {
		// The CLI receives only a generated attempt directory under the service's inbox.
		// Delivery is already recoverable from the local receipt if remote cleanup fails.
		_, _ = a.execute(ctx, 45*time.Second, nil, "rm", "--force", remote)
	}
	if a.official != nil {
		metrics := map[string]any{"report": m.Report, "used_cli": m.UsedCLI, "range_received_bytes": j.activity.body.Load(),
			"retry_received_bytes": j.activity.retry.Load(), "probe_received_bytes": j.activity.probe.Load(), "resumed_prefix_bytes": j.activity.resumed.Load(), "tail_handoffs": j.activity.handoffs.Load()}
		if !m.Report.First.IsZero() && m.Report.Last.After(m.Report.First) {
			duration := m.Report.Last.Sub(m.Report.First)
			metrics["body_ms"] = duration.Milliseconds()
			metrics["body_bytes_per_second"] = float64(m.Report.Bytes) / duration.Seconds()
			metrics["post_body_verify_ms"] = max(0, m.Report.Verified.Sub(m.Report.Last).Milliseconds())
		}
		logBaiduStage(attempt, "verified", metrics)
	}
	return nil
}

func (a *CLIAdapter) prepareShare(ctx context.Context, attempt downloaders.Attempt, j *cliJob, folder *os.Root, m *cliManifest, remote string) error {
	if m.SelfShareRefusal != nil {
		return a.prepareSelfShare(ctx, attempt, j, folder, m)
	}
	if !m.TransferDone && (m.Selection != nil || !m.TransferStarted && a.official != nil && a.official.requests != nil) {
		err := a.prepareSelectedShare(ctx, attempt, j, folder, m, remote)
		var refusal *httpapi.Problem
		if err != nil && a.official != nil && a.official.api.selfShareRoot != "" && errors.As(err, &refusal) && nativeNumber(refusal.Errno) == "13045" {
			m.SelfShareRefusal = refusal
			if err := saveCLIManifest(folder, *m); err != nil {
				return err
			}
			return a.prepareSelfShare(ctx, attempt, j, folder, m)
		}
		return err
	}
	if !m.TransferDone {
		if m.TransferStarted {
			return httpapi.NewProblem(409, "baidu_transfer_unconfirmed", "Baidu transfer was interrupted before confirmation")
		}
		m.TransferStarted = true
		if err := saveCLIManifest(folder, *m); err != nil {
			return err
		}
		j.state.Store(new("transferring"))
		started := time.Now()
		args := []string{"transfer", "--dir", remote}
		if attempt.Source.ExtractionCode != "" {
			args = append(args, "--pwd="+attempt.Source.ExtractionCode)
		}
		data, err := a.execute(ctx, 10*time.Minute, []string{attempt.Source.URL, attempt.Source.ExtractionCode}, append(args, attempt.Source.URL)...)
		if err == nil {
			var state cliState
			if err := json.Unmarshal(data, &state); err != nil {
				return err
			}
			if state.Status == "submitted" || state.Status == "pending" {
				j.state.Store(new("waiting_transfer"))
				message := state.Message
				if len(state.TaskID) != 0 && string(state.TaskID) != "null" {
					message = strings.TrimSpace(message + " task_id=" + string(state.TaskID))
				}
				err = cliProblem(nil, nil, state.HTTPStatus, state, message, []string{attempt.Source.URL, attempt.Source.ExtractionCode})
			}
		}
		if err != nil {
			var refusal *httpapi.Problem
			if a.official != nil && a.official.api.selfShareRoot != "" && errors.As(err, &refusal) && nativeNumber(refusal.Errno) == "13045" {
				m.SelfShareRefusal = refusal
				if err := saveCLIManifest(folder, *m); err != nil {
					return err
				}
				return a.prepareSelfShare(ctx, attempt, j, folder, m)
			}
			if errors.As(err, &m.Failure) {
				_ = saveCLIManifest(folder, *m)
			}
			return err
		}
		m.TransferDone = true
		if a.official != nil {
			logBaiduStage(attempt, "transferred", map[string]any{"duration_ms": time.Since(started).Milliseconds()})
		}
		if err := saveCLIManifest(folder, *m); err != nil {
			return err
		}
	}
	if len(m.Files) == 0 {
		var err error
		m.Files, err = a.listFiles(ctx, remote)
		if err != nil {
			return err
		}
		if len(m.Files) == 0 {
			return httpapi.NewProblem(502, "baidu_empty_transfer", "Baidu transfer contains no files")
		}
		if err := saveCLIManifest(folder, *m); err != nil {
			return err
		}
	}
	return nil
}

func logBaiduStage(attempt downloaders.Attempt, stage string, detail map[string]any) {
	slog.Info("Baidu transfer stage", "task_id", attempt.TaskID, "attempt_id", attempt.ID, "stage", stage, "detail", detail)
}

func localCLIPath(base, cloudPath string) (string, error) {
	name, ok := strings.CutPrefix(cloudPath, base+"/")
	local, err := filepath.Localize(name)
	if !ok || err != nil || name == "." || strings.ContainsAny(name, "\\\r\n\x00") {
		return "", httpapi.NewProblem(502, "baidu_file_path", "Baidu returned a path outside the task directory")
	}
	for _, component := range strings.Split(name, "/") {
		if strings.HasPrefix(component, ".fetchlane-") || strings.HasSuffix(component, ".fetchlane-part") {
			return "", httpapi.NewProblem(502, "baidu_file_path", "Baidu returned a reserved file name")
		}
	}
	return local, nil
}

func (a *CLIAdapter) listFiles(ctx context.Context, base string) ([]cliFile, error) {
	return a.listCloudFiles(ctx, base, false)
}

func (a *CLIAdapter) listTransferPage(ctx context.Context, parent string, offset, limit int, preferOAuth bool) ([]cliFile, error) {
	authorized := a.official != nil && a.official.api.inRoot(parent) && a.official.api.inTransferInbox(parent)
	if authorized && preferOAuth {
		check, stop := context.WithTimeout(ctx, 3*time.Second)
		files, err := a.official.api.listTransferPage(check, parent, offset, limit)
		stop()
		if err == nil {
			return files, nil
		}
	}
	data, err := a.execute(ctx, 45*time.Second, nil, "ls", parent, "--limit", fmt.Sprint(limit), "--start", fmt.Sprint(offset))
	if err != nil {
		var native *httpapi.Problem
		if authorized && !preferOAuth && errors.As(err, &native) && nativeNumber(native.Errno) == "20013" {
			return a.official.api.listTransferPage(ctx, parent, offset, limit)
		}
		return nil, err
	}
	var files []cliFile
	if json.Unmarshal(data, &files) == nil {
		return files, nil
	}
	var wrapper struct {
		Files []cliFile `json:"files"`
	}
	if json.Unmarshal(data, &wrapper) != nil || wrapper.Files == nil {
		return nil, httpapi.NewProblem(502, "baidu_list_response", "bdpan returned invalid file metadata")
	}
	return wrapper.Files, nil
}

func (a *CLIAdapter) listCloudFiles(ctx context.Context, base string, preferOAuth bool) ([]cliFile, error) {
	queue := []string{base}
	var files []cliFile
	seen := map[string]bool{}
	for i := 0; i < len(queue); i++ {
		parent := queue[i]
		for offset := 0; ; {
			const pageSize = 1000
			page, err := a.listTransferPage(ctx, parent, offset, pageSize, preferOAuth)
			if err != nil {
				return nil, err
			}
			if offset == 0 && len(page) == 1 && page[0].Dir && page[0].Path == parent {
				break
			}
			for _, entry := range page {
				if _, err := localCLIPath(base, entry.Path); err != nil {
					return nil, err
				}
				if path.Dir(entry.Path) != parent || path.Clean(entry.Path) != entry.Path || seen[entry.Path] {
					return nil, httpapi.NewProblem(502, "baidu_file_path", "Baidu returned an invalid child path")
				}
				seen[entry.Path] = true
				if entry.Dir {
					queue = append(queue, entry.Path)
				} else {
					files = append(files, entry)
				}
			}
			if len(files)+len(queue) > 10000 {
				return nil, httpapi.NewProblem(422, "baidu_file_count", "Baidu share exceeds the task file count limit")
			}
			if len(page) < pageSize {
				break
			}
			offset += len(page)
		}
	}
	return files, nil
}

func (a *CLIAdapter) fetchFile(ctx context.Context, folder *os.Root, target, name string, f cliFile) error {
	if err := folder.Remove(cliPart); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := folder.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	if _, err := a.execute(ctx, 24*time.Hour, nil, "download", f.Path, target); err != nil {
		return err
	}
	if !matchesCLIFile(ctx, folder, cliPart, f) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return httpapi.NewProblem(502, "baidu_integrity", "Baidu download did not match the expected file size or checksum")
	}
	return folder.Rename(cliPart, name)
}

func matchesCLIFile(ctx context.Context, folder *os.Root, name string, f cliFile) bool {
	info, err := folder.Lstat(name)
	if err != nil || !info.Mode().IsRegular() || info.Size() != f.Size {
		return false
	}
	// Some list responses contain a provider identifier in the MD5 field.
	// Only a digest in canonical hexadecimal form can verify file contents.
	expected, err := hex.DecodeString(f.MD5)
	if err != nil || len(expected) != md5.Size {
		return true
	}
	file, err := folder.Open(name)
	if err != nil {
		return false
	}
	defer file.Close()
	h, err := newSourceMD5()
	if err != nil {
		return false
	}
	buf := make([]byte, 1<<20)
	for ctx.Err() == nil {
		n, err := file.Read(buf)
		if _, writeErr := h.Write(buf[:n]); writeErr != nil {
			return false
		}
		if errors.Is(err, io.EOF) {
			return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), f.MD5)
		}
		if err != nil {
			return false
		}
	}
	return false
}
