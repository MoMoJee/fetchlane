package xunlei

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

type Adapter struct {
	Client     *Client
	RemoteRoot string
	LocalRoot  string
}

func (a Adapter) rootFolder(ctx context.Context) (NativeFile, error) {
	desired := path.Clean(a.RemoteRoot)
	if !path.IsAbs(desired) || desired == "/" {
		return NativeFile{}, httpapi.NewProblem(502, "xunlei_output_root", "Invalid configured Xunlei output root")
	}
	var parent NativeFile
	seen := map[string]bool{}
	for range 32 {
		entries, err := a.Client.Files(ctx, parent.ID, "drive#folder")
		if err != nil {
			return NativeFile{}, err
		}
		var best NativeFile
		var bestPath string
		for _, entry := range entries {
			real := path.Clean(entry.Params.RealPath)
			if entry.ID == "" || seen[entry.ID] || (!path.IsAbs(real)) {
				continue
			}
			if real == desired || strings.HasPrefix(desired, real+"/") {
				if real == bestPath && entry.ID != best.ID {
					return NativeFile{}, httpapi.NewProblem(502, "xunlei_ambiguous_root", "Configured Xunlei directory is ambiguous")
				}
				if len(real) > len(bestPath) {
					best, bestPath = entry, real
				}
			}
		}
		if best.ID == "" {
			break
		}
		if bestPath == desired {
			return best, nil
		}
		seen[best.ID] = true
		parent = best
	}
	return NativeFile{}, httpapi.NewProblem(502, "xunlei_output_root", "Configured output root was not found")
}

var attemptID = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (a Adapter) folder(ctx context.Context, name string) (NativeFile, error) {
	if !attemptID.MatchString(name) {
		return NativeFile{}, errors.New("invalid Xunlei attempt directory")
	}
	root, err := a.rootFolder(ctx)
	if err != nil {
		return NativeFile{}, err
	}
	children, err := a.Client.Files(ctx, root.ID, "drive#folder")
	if err != nil {
		return NativeFile{}, err
	}
	var match NativeFile
	for _, child := range children {
		if child.ID == "" || child.Name != name || path.Clean(child.Params.RealPath) != path.Join(a.RemoteRoot, name) {
			continue
		}
		if match.ID != "" {
			return NativeFile{}, httpapi.NewProblem(502, "xunlei_ambiguous_folder", "Multiple matching attempt folders")
		}
		match = child
	}
	if match.ID != "" {
		return match, nil
	}
	return NativeFile{}, downloaders.ErrJobMissing
}

func (a Adapter) Submit(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	if !attemptID.MatchString(attempt.Folder) || attempt.ID != attempt.Folder {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: errors.New("invalid Xunlei attempt directory")}
	}
	source := downloaders.CanonicalBTIHMagnet(attempt.Source.URL)
	raw, err := a.Client.Resolve(ctx, source)
	if err != nil {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
	}
	resource, err := readResource(raw)
	if err != nil {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
	}
	root, err := os.OpenRoot(a.LocalRoot)
	if err != nil {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
	}
	err = root.Mkdir(attempt.Folder, 0750)
	root.Close()
	if err != nil {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err}
	}
	folder, err := a.waitForFolder(ctx, attempt.Folder)
	if err != nil {
		return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err, Cleanup: true}
	}
	if attempt.BeforeSubmit != nil {
		if err := attempt.BeforeSubmit(ctx); err != nil {
			return downloaders.Observation{}, &downloaders.Unsubmitted{Err: err, Cleanup: true}
		}
	}
	native, err := a.Client.SubmitURL(ctx, folder.ID, source, resource)
	if err != nil {
		return downloaders.Observation{}, err
	}
	return observation(native), nil
}

func (a Adapter) waitForFolder(ctx context.Context, name string) (NativeFile, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for {
		item, err := a.folder(ctx, name)
		if !errors.Is(err, downloaders.ErrJobMissing) {
			return item, err
		}
		timer := time.NewTimer(250 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return NativeFile{}, httpapi.NewProblem(502, "xunlei_folder_visibility", "Precreated attempt directory did not appear in Xunlei")
		case <-timer.C:
		}
	}
}

