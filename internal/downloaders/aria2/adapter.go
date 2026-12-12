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

type item struct {
	GID       string `json:"gid"`
	Status    string `json:"status"`
	Completed string `json:"completedLength"`
	Total     string `json:"totalLength"`
	ErrorCode string `json:"errorCode"`
	ErrorText string `json:"errorMessage"`
	Directory string `json:"dir"`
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
	err := a.call(ctx, "addUri", []any{[]string{attempt.Source.URL}, map[string]string{"gid": gid, "dir": path.Join(a.root, attempt.Folder), "allow-overwrite": "false", "auto-file-renaming": "false"}}, &actual)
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
		return out, &httpapi.Problem{Status: 502, Code: n.ErrorCode, Source: "aria2", RawMessage: n.ErrorText}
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
