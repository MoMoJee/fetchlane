package xunlei

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func TestE01ObservedRequests(t *testing.T) {
	var mutations int
	var fenced atomic.Bool
	var cancelled atomic.Bool
	local := t.TempDir()
	id := strings.Repeat("a", 32)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pass, ok := r.BasicAuth()
		if !ok || user != "fixture" || pass != "fixture-password" {
			t.Error("missing outer authentication")
			w.WriteHeader(401)
			return
		}
		if r.URL.Path == "/panel/" {
			fmt.Fprint(w, `<script>function uiauth(value){ return "fixture-session" }</script>`)
			return
		}
		if r.Header.Get("pan-auth") != "fixture-session" {
			t.Error("missing native session")
		}
		if r.Header.Get("device-space") != "" {
			t.Error("device-space must be per-endpoint, not a transport header")
		}
		var body map[string]any
		if r.Method == "POST" {
			_ = json.NewDecoder(r.Body).Decode(&body)
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /panel/device/info/watch":
			fmt.Fprint(w, `{"target":"disk"}`)
		case "GET /panel/drive/v1/files":
			if r.URL.Query().Get("space") != "disk" {
				t.Error("wrong space")
			}
			switch r.URL.Query().Get("parent_id") {
			case "":
				fmt.Fprint(w, `{"files":[{"id":"root","name":"managed","params":{"RealPath":"/managed"}}]}`)
			case "root":
				if _, err := os.Stat(filepath.Join(local, id)); err != nil {
					t.Error("application must precreate the folder", err)
				}
				fmt.Fprintf(w, `{"files":[{"id":"folder-a","name":%q,"params":{"RealPath":%q}}]}`, id, "/managed/"+id)
			case "folder-a":
				fmt.Fprintf(w, `{"files":[{"name":"same","size":297,"params":{"TaskID":"job-a","RealPath":%q}}]}`, "/managed/"+id+"/same")
			default:
				t.Error("unexpected file parent")
			}
		case "POST /panel/drive/v1/resource/list":
			if body["page_size"] != float64(1000) || body["urls"] != "https://example.invalid/same" {
				t.Error(body)
			}
			fmt.Fprint(w, `{"list":{"resources":[{"name":"same","file_size":297,"file_count":1}]}}`)
		case "POST /panel/drive/v1/task":
			mutations++
			if !fenced.Load() {
				t.Error("task submitted before persistence fence")
			}
			params, _ := body["params"].(map[string]any)
			if body["type"] != "user#download-url" || params["target"] != "disk" || params["parent_folder_id"] != "folder-a" || params["sub_file_index"] != "--1," || body["file_size"] != "297" {
				t.Error(body)
			}
			fmt.Fprint(w, `{"task":{"id":"job-a","phase":"PHASE_TYPE_PENDING","file_size":"297"}}`)
		case "GET /panel/drive/v1/tasks":
			if r.URL.Query().Get("page_token") == "next" {
				if cancelled.Load() {
					fmt.Fprint(w, `{"tasks":[]}`)
					return
				}
				fmt.Fprint(w, `{"tasks":[{"id":"job-a","phase":"PHASE_TYPE_PENDING"}]}`)
				return
			}
			fmt.Fprint(w, `{"tasks":[{"id":"other"}],"next_page_token":"next"}`)
		case "POST /panel/method/patch/drive/v1/task":
			if r.URL.RawQuery != "" {
				w.WriteHeader(http.StatusPaymentRequired)
				fmt.Fprint(w, `{"error_code":500,"error_description":"device_space_not_active"}`)
				return
			}
			spec, _ := body["set_params"].(map[string]any)
			if body["id"] != "job-a" || body["space"] != "disk" || body["type"] != "user#download-url" || spec["spec"] != `{"phase":"delete"}` {
				t.Error("cancel request mismatch")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			cancelled.Store(true)
			fmt.Fprint(w, `{}`)
		default:
			t.Error(r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	c, err := NewClient(s.URL+"/panel", "fixture", "fixture-password", nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	adapter := Adapter{Client: c, LocalRoot: local, RemoteRoot: "/managed"}
	attempt := downloaders.Attempt{ID: id, Folder: id, Source: downloaders.Source{Kind: "url", URL: "https://example.invalid/same"}, BeforeSubmit: func(context.Context) error { fenced.Store(true); return nil }}
	if _, err := adapter.Submit(ctx, downloaders.Attempt{ID: "../escape", Folder: "../escape"}); err == nil {
		t.Fatal("unsafe attempt accepted")
	}
	job, err := adapter.Submit(ctx, attempt)
	if err != nil || job.JobID != "job-a" || job.Total != 297 {
		t.Fatal(job, err)
	}
	if _, err := adapter.Submit(ctx, attempt); err == nil {
		t.Fatal("existing folder accepted for another submission")
	}
	replacement := Adapter{Client: c, LocalRoot: local, RemoteRoot: "/managed"}
	found, err := replacement.Reconcile(ctx, attempt)
	if err != nil || found.JobID != "job-a" {
		t.Fatal(found, err)
	}
	files, err := replacement.Outputs(ctx, attempt, job.JobID)
	if err != nil || len(files) != 1 || files[0].RelativePath != id+"/same" {
		t.Fatal(files, err)
	}
	if err := c.RequestCancel(ctx, job.JobID); err != nil {
		t.Fatal(err)
	}
	if _, err := c.TaskByID(ctx, job.JobID); !errors.Is(err, downloaders.ErrJobMissing) {
		t.Fatal("cancelled job remained visible", err)
	}
	if _, err := c.TaskByID(ctx, "other"); err != nil {
		t.Fatal("other job was affected", err)
	}
	if mutations != 1 {
		t.Fatal(mutations)
	}
}

func TestE17NativeError(t *testing.T) {
	var posts int
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `function uiauth(value) { return "fixture-session" }`)
		case "/device/info/watch":
			fmt.Fprint(w, `{"target":"disk"}`)
		default:
			posts++
			w.WriteHeader(402)
			fmt.Fprint(w, `{"error_code":403,"error_description":"permission_deny: fixture"}`)
		}
	}))
	defer s.Close()
	c, err := NewClient(s.URL, "fixture", "secret", nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = c.SubmitURL(context.Background(), "folder", "https://example.invalid/same", Resource{Name: "same", FileName: "same"})
	var problem *httpapi.Problem
	if !errors.As(err, &problem) || string(problem.Code.(json.RawMessage)) != "403" || problem.HTTPStatus != 402 || problem.RawMessage != "permission_deny: fixture" || posts != 1 {
		t.Fatal(problem, err, posts)
	}
}

