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
		strings.ContainsAny(name, "/\\:*?\"<>|\r\n\t\x00") || len(name) > 180 || strings.HasSuffix(name, ".fetchlane-part") {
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
	if !attemptID.MatchString(id) {
		return snapshot, errors.New("invalid Surge job ID")
	}
	err := a.Client.do(ctx, http.MethodGet, a.endpoint("/download/result", id), true, nil, &snapshot, true)
	if err == statusError(http.StatusNotFound) {
		return snapshot, downloaders.ErrJobMissing
	}
	if err == statusError(http.StatusConflict) {
		return result{ID: id, Status: "error", Code: "artifact_unavailable"}, nil
	}
	if err == nil && snapshot.ID != id {
		return result{}, errors.New("Surge result ID mismatch")
	}
	return snapshot, err
}

func (a Adapter) Query(ctx context.Context, id string) (downloaders.Observation, error) {
	r, err := a.snapshot(ctx, id)
	if err != nil {
		return downloaders.Observation{}, err
	}
	o := downloaders.Observation{JobID: id, NativeState: r.Status, Bytes: max(0, r.Bytes), Total: max(0, r.Total), Progress: min(100, max(0, r.Progress))}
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
	return a.Query(ctx, attempt.ID)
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
