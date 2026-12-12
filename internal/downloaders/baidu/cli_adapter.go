package baidu

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// CLIAdapter accepts share links only. The administrator's existing cloud files
// are not exposed by path or ID with this backend.
type CLIAdapter struct {
	execute func(context.Context, time.Duration, []string, ...string) (json.RawMessage, error)
	ssd     string
	cleanup bool
	mu      sync.Mutex
	jobs    map[string]*cliJob
}

type cliJob struct {
	done        chan struct{}
	cancel      context.CancelFunc
	state       atomic.Pointer[string]
	bytes       atomic.Int64
	total       atomic.Int64
	sampleMu    sync.Mutex
	sampleBytes int64
	sampleTime  time.Time
	err         error
}

type cliFile struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
	MD5  string `json:"md5"`
	Dir  bool   `json:"isdir"`
}

type cliManifest struct {
	TransferStarted bool                 `json:"transfer_started"`
	TransferDone    bool                 `json:"transfer_done"`
	Files           []cliFile            `json:"files,omitempty"`
	Outputs         []downloaders.Output `json:"outputs,omitempty"`
	Failure         *httpapi.Problem     `json:"failure,omitempty"`
}

func NewCLIAdapter(executable, config, ssd string, cleanup bool) *CLIAdapter {
	cli := CLI{Path: executable, Config: config}
	return &CLIAdapter{execute: cli.run, ssd: ssd, cleanup: cleanup, jobs: make(map[string]*cliJob)}
}

func (a *CLIAdapter) Submit(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if !attemptName.MatchString(attempt.ID) || attempt.ID != attempt.Folder || attempt.Source.Kind != "baidu_share" {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: errors.New("invalid Baidu share attempt")}
	}
	u, err := url.Parse(attempt.Source.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Hostname() == "" {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: errors.New("invalid Baidu share URL")}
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
		if *state == "downloading" {
			if info, err := os.Lstat(filepath.Join(a.ssd, id, cliPart)); err == nil && info.Mode().IsRegular() {
				o.Bytes = min(o.Total, o.Bytes+info.Size())
			}
		}
	}
	if o.Total > 0 {
		o.Progress = 100 * float64(o.Bytes) / float64(o.Total)
	}
	j.sampleMu.Lock()
	if now := time.Now(); j.sampleTime.IsZero() || now.Sub(j.sampleTime) >= 500*time.Millisecond {
		if !j.sampleTime.IsZero() && o.Bytes >= j.sampleBytes && o.NativeState == "downloading" {
			speed := int64(float64(o.Bytes-j.sampleBytes) / now.Sub(j.sampleTime).Seconds())
			o.Speed, o.SpeedSource = &speed, "staging_delta"
		}
		j.sampleBytes, j.sampleTime = o.Bytes, now
	}
	j.sampleMu.Unlock()
	select {
	case <-j.done:
		a.mu.Lock()
		if a.jobs[id] == j {
			delete(a.jobs, id)
		}
		a.mu.Unlock()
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

func (a *CLIAdapter) Outputs(_ context.Context, attempt downloaders.Attempt, id string) ([]downloaders.Output, error) {
	if !attemptName.MatchString(id) || id != attempt.ID || id != attempt.Folder {
		return nil, errors.New("invalid Baidu output identifier")
	}
	folder, err := os.OpenRoot(filepath.Join(a.ssd, id))
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	m, err := loadCLIManifest(folder)
	if err == nil && len(m.Outputs) == 0 {
		err = errors.New("Baidu download has no verified output")
	}
	return m.Outputs, err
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
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	const temp = cliReceipt + ".tmp"
	f, err := folder.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	return folder.Rename(temp, cliReceipt)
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
		for _, output := range m.Outputs {
			j.total.Add(output.Size)
		}
		return nil
	}
	remote := cliInbox + "/" + attempt.ID
	if !m.TransferDone {
		if m.TransferStarted {
			return httpapi.NewProblem(409, "baidu_transfer_unconfirmed", "Baidu transfer was interrupted before confirmation")
		}
		m.TransferStarted = true
		if err := saveCLIManifest(folder, m); err != nil {
			return err
		}
		j.state.Store(new("transferring"))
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
				message := state.Message
				if len(state.TaskID) != 0 && string(state.TaskID) != "null" {
					message = strings.TrimSpace(message + " task_id=" + string(state.TaskID))
				}
				err = cliProblem(nil, nil, state.HTTPStatus, state, message, []string{attempt.Source.URL, attempt.Source.ExtractionCode})
			}
		}
		if err != nil {
			if errors.As(err, &m.Failure) {
				_ = saveCLIManifest(folder, m)
			}
			return err
		}
		m.TransferDone = true
		if err := saveCLIManifest(folder, m); err != nil {
			return err
		}
	}
	if len(m.Files) == 0 {
		m.Files, err = a.listFiles(ctx, remote)
		if err != nil {
			return err
		}
		if len(m.Files) == 0 {
			return httpapi.NewProblem(502, "baidu_empty_transfer", "Baidu transfer contains no files")
		}
		if err := saveCLIManifest(folder, m); err != nil {
			return err
		}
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
	j.state.Store(new("downloading"))
	var outputs []downloaders.Output
	for _, f := range m.Files {
		name, err := localCLIPath(remote, f.Path)
		if err != nil {
			return err
		}
		slashName := filepath.ToSlash(name)
		if !matchesCLIFile(ctx, folder, name, f) {
			if err := a.fetchFile(ctx, folder, filepath.Join(a.ssd, attempt.Folder, cliPart), name, f); err != nil {
				return err
			}
		}
		j.bytes.Add(f.Size)
		outputs = append(outputs, downloaders.Output{RelativePath: attempt.Folder + "/" + slashName, Size: f.Size})
	}
	m.Outputs = outputs
	if err := saveCLIManifest(folder, m); err != nil {
		return err
	}
	if a.cleanup {
		// The CLI receives only a generated attempt directory under the service's inbox.
		// Delivery is already recoverable from the local receipt if remote cleanup fails.
		_, _ = a.execute(ctx, 45*time.Second, nil, "rm", "--force", remote)
	}
	return nil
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
	queue := []string{base}
	var files []cliFile
	seen := map[string]bool{}
	for i := 0; i < len(queue); i++ {
		parent := queue[i]
		for offset := 0; ; {
			const pageSize = 1000
			data, err := a.execute(ctx, 45*time.Second, nil, "ls", parent, "--limit", fmt.Sprint(pageSize), "--start", fmt.Sprint(offset))
			if err != nil {
				return nil, err
			}
			var page []cliFile
			if json.Unmarshal(data, &page) != nil {
				var wrapper struct {
					Files []cliFile `json:"files"`
				}
				if json.Unmarshal(data, &wrapper) != nil || wrapper.Files == nil {
					return nil, httpapi.NewProblem(502, "baidu_list_response", "bdpan returned invalid file metadata")
				}
				page = wrapper.Files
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
	h := md5.New()
	buf := make([]byte, 1<<20)
	for ctx.Err() == nil {
		n, err := file.Read(buf)
		_, _ = h.Write(buf[:n])
		if errors.Is(err, io.EOF) {
			return strings.EqualFold(hex.EncodeToString(h.Sum(nil)), f.MD5)
		}
		if err != nil {
			return false
		}
	}
	return false
}