func TestE08MagnetAndPausedEd2kNativeFields(t *testing.T) {
	native := Task{ID: "job", Phase: "PHASE_TYPE_PAUSED", Size: 123, Params: map[string]json.RawMessage{"speed": json.RawMessage(`"0"`)}}
	state := observation(native)
	if state.NativeState != "PHASE_TYPE_PAUSED" || state.Phase != "running" || state.Progress != 0 || state.Speed == nil || *state.Speed != 0 {
		t.Fatal(state)
	}
	native.Params["speed"] = json.RawMessage(`""`)
	if observation(native).Speed != nil {
		t.Fatal("missing telemetry must not be replaced by zero")
	}
	r, err := readResource([]byte(`{"list":{"resources":[{"id":"native-resource","name":"payload","file_count":3,"meta":{"file_size":"345"}}]}}`))
	if err != nil || r.FileID != "native-resource" || nativeDecimal(r.SubFileIndex, "") != "0-2" || nativeDecimal(r.FileSize, "") != "345" {
		t.Fatal(r, err)
	}
}

func TestNativeTaskErrorPreservesDetailAndCode(t *testing.T) {
	for _, sample := range []struct{ params, wantCode, message string }{
		{`{"error":"下载(9113)"}`, `9113`, "下载(9113)"},
		{`{"error":"下载(9113)","error_code":"X-100"}`, `"X-100"`, "下载(9113)"},
		{`{"error":"下载（9113）","error_code":0}`, `9113`, "下载（9113）"},
		{`{"message":"失败"}`, `"xunlei_failed_without_code"`, "失败"},
	} {
		task := Task{Phase: "PHASE_TYPE_ERROR", Message: "失败"}
		if err := json.Unmarshal([]byte(sample.params), &task.Params); err != nil {
			t.Fatal(err)
		}
		item, err := (Adapter{Client: &Client{}}).jobObservation(task)
		p, ok := err.(*httpapi.Problem)
		if !ok || item.Phase != "failed" || p.RawMessage != sample.message {
			t.Fatal(item, err)
		}
		code, err := json.Marshal(p.Code)
		if err != nil || string(code) != sample.wantCode {
			t.Fatal(string(code), err)
		}
	}
}
