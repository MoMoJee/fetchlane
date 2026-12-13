package aria2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type Adapter struct {
	endpoint, secret, root string
	client                 *http.Client
}

func New(endpoint, secret, root string) (Adapter, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || secret == "" || !path.IsAbs(root) {
		return Adapter{}, errors.New("invalid aria2 settings")
	}
	ip := net.ParseIP(u.Hostname())
	if u.Scheme != "https" && !(u.Scheme == "http" && ip != nil && ip.IsLoopback()) {
		return Adapter{}, errors.New("aria2 RPC requires HTTPS or loopback HTTP")
	}
	return Adapter{endpoint, secret, path.Clean(root), &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

// Capability exposes application bounds on the supported per-download RPC options.
func Capability() downloaders.Capability {
	integer := func(name, label, unit, rpc string, min, max int64) downloaders.Parameter {
		return downloaders.Parameter{Name: name, Label: label, Unit: unit, RPC: rpc, Type: "integer", Min: &min, Max: &max}
	}
	capability := downloaders.URLCapability()
	capability.ParameterMode = "configurable"
	capability.Protocols = append(capability.Protocols, "ftp", "sftp", "magnet", "torrent_url", "torrent_file")
	capability.Parameters = []downloaders.Parameter{
		integer("split", "Concurrent splits", "connections", "split", 1, 16),
		integer("connections_per_server", "Connections per server", "connections", "max-connection-per-server", 1, 16),
		integer("min_split_bytes", "Minimum split size", "bytes", "min-split-size", 1<<20, 1<<30),
		integer("max_download_bytes_per_second", "Download limit (0 = unlimited)", "bytes/s", "max-download-limit", 0, 1<<30),
		integer("connect_timeout_seconds", "Connect timeout", "seconds", "connect-timeout", 1, 600),
		integer("transfer_timeout_seconds", "Transfer timeout", "seconds", "timeout", 1, 600),
		integer("max_tries", "Maximum attempts", "attempts", "max-tries", 1, 20),
		{Name: "resume", Label: "Resume partial downloads", RPC: "continue", Type: "boolean"},
	}
	return capability
}

type item struct {
	Speed      string          `json:"downloadSpeed"`
	FollowedBy []string        `json:"followedBy"`
	Following  string          `json:"following"`
	GID        string          `json:"gid"`
	Status     string          `json:"status"`
	Completed  string          `json:"completedLength"`
	Total      string          `json:"totalLength"`
	ErrorCode  json.RawMessage `json:"errorCode"`
	ErrorText  string          `json:"errorMessage"`
	Directory  string          `json:"dir"`
	Files      []struct {
		Path     string `json:"path"`
		Length   string `json:"length"`
		Selected string `json:"selected"`
	} `json:"files"`
}

func (a Adapter) call(ctx context.Context, method string, params []any, result any) error {
	args := append([]any{"token:" + a.secret}, params...)
	encoded, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": httpapi.RequestID(), "method": "aria2." + method, "params": args})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.endpoint, bytes.NewReader(encoded))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := a.client.Do(req)
	if err != nil {
		return httpapi.NewProblem(502, "aria2_transport", "aria2 RPC did not confirm a response")
	}
	defer res.Body.Close()
	var out struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    json.RawMessage `json:"code"`
			Message string          `json:"message"`
		} `json:"error"`
	}
	decodeErr := json.NewDecoder(http.MaxBytesReader(nil, res.Body, 4<<20)).Decode(&out)
	if out.Error != nil {
		return &httpapi.Problem{Status: 502, Code: out.Error.Code, Source: "aria2", HTTPStatus: res.StatusCode, RawMessage: strings.ReplaceAll(out.Error.Message, a.secret, "[redacted]")}
	}
	if decodeErr != nil || res.StatusCode != 200 {
		return &httpapi.Problem{Status: 502, Code: res.StatusCode, Source: "aria2", HTTPStatus: res.StatusCode, RawMessage: http.StatusText(res.StatusCode)}
	}
	if result != nil {
		return json.Unmarshal(out.Result, result)
	}
	return nil
}

func (a Adapter) Submit(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if len(attempt.ID) != 32 || attempt.ID != attempt.Folder {
		return downloaders.Observation{}, errors.New("invalid aria2 attempt")
	}
	gid := attempt.ID[:16]
	var actual string
	opts, err := Capability().RPCOptions(attempt.Options)
	if err != nil {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
	}
	opts["gid"], opts["dir"] = gid, path.Join(a.root, attempt.Folder)
	opts["allow-overwrite"], opts["auto-file-renaming"] = "false", "false"
	opts["seed-time"], opts["follow-torrent"], opts["follow-metalink"] = "0", "false", "false"
	method, args := "addUri", []any{[]string{attempt.Source.URL}, opts}
	if attempt.Source.Kind == "torrent_file" || attempt.Source.Kind == "torrent_url" {
		data, err := downloaders.LoadTorrent(ctx, attempt.Source)
		if err != nil {
			return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
		}
		method, args = "addTorrent", []any{data, []string{}, opts}
	}
	if attempt.BeforeSubmit != nil {
		if err := attempt.BeforeSubmit(ctx); err != nil {
			return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
		}
	}
	err = a.call(ctx, method, args, &actual)
	if err != nil {
		var rejection *httpapi.Problem
		var nativeCode json.RawMessage
		if errors.As(err, &rejection) {
			nativeCode, _ = rejection.Code.(json.RawMessage)
		}
		if len(nativeCode) > 0 {
			// A native rejection plus an explicit missing GID establishes that
			// this attempt was not accepted, while transport errors remain ambiguous.
			_, statusErr := a.status(ctx, gid)
			if errors.Is(statusErr, downloaders.ErrJobMissing) {
				return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err, Cleanup: true}
			}
		}
		return downloaders.Observation{}, err
	}
	if actual != gid {
		return downloaders.Observation{}, errors.New("aria2 returned mismatched GID")
	}
	return downloaders.Observation{JobID: gid, Phase: "running"}, nil
}

