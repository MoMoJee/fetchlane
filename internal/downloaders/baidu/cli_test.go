package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func TestCLIOriginalErrorAndRedaction(t *testing.T) {
	_, err := parseCLI([]byte(`{"code":1,"data":{"errno":13071,"http_status":403},"error":"errno: 13071 https://example.test/s/x?pwd=testcode&access_token=hidden"}`), "", []string{"testcode"}, nil)
	var p *httpapi.Problem
	if !errors.As(err, &p) || string(p.Code.(json.RawMessage)) != "13071" || p.HTTPStatus != 403 || p.RawMessage != "errno: 13071 https://example.test/s/x?pwd=[redacted]&access_token=[redacted]" {
		t.Fatalf("unexpected diagnostic: %#v", p)
	}
}

func TestCLIShareTransferDownloadAndReconcile(t *testing.T) {
	root := t.TempDir()
	const id = "0123456789abcdef0123456789abcdef"
	const remote = cliInbox + "/" + id
	var reserved bool
	var transfers int
	a := NewCLIAdapter("", "", root, false)
	a.execute = func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		switch args[0] {
		case "transfer":
			transfers++
			if args[2] != remote || args[3] != "--pwd=test" {
				return nil, errors.New("transfer arguments invalid")
			}
			return json.RawMessage(`{"count":1}`), nil
		case "ls":
			return json.RawMessage(`[{"path":"` + remote + `/test.txt","size":5,"isdir":false,"md5":"5d41402abc4b2a76b9719d911017c592"}]`), nil
		case "download":
			if !reserved || args[1] != remote+"/test.txt" || args[2] != filepath.Join(root, id, cliPart) {
				return nil, errors.New("download arguments or quota reservation invalid")
			}
			return nil, os.WriteFile(args[2], []byte("hello"), 0600)
		default:
			return nil, errors.New("unexpected native command")
		}
	}
	attempt := downloaders.Attempt{ID: id, Folder: id, Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/example", ExtractionCode: "test"}, ReserveBytes: func(_ context.Context, size int64) error {
		reserved = size == 5
		return nil
	}}
	if err := a.downloadShare(t.Context(), attempt, &cliJob{}); err != nil {
		t.Fatal(err)
	}
	outputs, err := a.Outputs(t.Context(), attempt, id)
	if err != nil || len(outputs) != 1 || outputs[0].Size != 5 || outputs[0].RelativePath != id+"/test.txt" {
		t.Fatalf("outputs=%+v err=%v", outputs, err)
	}
	fresh := NewCLIAdapter("", "", root, false)
	fresh.execute = a.execute
	if err := fresh.downloadShare(t.Context(), attempt, &cliJob{}); err != nil || transfers != 1 {
		t.Fatalf("recovered transfers=%d err=%v", transfers, err)
	}
}

func TestCLIPendingTransferIsNeverResubmitted(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	root := t.TempDir()
	a := NewCLIAdapter("", "", root, false)
	var transfers int
	a.execute = func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		transfers++
		if args[0] != "transfer" {
			return nil, errors.New("unexpected native command")
		}
		return json.RawMessage(`{"status":"submitted","task_id":"123","errno":13998}`), nil
	}
	attempt := downloaders.Attempt{ID: id, Folder: id, Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/example"}}
	for range 2 {
		var p *httpapi.Problem
		err := a.downloadShare(t.Context(), attempt, &cliJob{})
		if !errors.As(err, &p) || p.RawMessage != `task_id="123"` || transfers != 1 {
			t.Fatalf("transfers=%d err=%v", transfers, err)
		}
	}
}

func TestCLIIntegrityWithProviderIdentifier(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := root.WriteFile("sample", []byte("hello"), 0600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		file cliFile
		want bool
	}{
		{cliFile{Size: 5, MD5: "5D41402ABC4B2A76B9719D911017C592"}, true},
		{cliFile{Size: 5, MD5: "6d41402abc4b2a76b9719d911017c592"}, false},
		{cliFile{Size: 5, MD5: "5d41402abv4b2a76b9719d911017c592"}, true},
		{cliFile{Size: 6, MD5: "5d41402abv4b2a76b9719d911017c592"}, false},
	}
	for _, c := range cases {
		if got := matchesCLIFile(t.Context(), root, "sample", c.file); got != c.want {
			t.Errorf("file metadata %+v: got %t, want %t", c.file, got, c.want)
		}
	}
}
func TestDisabledSelfShareRejects13045WithoutOpeningOwnerFile(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef"
	client, err := NewClient("fixture-token", cliInbox, "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	a := NewParallelAdapter(client, "fixture", "", t.TempDir(), true, true)
	calls := 0
	a.execute = func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
		calls++
		if calls != 1 || args[0] != "transfer" || args[1] != "--dir" {
			t.Fatalf("unexpected owner or body operation %q", args)
		}
		return parseCLI([]byte(`{"code":1,"errno":13045,"error":"prohibit transfer self share link"}`), "", nil, nil)
	}
	for _, code := range []string{"zzz0", "", "right"} {
		attempt := downloaders.Attempt{ID: id, Folder: id, Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/fixture", ExtractionCode: code}}
		err := a.downloadShare(context.Background(), attempt, &cliJob{})
		var problem *httpapi.Problem
		if !errors.As(err, &problem) || nativeNumber(problem.Code) != "13045" || problem.RawMessage != "prohibit transfer self share link" {
			t.Fatalf("original refusal lost: %v", err)
		}
		if outputs, err := a.Outputs(context.Background(), attempt, id); err == nil || len(outputs) != 0 {
			t.Fatalf("unexpected published output %v: %v", outputs, err)
		}
	}
}