func readResource(raw []byte) (Resource, error) {
	var reply struct {
		Resources []Resource `json:"resources"`
		Items     []Resource `json:"items"`
		Files     []Resource `json:"files"`
		List      struct {
			Resources []Resource `json:"resources"`
		} `json:"list"`
	}
	if json.Unmarshal(raw, &reply) == nil {
		for _, list := range [][]Resource{reply.List.Resources, reply.Resources, reply.Items, reply.Files} {
			if len(list) == 1 {
				r := list[0]
				if r.FileName == "" {
					r.FileName = r.Name
				}
				if r.Name == "" {
					r.Name = r.FileName
				}
				if r.Name == "" || r.FileName == "" {
					break
				}
				if len(r.FileSize) == 0 {
					r.FileSize = r.Meta.FileSize
				}
				if len(r.FileSize) == 0 {
					r.FileSize = json.RawMessage(`"0"`)
				}
				if r.FileID == "" {
					r.FileID = r.ID
				}
				if r.MIMEType == "" {
					r.MIMEType = r.Meta.MIMEType
				}
				if len(r.TotalFileCount) == 0 {
					r.TotalFileCount = r.FileCount
					if len(r.TotalFileCount) == 0 {
						r.TotalFileCount = json.RawMessage(`"1"`)
					}
				}
				if len(r.SubFileIndex) == 0 {
					count, _ := strconv.Atoi(nativeDecimal(r.TotalFileCount, "1"))
					if count <= 1 {
						r.SubFileIndex = json.RawMessage(`"--1,"`)
					} else {
						r.SubFileIndex, _ = json.Marshal("0-" + strconv.Itoa(count-1))
					}
				}
				return r, nil
			}
		}
	}
	return Resource{}, httpapi.NewProblem(502, "xunlei_resource_shape", "Xunlei did not resolve a single supported file")
}

func observation(task Task) downloaders.Observation {
	o := downloaders.Observation{JobID: task.ID, Phase: "unknown", NativeState: task.Phase, Total: int64(task.Size)}
	switch task.Phase {
	case "PHASE_TYPE_PENDING", "PHASE_TYPE_RUNNING", "PHASE_TYPE_DOWNLOADING", "PHASE_TYPE_PAUSED":
		o.Phase = "running"
	case "PHASE_TYPE_COMPLETE", "PHASE_TYPE_COMPLETED":
		o.Phase = "complete"
	case "PHASE_TYPE_ERROR", "PHASE_TYPE_FAILED":
		o.Phase = "failed"
	case "PHASE_TYPE_DELETED", "PHASE_TYPE_CANCELLED":
		o.Phase = "cancelled"
	}
	text := strings.Trim(string(task.Progress), `"%`)
	if progress, err := strconv.ParseFloat(text, 64); err == nil && !math.IsNaN(progress) && progress >= 0 && progress <= 100 {
		o.Progress = progress
	}
	if speed, err := strconv.ParseInt(nativeDecimal(task.Params["speed"], ""), 10, 64); err == nil && speed >= 0 {
		o.Speed = &speed
		o.SpeedSource = "xunlei_native"
	}
	if o.Phase == "complete" {
		o.Progress = 100
	}
	return o
}

func (a Adapter) Query(ctx context.Context, id string) (downloaders.Observation, error) {
	native, err := a.Client.TaskByID(ctx, id)
	if err != nil {
		return downloaders.Observation{}, err
	}
	return a.jobObservation(native)
}

var nativeErrorSuffix = regexp.MustCompile(`[(（]([0-9]+)[)）]\s*$`)

