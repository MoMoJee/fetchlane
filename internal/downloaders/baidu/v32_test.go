package baidu

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"sync"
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
