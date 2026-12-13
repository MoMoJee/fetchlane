package baidu

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func TestRequestBudgetRedistributesToThreeWaitingTasks(t *testing.T) {
	var wg sync.WaitGroup
	budget := requestBudget{limit: 192, byTask: make(map[string]int)}
	for range 192 {
		if err := budget.acquire(t.Context(), "first"); err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer wg.Wait()
	defer cancel()
	acquired := make(chan string, 500)
	for _, id := range []string{"first", "second", "third"} {
		for range 80 {
			wg.Go(func() {
				if budget.acquire(ctx, id) == nil {
					acquired <- id
				}
			})
		}
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		budget.mu.Lock()
		waiting := len(budget.waiting)
		budget.mu.Unlock()
		if waiting == 240 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("only %d queued", waiting)
		}
		time.Sleep(time.Millisecond)
	}
	for range 128 {
		budget.release("first")
	}
	for range 128 {
		select {
		case got := <-acquired:
			if got == "first" {
				t.Fatal("borrower kept slot while others waited")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("not woken")
		}
	}
	budget.mu.Lock()
	first, second, third := budget.byTask["first"], budget.byTask["second"], budget.byTask["third"]
	budget.mu.Unlock()
	if first != 64 || second != 64 || third != 64 {
		t.Fatalf("shares %d %d %d", first, second, third)
	}
	cancel()
	wg.Wait()
	for _, id := range []string{"first", "second", "third"} {
		for range 64 {
			budget.release(id)
		}
	}
	if budget.active != 0 || len(budget.waiting) != 0 || len(budget.byTask) != 0 {
		t.Fatalf("leaked requests: %d, %v", budget.active, budget.byTask)
	}
}

func TestSelectedShareReconcilesNativeErrorAndEmptyRoot(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	remote := "/apps/bdpan/FetchLane/inbox/attempt"
	selected := 0
	a := &CLIAdapter{execute: func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		switch args[0] {
		case "mkdir":
			return []byte(`{}`), nil
		case "ls":
			switch {
			case args[1] == remote && selected == 0:
				raw, _ := json.Marshal([]cliFile{{Path: remote, Dir: true}})
				return raw, nil
			case args[1] == remote && selected == 1:
				raw, _ := json.Marshal([]cliFile{{Path: remote + "/dir", Dir: true}})
				return raw, nil
			case args[1] == remote+"/dir" && selected == 1:
				raw, _ := json.Marshal([]cliFile{{Path: remote + "/dir/one", Size: 12}})
				return raw, nil
			case args[1] == remote && selected == 2:
				raw, _ := json.Marshal([]cliFile{{Path: remote + "/one", Size: 11}, {Path: remote + "/dir", Dir: true}})
				return raw, nil
			case args[1] == remote+"/dir" && selected == 2:
				raw, _ := json.Marshal([]cliFile{{Path: remote + "/dir/one", Size: 12}})
				return raw, nil
			default:
				t.Fatalf("unexpected list %v", args)
			}
		case "transfer":
			switch args[1] {
			case "list":
				switch {
				case strings.Contains(strings.Join(args, " "), "--source-dir=/dir"):
					return []byte(`{"count":1,"has_more":false,"items":[{"path":"/dir/one","fs_id":"9007199254740994","size":12,"isdir":0}]}`), nil
				case args[3] == "1":
					return []byte(`{"count":1,"has_more":true,"items":[{"path":"/dir","fs_id":"42","isdir":1}]}`), nil
				default:
					return []byte(`{"count":1,"has_more":false,"items":[{"path":"/one","fs_id":"9007199254740993","size":11,"isdir":0}]}`), nil
				}
			case "select":
				selected++
				if selected == 1 && (args[3] != "9007199254740994" || args[5] != remote+"/dir") || selected == 2 && (args[3] != "9007199254740993" || args[5] != remote) || selected > 2 {
					t.Fatalf("wrong selection %v", args)
				}
				return nil, &httpapi.Problem{Status: 502, Code: 20013, Errno: json.RawMessage(`20013`), RawMessage: "scene: mkdir check: file list"}
			}
		}
		t.Fatalf("unexpected CLI %v", args)
		return nil, nil
	}}
	attempt := downloaders.Attempt{ID: "attempt", Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/test"}}
	m := cliManifest{}
	if err := a.prepareSelectedShare(t.Context(), attempt, &cliJob{}, root, &m, remote); err != nil {
		t.Fatal(err)
	}
	if !m.TransferDone || !m.TransferStarted || len(m.Files) != 2 || selected != 2 {
		t.Fatalf("manifest=%+v select=%d", m, selected)
	}
}

func TestConnectionBudgetYieldsBorrowedSocketsToWaitingTask(t *testing.T) {
	b := connectionBudget{limit: 2}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := context.WithValue(ctx, requestTaskKey{}, "borrower")
	c := context.WithValue(ctx, requestTaskKey{}, "new")
	for range 2 {
		if err := b.acquire(a, 100); err != nil {
			t.Fatal(err)
		}
	}
	granted := make(chan string, 2)
	go func() {
		if b.acquire(a, 100) == nil {
			granted <- "borrower"
		}
	}()
	go func() {
		if b.acquire(c, 0) == nil {
			granted <- "new"
		}
	}()
	deadline := time.Now().Add(time.Second)
	for !b.shouldYield("borrower") && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !b.shouldYield("borrower") {
		t.Fatal("second task did not get a demand signal")
	}
	b.releaseTask("borrower")
	select {
	case got := <-granted:
		if got != "new" {
			t.Fatalf("socket granted to %s", got)
		}
	case <-time.After(time.Second):
		t.Fatal("did not return borrowed socket")
	}
	b.releaseTask("new")
	select {
	case got := <-granted:
		if got != "borrower" {
			t.Fatalf("socket granted to %s", got)
		}
	case <-time.After(time.Second):
		t.Fatal("did not reborrow idle socket")
	}
	b.releaseTask("borrower")
	b.releaseTask("borrower")
	if n, _ := b.occupancy(); n != 0 {
		t.Fatalf("socket leak %d", n)
	}
}

func TestSingleParentSelectionLandsAtAttemptRootAndRestoresLogicalPaths(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	remote := cliInbox + "/attempt"
	var mkdirs, lists, submits atomic.Int32
	a := &CLIAdapter{execute: func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		switch args[0] {
		case "mkdir":
			if args[1] != remote || mkdirs.Add(1) != 1 {
				return nil, fmt.Errorf("unexpected mkdir %v", args)
			}
			return json.RawMessage(`{}`), nil
		case "ls":
			if args[1] != remote || submits.Load() != 1 || lists.Add(1) != 1 {
				return nil, fmt.Errorf("unexpected list %v", args)
			}
			return json.Marshal([]cliFile{{Path: remote + "/one", Size: 31}, {Path: remote + "/two", Size: 12}})
		case "transfer":
			if args[1] == "select" {
				if args[5] != remote || args[3] != "101,102" || submits.Add(1) != 1 {
					return nil, fmt.Errorf("unexpected select %v", args)
				}
				return json.RawMessage(`{"status":"submitted","task_id":42}`), nil
			}
			if len(args) == 7 {
				return json.RawMessage(`{"count":1,"has_more":false,"items":[{"path":"/album","fs_id":"41","isdir":1}]}`), nil
			}
			if strings.Contains(strings.Join(args, " "), "--source-dir=/album") {
				return json.RawMessage(`{"count":2,"has_more":false,"items":[{"path":"/album/one","fs_id":"101","size":31,"isdir":0},{"path":"/album/two","fs_id":"102","size":12,"isdir":0}]}`), nil
			}
		}
		return nil, fmt.Errorf("unexpected command %v", args)
	}}
	attempt := downloaders.Attempt{ID: "attempt", Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/test"}}
	m := cliManifest{}
	if err := a.prepareSelectedShare(t.Context(), attempt, &cliJob{}, root, &m, remote); err != nil {
		t.Fatal(err)
	}
	m, err = loadCLIManifest(root)
	if err != nil {
		t.Fatal(err)
	}
	if !m.TransferDone || m.Selection.LogicalParent != "album" || len(m.Files) != 2 || lists.Load() != 1 || mkdirs.Load() != 1 {
		t.Fatalf("unexpected manifest: %+v", m)
	}
	for i, want := range []string{"album/one", "album/two"} {
		found, err := m.Selection.localPath(remote, m.Files[i].Path)
		if err != nil || filepath.ToSlash(found) != want {
			t.Fatalf("resume mapped %q to %q: %v", m.Files[i].Path, found, err)
		}
	}
	if _, err := m.Selection.localPath(remote, remote+"/wrong/one"); err == nil {
		t.Fatal("accepted nested landed path in flat mapping")
	}
}

func Test20013ConfirmsOnlyTheAuthorizedAttemptWithoutResubmit(t *testing.T) {
	remote := cliInbox + "/1234567890abcdef1234567890abcdef"
	var listing, cli atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listing.Add(1)
		query := r.URL.Query()
		if query.Get("method") != "list" {
			t.Errorf("unexpected method %s", query.Get("method"))
			w.WriteHeader(400)
			return
		}
		switch query.Get("dir") {
		case cliInbox:
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []map[string]any{{"path": remote, "isdir": 1, "fs_id": 42}}})
		case remote:
			_ = json.NewEncoder(w).Encode(map[string]any{"errno": 0, "list": []map[string]any{{"path": remote + "/file", "isdir": 0, "fs_id": 43, "size": 123}}})
		default:
			t.Errorf("unexpected directory %s", query.Get("dir"))
			w.WriteHeader(400)
		}
	}))
	defer api.Close()
	c, err := NewClient("fixture-token", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.base = api.URL
	a := NewParallelAdapter(c, "fixture", "", t.TempDir(), false, false)
	original := &httpapi.Problem{Status: 502, Code: 20013, Errno: json.RawMessage(`20013`), RawMessage: "scene: mkdir check: file list"}
	a.execute = func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		if args[0] != "mkdir" || args[1] != remote || cli.Add(1) != 1 {
			t.Errorf("unexpected CLI action %v", args)
		}
		return nil, original
	}
	if err := a.makeTransferDirectory(t.Context(), remote); err != nil {
		t.Fatal(err)
	}
	if a.confirmTransferDirectory(t.Context(), "/outside/unmanaged") {
		t.Fatal("accepted an unmanaged path")
	}
	entry := shareChild{ID: "21", Relative: "file", Size: 123}
	m := cliManifest{TransferStarted: true, Selection: &shareTransfer{Expected: []shareChild{entry}, Pending: []shareChild{entry}, Problem: original}}
	missing, landed, err := a.confirmShareBatch(t.Context(), &m, remote, nil)
	if err != nil || len(missing) != 0 || len(landed) != 1 || landed[0].Path != remote+"/file" || cli.Load() != 1 || listing.Load() != 2 {
		t.Fatalf("missing=%v landed=%v cli=%d list=%d err=%v", missing, landed, cli.Load(), listing.Load(), err)
	}
}
