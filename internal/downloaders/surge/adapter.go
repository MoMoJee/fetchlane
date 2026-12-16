package surge

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

var attemptID = regexp.MustCompile(`^[0-9a-f]{32}$`)
var preflightID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
var nativeCode = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

func Capability() downloaders.Capability {
	c := downloaders.URLCapability()
	c.ParameterMode = "configurable"
	c.Parameters = append(c.Parameters, downloaders.Parameter{Name: "expected_sha256", Type: "sha256", Label: "预期 SHA-256", RPC: "expected_sha256"})
	return c
}

type Adapter struct {
	Client                *Client
	LocalRoot, RemoteRoot string
	Workers               int
}

type artifact struct {
	OnExists       string `json:"on_exists,omitempty"`
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`
	SHA256         string `json:"sha256,omitempty"`
	Verification   string `json:"verification,omitempty"`
}

type result struct {
	ID       string   `json:"id"`
	Status   string   `json:"status"`
	Filename string   `json:"filename"`
	DestPath string   `json:"dest_path"`
	Code     string   `json:"error_code"`
	Bytes    int64    `json:"downloaded"`
	Total    int64    `json:"total_size"`
	Progress float64  `json:"progress"`
	Speed    float64  `json:"speed"`
	Artifact artifact `json:"artifact"`
}

func filename(source downloaders.Source) string {
	u, _ := url.Parse(source.URL)
	name := path.Base(u.Path)
	if name == "." || !filepath.IsLocal(name) || strings.HasSuffix(name, ".") || strings.HasSuffix(name, " ") ||
		strings.ContainsAny(name, "/\\:*?\"<>|\r\n\t\x00") || strings.Contains(name, "..") || len(name) > 180 || strings.HasSuffix(name, ".fetchlane-part") {
		return "download"
	}
	return name
}

func (a Adapter) Submit(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	empty := downloaders.Observation{}
	if !attemptID.MatchString(attempt.ID) || attempt.Folder != attempt.ID || attempt.BeforeSubmit == nil {
		return empty, &downloaders.Unsubmitted{Err: errors.New("invalid Surge submission fence or attempt directory")}
	}
	options, err := Capability().RPCOptions(attempt.Options)
	if err != nil {
		return empty, &downloaders.Unsubmitted{Err: err}
	}
	if !a.Client.Ready() {
		return empty, &downloaders.Unsubmitted{Err: httpapi.NewProblem(503, "surge_unavailable", "Surge proxy readiness is unavailable")}
	}
	if err := checkSource(ctx, attempt.Source, a.Client.lookup); err != nil {
		return empty, &downloaders.Unsubmitted{Err: httpapi.NewProblem(422, "surge_source", err.Error())}
	}
	root, err := os.OpenRoot(a.LocalRoot)
	if err != nil {
		return empty, &downloaders.Unsubmitted{Err: err}
	}
	defer root.Close()
	if err := root.Mkdir(attempt.Folder, 0770); err != nil {
		return empty, &downloaders.Unsubmitted{Err: err}
	}
	if err := attempt.BeforeSubmit(ctx); err != nil {
		return empty, &downloaders.Unsubmitted{Err: err, Cleanup: true}
	}
	request := struct {
		URL          string   `json:"url"`
		Filename     string   `json:"filename"`
		Path         string   `json:"path"`
		SkipApproval bool     `json:"skip_approval"`
		SkipDup      bool     `json:"skip_duplicate_warning"`
		ExplicitPath bool     `json:"is_explicit_category"`
		Workers      int      `json:"workers,omitempty"`
		Artifact     artifact `json:"artifact"`
	}{attempt.Source.URL, filename(attempt.Source), path.Join(a.RemoteRoot, attempt.Folder), true, true, true, a.Workers,
		artifact{OnExists: "fail", ExpectedSHA256: options["expected_sha256"]}}
	var created struct{ ID, Status string }
	if err := a.Client.do(ctx, http.MethodPost, a.endpoint("/download", attempt.ID), true, request, &created, false); err != nil {
		return empty, err // A disconnect or upstream 504 can precede a late enqueue.
	}
	if created.ID != attempt.ID || created.Status != "queued" {
		return empty, errors.New("unexpected Surge submission acknowledgement")
	}
	return downloaders.Observation{JobID: attempt.ID, Phase: "running", NativeState: created.Status}, nil
}

func (a Adapter) endpoint(route, id string) string {
	return a.Client.endpoint + route + "?id=" + url.QueryEscape(id)
}

func (a Adapter) snapshot(ctx context.Context, id string) (result, error) {
	var snapshot result
	if !attemptID.MatchString(id) && !preflightID.MatchString(id) {
		return snapshot, errors.New("invalid Surge job ID")
	}
	err := a.Client.do(ctx, http.MethodGet, a.endpoint("/download/result", id), true, nil, &snapshot, true)
	if err == statusError(http.StatusNotFound) {
		return snapshot, downloaders.ErrJobMissing
	}
	if err == statusError(http.StatusConflict) && attemptID.MatchString(id) {
		return result{ID: id, Status: "error", Code: "artifact_unavailable"}, nil
	}
	if err == nil && snapshot.ID != id {
		return result{}, errors.New("Surge result ID mismatch")
	}
	if err == nil && preflightID.MatchString(id) && (snapshot.Status != "error" || snapshot.Bytes != 0 || snapshot.Total != 0) {
		return result{}, errors.New("unexpected Surge preflight status")
	}
	return snapshot, err
}

func (a Adapter) Query(ctx context.Context, id string) (downloaders.Observation, error) {
	r, err := a.snapshot(ctx, id)
	if err != nil {
		return downloaders.Observation{}, err
	}
	return observation(r)
}

func observation(r result) (downloaders.Observation, error) {
	o := downloaders.Observation{JobID: r.ID, NativeState: r.Status, Bytes: max(0, r.Bytes), Total: max(0, r.Total), Progress: min(100, max(0, r.Progress))}
	switch r.Status {
	case "queued", "downloading", "pausing", "verifying", "finalizing", "paused":
		o.Phase = "running"
		if r.Status == "downloading" && r.Speed >= 0 && r.Speed < 1<<62 {
			speed := int64(r.Speed)
			o.Speed, o.SpeedSource = &speed, "surge_native"
		}
	case "completed":
		o.Phase = "complete"
	case "error":
		o.Phase = "failed"
		code := "surge_failed"
		if preflightID.MatchString(r.ID) {
			code = "surge_preflight_failed"
		}
		if nativeCode.MatchString(r.Code) {
			code = "surge_" + r.Code
		}
		return o, httpapi.NewProblem(502, code, "Surge could not complete the download")
	default:
		return downloaders.Observation{}, errors.New("unrecognized Surge download status")
	}
	return o, nil
}

func (a Adapter) Reconcile(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if !attemptID.MatchString(attempt.ID) || attempt.Folder != attempt.ID {
		return downloaders.Observation{}, errors.New("invalid Surge attempt")
	}
	o, err := a.Query(ctx, attempt.ID)
	if !errors.Is(err, downloaders.ErrJobMissing) {
		return o, err
	}
	// v0.13.1 recordPreflightDownloadError generates its own UUID. The list
	// locates candidates only. Never adopt an active job or trust a list alone.
	var history []struct {
		ID, Status, Filename, URL string
		DestPath                  string `json:"dest_path"`
		Bytes                     int64  `json:"downloaded"`
		Total                     int64  `json:"total_size"`
	}
	if err := a.Client.do(ctx, http.MethodGet, a.Client.endpoint+"/list", true, nil, &history, false); err != nil {
		return o, err
	}
	dir := path.Join(a.RemoteRoot, attempt.ID)
	var id, dest string
	for _, row := range history {
		if row.ID == attempt.ID {
			return a.Query(ctx, attempt.ID)
		}
		if row.DestPath != dir && !strings.HasPrefix(row.DestPath, dir+"/") {
			continue
		}
		if id != "" || !preflightID.MatchString(row.ID) || row.Status != "error" || row.Bytes != 0 || row.Total != 0 ||
			row.URL != attempt.Source.URL || row.URL == "" || !preflightPath(dir, row.DestPath, row.Filename) {
			return o, errors.New("unconfirmed Surge preflight identity")
		}
		id, dest = row.ID, row.DestPath
	}
	if id == "" {
		return o, downloaders.ErrJobMissing
	}
	r, err := a.snapshot(ctx, id)
	if err != nil {
		return o, err
	}
	if r.DestPath != dest || !preflightPath(dir, r.DestPath, r.Filename) {
		return o, errors.New("Surge preflight result mismatch")
	}
	// An enqueue may have completed while the history was being read.
	if current, err := a.Query(ctx, attempt.ID); !errors.Is(err, downloaders.ErrJobMissing) {
		return current, err
	}
	return observation(r)
}

// Surge derives this filename from the URL, independently of the submitted name.
func preflightPath(dir, dest, name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00") && dest == dir+"/"+name
}

func (a Adapter) Cancel(ctx context.Context, id string) error {
	if !attemptID.MatchString(id) {
		return errors.New("invalid Surge job ID")
	}
	return a.Client.do(ctx, http.MethodPost, a.endpoint("/delete", id), true, nil, nil, false)
}

func (a Adapter) Resume(ctx context.Context, id string) error {
	if !attemptID.MatchString(id) {
		return errors.New("invalid Surge job ID")
	}
	if !a.Client.Ready() {
		return nil
	}
	return a.Client.do(ctx, http.MethodPost, a.endpoint("/resume", id), true, nil, nil, false)
}

func (a Adapter) CleanupAttempt(ctx context.Context, id string) error {
	if err := a.Cancel(ctx, id); err != nil {
		return err
	}
	return a.confirmRemoval(ctx, id)
}

// CleanupJob runs only after the association has been committed. A crash
// after /delete can then be recovered by checking the same UUID again.
func (a Adapter) CleanupJob(ctx context.Context, attempt, id string) error {
	if id == "" || id == attempt {
		return a.CleanupAttempt(ctx, attempt)
	}
	if !attemptID.MatchString(attempt) || !preflightID.MatchString(id) {
		return errors.New("invalid Surge preflight identity")
	}
	if _, err := a.snapshot(ctx, attempt); !errors.Is(err, downloaders.ErrJobMissing) {
		return errors.New("Surge submission may still be active")
	}
	r, err := a.snapshot(ctx, id)
	if errors.Is(err, downloaders.ErrJobMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	if !preflightPath(path.Join(a.RemoteRoot, attempt), r.DestPath, r.Filename) {
		return errors.New("Surge preflight directory mismatch")
	}
	if err := a.Client.do(ctx, http.MethodPost, a.endpoint("/delete", id), true, nil, nil, false); err != nil {
		return err
	}
	return a.confirmRemoval(ctx, id)
}

func (a Adapter) confirmRemoval(ctx context.Context, id string) error {
	_, err := a.snapshot(ctx, id)
	if errors.Is(err, downloaders.ErrJobMissing) {
		return nil
	}
	if err != nil {
		return err
	}
	return errors.New("waiting for Surge to remove the download record")
}

func (a Adapter) Outputs(ctx context.Context, attempt downloaders.Attempt, id string) ([]downloaders.Output, error) {
	r, err := a.snapshot(ctx, id)
	if err != nil {
		return nil, err
	}
	if attempt.ID != id || attempt.Folder != id || !AcceptsSource(attempt.Source) {
		return nil, errors.New("invalid Surge artifact identity")
	}
	name := filename(attempt.Source)
	rel := path.Join(id, name)
	if r.Status != "completed" || r.Filename != name || r.DestPath != path.Join(a.RemoteRoot, rel) || r.Bytes < 0 || (r.Total > 0 && r.Total != r.Bytes) {
		return nil, fmt.Errorf("%w: invalid Surge finalized result", downloaders.ErrInvalidOutput)
	}
	option, err := Capability().RPCOptions(attempt.Options)
	if err != nil {
		return nil, err
	}
	if expected := option["expected_sha256"]; expected != "" &&
		(r.Artifact.Verification != "verified" || r.Artifact.ExpectedSHA256 != expected || r.Artifact.SHA256 != expected) {
		return nil, fmt.Errorf("%w: Surge result does not verify the expected SHA-256", downloaders.ErrInvalidOutput)
	}
	digest := r.Artifact.SHA256
	if digest != "" {
		if decoded, err := hex.DecodeString(digest); err != nil || len(decoded) != 32 || r.Artifact.Verification != "verified" {
			return nil, fmt.Errorf("%w: invalid Surge result SHA-256", downloaders.ErrInvalidOutput)
		}
	}
	root, err := os.OpenRoot(a.LocalRoot)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	folder, err := root.Lstat(id)
	if err != nil || !folder.IsDir() {
		return nil, errors.New("Surge attempt directory is unavailable")
	}
	info, err := root.Lstat(filepath.FromSlash(rel))
	if err != nil || !info.Mode().IsRegular() || info.Size() != r.Bytes {
		return nil, fmt.Errorf("%w: Surge artifact differs from the finalized result", downloaders.ErrInvalidOutput)
	}
	return []downloaders.Output{{RelativePath: rel, Size: r.Bytes, SHA256: strings.ToLower(digest), ExactSize: true}}, nil
}

var _ downloaders.Adapter = Adapter{}
var _ downloaders.AttemptCleaner = Adapter{}
var _ downloaders.AttemptResumer = Adapter{}
