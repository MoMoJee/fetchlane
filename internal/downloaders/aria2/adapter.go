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
	GID       string          `json:"gid"`
	Status    string          `json:"status"`
	Completed string          `json:"completedLength"`
	Total     string          `json:"totalLength"`
	ErrorCode json.RawMessage `json:"errorCode"`
	ErrorText string          `json:"errorMessage"`
	Directory string          `json:"dir"`
	Files     []struct {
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
	if attempt.BeforeSubmit != nil {
		if err := attempt.BeforeSubmit(ctx); err != nil {
			return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
		}
	}
	err = a.call(ctx, "addUri", []any{[]string{attempt.Source.URL}, opts}, &actual)
	if err != nil {
		return downloaders.Observation{}, err
	}
	if actual != gid {
		return downloaders.Observation{}, errors.New("aria2 returned mismatched GID")
	}
	return downloaders.Observation{JobID: gid, Phase: "running"}, nil
}

func (a Adapter) Query(ctx context.Context, id string) (downloaders.Observation, error) {
	var n item
	if err := a.call(ctx, "tellStatus", []any{id}, &n); err != nil {
		return downloaders.Observation{}, err
	}
	done, _ := strconv.ParseInt(n.Completed, 10, 64)
	total, _ := strconv.ParseInt(n.Total, 10, 64)
	out := downloaders.Observation{JobID: n.GID, Bytes: done, Total: total, Phase: "running"}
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
	return a.call(ctx, "remove", []any{id}, nil)
}
func (a Adapter) Reconcile(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if len(attempt.ID) != 32 {
		return downloaders.Observation{}, errors.New("invalid aria2 attempt")
	}
	return a.Query(ctx, attempt.ID[:16])
}

func (a Adapter) Outputs(ctx context.Context, attempt downloaders.Attempt, id string) ([]downloaders.Output, error) {
	var row item
	if err := a.call(ctx, "tellStatus", []any{id}, &row); err != nil {
		return nil, err
	}
	prefix := path.Join(a.root, attempt.Folder) + "/"
	if row.Status != "complete" || row.GID != id {
		return nil, errors.New("aria2 job not complete")
	}
	var out []downloaders.Output
	for _, f := range row.Files {
		if f.Selected != "true" {
			continue
		}
		name, ok := strings.CutPrefix(path.Clean(f.Path), prefix)
		if !ok || name == "" || strings.ContainsAny(name, "/\\") {
			return nil, fmt.Errorf("aria2 output outside attempt directory")
		}
		size, err := strconv.ParseInt(f.Length, 10, 64)
		if err != nil || size < 0 {
			return nil, errors.New("invalid aria2 output length")
		}
		out = append(out, downloaders.Output{RelativePath: attempt.Folder + "/" + name, Size: size})
	}
	return out, nil
}