func (a Adapter) jobObservation(native Task) (downloaders.Observation, error) {
	o := observation(native)
	if o.Phase != "failed" {
		return o, nil
	}
	var message string
	for _, field := range []string{"error", "error_description", "error_message", "message"} {
		if json.Unmarshal(native.Params[field], &message) == nil && message != "" {
			break
		}
	}
	if message == "" {
		message = native.Message
	}
	var nativeCode any = "xunlei_failed_without_code"
	if code := native.Params["error_code"]; len(code) > 0 && string(code) != "null" && string(code) != "0" && string(code) != `"0"` {
		nativeCode = code
	} else if match := nativeErrorSuffix.FindStringSubmatch(message); len(match) == 2 {
		if code, err := strconv.ParseInt(match[1], 10, 64); err == nil {
			nativeCode = code
		}
	}
	a.Client.mu.Lock()
	token := a.Client.auth
	a.Client.mu.Unlock()
	if token != "" {
		message = strings.ReplaceAll(message, token, "[redacted]")
	}
	if a.Client.password != "" {
		message = strings.ReplaceAll(message, a.Client.password, "[redacted]")
	}
	return o, &httpapi.Problem{Status: 502, Code: nativeCode, Source: "xunlei", RawMessage: message}
}

func (a Adapter) Cancel(ctx context.Context, id string) error { return a.Client.RequestCancel(ctx, id) }

func (a Adapter) Reconcile(ctx context.Context, attempt downloaders.Attempt) (downloaders.Observation, error) {
	folder, err := a.folder(ctx, attempt.Folder)
	if err != nil {
		return downloaders.Observation{}, err
	}
	tasks, err := a.Client.Tasks(ctx)
	if err != nil {
		return downloaders.Observation{}, err
	}
	jobs := map[string]Task{}
	for _, task := range tasks {
		var parent string
		_ = json.Unmarshal(task.Params["parent_folder_id"], &parent)
		if parent == folder.ID && task.ID != "" {
			jobs[task.ID] = task
		}
	}
	entries, err := a.Client.Files(ctx, folder.ID, "")
	if err != nil {
		return downloaders.Observation{}, err
	}
	for _, entry := range entries {
		id := entry.Params.TaskID
		if id == "" || jobs[id].ID == id {
			continue
		}
		task, err := a.Client.TaskByID(ctx, id)
		if err == nil {
			jobs[id] = task
		} else if !errors.Is(err, downloaders.ErrJobMissing) {
			return downloaders.Observation{}, err
		}
	}
	if len(jobs) > 1 {
		return downloaders.Observation{}, httpapi.NewProblem(502, "xunlei_ambiguous_job", "Attempt directory is associated with multiple jobs")
	}
	for _, found := range jobs {
		return a.jobObservation(found)
	}
	return downloaders.Observation{}, downloaders.ErrJobMissing
}

func (a Adapter) Outputs(ctx context.Context, attempt downloaders.Attempt, id string) ([]downloaders.Output, error) {
	folder, err := a.folder(ctx, attempt.Folder)
	if err != nil {
		return nil, err
	}
	var outputs []downloaders.Output
	prefix := path.Join(a.RemoteRoot, attempt.Folder) + "/"
	type directory struct {
		id    string
		owned bool
	}
	queue := []directory{{id: folder.ID}}
	visited := map[string]bool{}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if visited[current.id] || len(visited) >= 4096 {
			return nil, httpapi.NewProblem(502, "xunlei_output_tree", "Unexpected Xunlei output directory tree")
		}
		visited[current.id] = true
		entries, err := a.Client.Files(ctx, current.id, "")
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.Params.TaskID != "" && e.Params.TaskID != id {
				continue
			}
			owned := current.owned || e.Params.TaskID == id
			if !owned && e.Kind != "drive#folder" {
				continue
			}
			name, ok := strings.CutPrefix(path.Clean(e.Params.RealPath), prefix)
			if !ok || name == "" || strings.Contains(name, "\\") {
				return nil, httpapi.NewProblem(502, "xunlei_output_boundary", "Output is outside the attempt folder")
			}
			if e.Kind == "drive#folder" {
				if e.ID == "" {
					return nil, httpapi.NewProblem(502, "xunlei_output_tree", "Output directory has no ID")
				}
				queue = append(queue, directory{e.ID, owned})
				continue
			}
			outputs = append(outputs, downloaders.Output{RelativePath: path.Join(attempt.Folder, name), Size: int64(e.Size)})
		}
	}
	if len(outputs) == 0 {
		return nil, httpapi.NewProblem(502, "xunlei_output_missing", "No output identified for the completed task")
	}
	return outputs, nil
}