// A magnet metadata job can point at the payload GID. Keep the original job ID in
// FetchLane and accept only a uniquely linked child reported by the same daemon.
func (a Adapter) status(ctx context.Context, id string) (item, error) {
	var parent item
	if err := a.call(ctx, "tellStatus", []any{id}, &parent); err != nil {
		var problem *httpapi.Problem
		if errors.As(err, &problem) && problem.Source == "aria2" && strings.Contains(problem.RawMessage, "GID "+id+" is not found") {
			return item{}, errors.Join(downloaders.ErrJobMissing, err)
		}
		return item{}, err
	}
	if parent.GID != id {
		return item{}, httpapi.NewProblem(502, "aria2_job_identity", "aria2 returned a different job")
	}
	if len(parent.FollowedBy) == 0 {
		return parent, nil
	}
	if len(parent.FollowedBy) != 1 || parent.FollowedBy[0] == id {
		return item{}, httpapi.NewProblem(502, "aria2_job_identity", "aria2 reported an ambiguous child job")
	}
	var payload item
	if err := a.call(ctx, "tellStatus", []any{parent.FollowedBy[0]}, &payload); err != nil {
		return item{}, err
	}
	if payload.GID != parent.FollowedBy[0] || payload.Following != id {
		return item{}, httpapi.NewProblem(502, "aria2_job_identity", "aria2 child job does not match the parent")
	}
	return payload, nil
}

func (a Adapter) Query(ctx context.Context, id string) (downloaders.Observation, error) {
	n, err := a.status(ctx, id)
	if err != nil {
		return downloaders.Observation{}, err
	}
	done, _ := strconv.ParseInt(n.Completed, 10, 64)
	total, _ := strconv.ParseInt(n.Total, 10, 64)
	out := downloaders.Observation{JobID: id, Bytes: done, Total: total, Phase: "running", NativeState: n.Status}
	if speed, err := strconv.ParseInt(n.Speed, 10, 64); err == nil && speed >= 0 {
		out.Speed = &speed
		out.SpeedSource = "aria2_rpc"
	}
	if total > 0 {
		out.Progress = min(100, 100*float64(done)/float64(total))
	}
	switch n.Status {
	case "complete":
		out.Phase = "complete"
	case "removed":
		out.Phase = "cancelled"
	case "error":
		out.Phase = "failed"
		var code any = n.ErrorCode
		if len(n.ErrorCode) == 0 || string(n.ErrorCode) == "null" {
			code = "aria2_failed_without_code"
		}
		return out, &httpapi.Problem{Status: 502, Code: code, Source: "aria2", RawMessage: strings.ReplaceAll(n.ErrorText, a.secret, "[redacted]")}
	}
	return out, nil
}

func (a Adapter) Cancel(ctx context.Context, id string) error {
	status, err := a.status(ctx, id)
	if err != nil {
		return err
	}
	return a.call(ctx, "remove", []any{status.GID}, nil)
}
func (a Adapter) Reconcile(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if len(attempt.ID) != 32 {
		return downloaders.Observation{}, errors.New("invalid aria2 attempt")
	}
	return a.Query(ctx, attempt.ID[:16])
}

func (a Adapter) Outputs(ctx context.Context, attempt downloaders.Attempt, id string) ([]downloaders.Output, error) {
	row, err := a.status(ctx, id)
	if err != nil {
		return nil, err
	}
	prefix := path.Join(a.root, attempt.Folder) + "/"
	if row.Status != "complete" {
		return nil, errors.New("aria2 job not complete")
	}
	var out []downloaders.Output
	for _, f := range row.Files {
		if f.Selected != "true" {
			continue
		}
		name, ok := strings.CutPrefix(path.Clean(f.Path), prefix)
		if !ok || name == "" || strings.Contains(name, "\\") {
			return nil, fmt.Errorf("%w: aria2 output outside attempt directory", downloaders.ErrInvalidOutput)
		}
		size, err := strconv.ParseInt(f.Length, 10, 64)
		if err != nil || size < 0 {
			return nil, fmt.Errorf("%w: invalid aria2 output length", downloaders.ErrInvalidOutput)
		}
		out = append(out, downloaders.Output{RelativePath: attempt.Folder + "/" + name, Size: size})
	}
	return out, nil
}

// GlobalRates returns only aria2's own daemon counters. An operator running a shared
// daemon should interpret these as daemon rates, which may include jobs outside FetchLane.
func (a Adapter) GlobalRates(ctx context.Context) (download, upload int64, err error) {
	var result struct {
		Download string `json:"downloadSpeed"`
		Upload   string `json:"uploadSpeed"`
	}
	if err := a.call(ctx, "getGlobalStat", nil, &result); err != nil {
		return 0, 0, err
	}
	download, err = strconv.ParseInt(result.Download, 10, 64)
	if err != nil || download < 0 {
		return 0, 0, errors.New("aria2 download rate unavailable")
	}
	upload, err = strconv.ParseInt(result.Upload, 10, 64)
	if err != nil || upload < 0 {
		return 0, 0, errors.New("aria2 upload rate unavailable")
	}
	return download, upload, nil
}
