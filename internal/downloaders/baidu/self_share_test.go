package baidu

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const selfShareTestRoot = "/apps/bdpan/FetchLane"
const selfShareTestID = "9007199254740997"
const selfShareAttempt = "1234567890abcdef1234567890abcdef"

func newSelfShareTestAdapter(t *testing.T, server *httptest.Server) *CLIAdapter {
	t.Helper()
	c, err := NewClient("fixture-token", "/apps/bdpan", "pan.baidu.com test", nil)
	if err != nil {
		t.Fatal(err)
	}
	c.base = server.URL
	c.links = newLinkPacer(time.Millisecond)
	c.ProtectSelfShareRoot(selfShareTestRoot)
	return NewParallelAdapter(c, "test", "", t.TempDir(), true, true)
}

func selfShareTransferError(code string) error {
	_, err := parseCLI([]byte(`{"code":1,"http_status":403,"error":"baidupan: API error errno=`+code+`: prohibit transfer self share link"}`), "", nil, nil)
	return err
}

func TestVerifiedSelfShareCleansOnlyAttemptInbox(t *testing.T) {
	data := bytes.Repeat([]byte("verified original\n"), 200)
	checksum := fmt.Sprintf("%x", md5.Sum(data))
	parent := selfShareTestRoot + "/manual-folder"
	cloud := parent + "/iso.bin"
	var bodyRequests atomic.Int32
	var readsAllowed atomic.Bool
	var withdrawn bool
	control := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("fsids") != "["+selfShareTestID+"]" {
			t.Error("inexact OAuth file ID")
		}
		fmt.Fprintf(w, `{"errno":0,"list":[{"fs_id":%s,"path":%q,"filename":"iso.bin","size":%d,"md5":%q,"isdir":0,"dlink":"https://d.pcs.baidu.com/file/fixture"}]}`, selfShareTestID, cloud, len(data), checksum)
	}))
	defer control.Close()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var from, to int
		if _, err := fmt.Sscanf(r.Header.Get("Range"), "bytes=%d-%d", &from, &to); err != nil || from < 0 || to >= len(data) || !readsAllowed.Load() {
			t.Error("unexpected body request")
			w.WriteHeader(400)
			return
		}
		bodyRequests.Add(1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", from, to, len(data)))
		w.Header().Set("Content-Length", strconv.Itoa(to-from+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[from : to+1])
	}))
	defer srv.Close()
	a := newSelfShareTestAdapter(t, control)
	a.official.budget = &connectionBudget{limit: 4}
	a.official.chunkSize = 1024
	a.official.pool = testPool(t, srv, a.official.budget)
	transfers, shareListings, ownerListings, removals := 0, 0, 0, 0
	url := "https://pan.baidu.com/s/fixture-share"
	a.execute = func(_ context.Context, _ time.Duration, sensitive []string, args ...string) (json.RawMessage, error) {
		switch {
		case args[0] == "transfer" && args[1] == "list":
			shareListings++
			if withdrawn {
				return nil, selfShareTransferError(`13004`)
			}
			if args[len(args)-1] != url || len(args) != 7 || len(sensitive) != 1 {
				t.Fatal("owner listing must use only the normalized share link")
			}
			return json.RawMessage(fmt.Sprintf(`{"count":1,"has_more":false,"items":[{"fs_id":%q,"name":"iso.bin","size":%d,"is_dir":false,"path":"/untrusted-display-path"}]}`, selfShareTestID, len(data))), nil
		case args[0] == "transfer":
			transfers++
			return nil, selfShareTransferError(`13045`)
		case args[0] == "rm":
			removals++
			if len(args) != 3 || args[2] != cliInbox+"/"+selfShareAttempt {
				t.Fatalf("cleanup escaped attempt inbox: %v", args)
			}
			return json.RawMessage(`{}`), nil
		case args[0] == "ls" && args[1] == parent:
			ownerListings++
			return json.RawMessage(fmt.Sprintf(`[{"fs_id":%s,"fsid":%q,"server_filename":"iso.bin","path":%q,"size":%d,"md5":%q,"isdir":false}]`, selfShareTestID, selfShareTestID, cloud, len(data), checksum)), nil
		default:
			t.Fatal("unexpected mutation or CLI body request", args[0])
			return nil, nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	at := downloaders.Attempt{ID: selfShareAttempt, Folder: selfShareAttempt, Source: downloaders.Source{Kind: "baidu_share", URL: url, ExtractionCode: "code"}, ReserveBytes: func(_ context.Context, size int64) error {
		if size != int64(len(data)) {
			t.Fatalf("reserved %d bytes", size)
		}
		readsAllowed.Store(true)
		return nil
	}}
	if err := a.downloadShare(ctx, at, &cliJob{}); err != nil {
		t.Fatal(err)
	}
	output := filepath.Join(a.ssd, selfShareAttempt, "iso.bin")
	if got, err := os.ReadFile(output); err != nil || !bytes.Equal(got, data) || bodyRequests.Load() < 2 {
		t.Fatalf("Range output differs, requests=%d, error=%v", bodyRequests.Load(), err)
	}
	if err := a.CleanupAttempt(ctx, selfShareAttempt); err != nil || removals != 1 {
		t.Fatalf("expected isolated inbox cleanup, got %d: %v", removals, err)
	}
	folder, err := os.OpenRoot(filepath.Dir(output))
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	m, err := loadCLIManifest(folder)
	if err != nil || m.TransferDone || m.SelfShareRefusal == nil {
		t.Fatalf("invalid original receipt %+v, %v", m, err)
	}
	m.Outputs = nil // Stop after writing the original but before recording the delivery.
	if err := saveCLIManifest(folder, m); err != nil {
		t.Fatal(err)
	}
	requests := bodyRequests.Load()
	if err := a.downloadShare(ctx, at, &cliJob{}); err != nil || transfers != 1 || shareListings != 2 || ownerListings != 2 || bodyRequests.Load() != requests {
		t.Fatalf("failed restart: %v transfers=%d shares=%d owner=%d body=%d", err, transfers, shareListings, ownerListings, bodyRequests.Load())
	}
	withdrawn = true
	if files, err := a.Outputs(ctx, at, at.ID); err == nil || len(files) != 0 {
		t.Fatalf("revoked self-share was available to the finalizer: %v %v", files, err)
	}
	err = a.downloadShare(ctx, at, &cliJob{})
	var p *httpapi.Problem
	if !errors.As(err, &p) || nativeNumber(p.Code) != "13045" || transfers != 1 || bodyRequests.Load() != requests {
		t.Fatalf("withdrawing the share did not prevent resumed delivery: %v", err)
	}
	withdrawn = false
	for i, source := range []downloaders.Source{
		{URL: url},
		{URL: url, ExtractionCode: "wrong"},
		{URL: url + "?pwd=code"},
		{URL: url + "?pwd=wrong"},
	} {
		source.Kind = "baidu_share"
		other := at
		other.ID = fmt.Sprintf("%032x", i+1)
		other.Folder, other.Source = other.ID, source
		if err := a.downloadShare(ctx, other, &cliJob{}); err != nil {
			t.Fatalf("valid link did not resolve identically for input %d: %v", i, err)
		}
		if outputs, err := a.Outputs(ctx, other, other.ID); err != nil || len(outputs) != 1 {
			t.Fatalf("verified output not retained for input %d: %v %v", i, outputs, err)
		}
		got, err := os.ReadFile(filepath.Join(a.ssd, other.ID, "iso.bin"))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("different output for code variant %d: %v", i, err)
		}
	}

}

func TestSelfShareKeepsOriginalRefusalWithoutCompleteProof(t *testing.T) {
	const goodListing = `{"count":1,"has_more":false,"items":[{"fs_id":"9007199254740997","name":"iso.bin","size":12,"is_dir":false}]}`
	const goodOwner = `[{"fs_id":9007199254740997,"server_filename":"iso.bin","path":"` + selfShareTestRoot + `/iso.bin","size":12,"isdir":false}]`
	const goodMeta = `{"errno":0,"list":[{"fs_id":9007199254740997,"filename":"iso.bin","path":"` + selfShareTestRoot + `/iso.bin","size":12,"isdir":0}]}`
	for _, tt := range []struct {
		name, code, listing, meta, owner string
		ownerCalled                      bool
	}{
		{"root preflight refusal", "20013", goodListing, goodMeta, goodOwner, false},
		{"external wrong code", "13003", goodListing, goodMeta, goodOwner, false},
		{"withdrawn listing returned with an entry", "13045", strings.Replace(goodListing, `{`, `{"errno":13004,`, 1), goodMeta, goodOwner, false},
		{"invalid listing", "13045", "{}", goodMeta, goodOwner, false},
		{"missing continuation flag", "13045", strings.Replace(goodListing, `"has_more":false,`, "", 1), goodMeta, goodOwner, false},
		{"more files", "13045", strings.Replace(goodListing, `"has_more":false`, `"has_more":true`, 1), goodMeta, goodOwner, false},
		{"directory", "13045", strings.Replace(goodListing, `"is_dir":false`, `"is_dir":true`, 1), goodMeta, goodOwner, false},
		{"missing name", "13045", strings.Replace(goodListing, `"name":"iso.bin",`, "", 1), goodMeta, goodOwner, false},
		{"different name", "13045", strings.Replace(goodListing, "iso.bin", "other.bin", 1), goodMeta, goodOwner, false},
		{"different bytes", "13045", strings.Replace(goodListing, `"size":12`, `"size":13`, 1), goodMeta, goodOwner, false},
		{"inbox directory even if reported as a regular file", "13045", strings.Replace(goodListing, "iso.bin", "inbox", 1), strings.ReplaceAll(strings.Replace(goodMeta, `"filename":"iso.bin"`, `"filename":"inbox"`, 1), "/iso.bin", "/inbox"), goodOwner, false},
		{"direct inbox copy", "13045", goodListing, strings.Replace(goodMeta, selfShareTestRoot, cliInbox, 1), goodOwner, false},
		{"another user's nested copy", "13045", goodListing, strings.Replace(goodMeta, selfShareTestRoot, cliInbox+"/other-attempt/nested", 1), goodOwner, false},
		{"outside original root", "13045", goodListing, strings.Replace(goodMeta, selfShareTestRoot, selfShareTestRoot+"-other", 1), goodOwner, false},
		{"traversal in official path", "13045", goodListing, strings.Replace(goodMeta, selfShareTestRoot+"/", selfShareTestRoot+"/../", 1), goodOwner, false},
		{"official permission", "13045", goodListing, `{"errno":-6}`, goodOwner, false},
		{"no exact ID in owner view", "13045", goodListing, goodMeta, strings.Replace(goodOwner, selfShareTestID, "9007199254740996", 1), true},
		{"no exact path in owner view", "13045", goodListing, goodMeta, strings.Replace(goodOwner, selfShareTestRoot, selfShareTestRoot+"/different", 1), true},
		{"different MD5", "13045", strings.Replace(goodListing, `"name":`, `"md5":"00000000000000000000000000000000","name":`, 1), goodMeta, strings.Replace(goodOwner, `"size":`, `"md5":"11111111111111111111111111111111","size":`, 1), true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("dlink") != "0" {
					t.Error("requested a link with incomplete proof")
				}
				_, _ = w.Write([]byte(tt.meta))
			}))
			defer srv.Close()
			a := newSelfShareTestAdapter(t, srv)
			transfer, listing, owner := 0, 0, 0
			a.execute = func(_ context.Context, _ time.Duration, _ []string, args ...string) (json.RawMessage, error) {
				switch {
				case args[0] == "transfer" && args[1] == "list":
					listing++
					if args[len(args)-1] != "https://pan.baidu.com/s/test" || len(args) != 7 {
						t.Fatal("embedded password must be dropped for the owner listing", args)
					}
					return json.RawMessage(tt.listing), nil
				case args[0] == "transfer":
					transfer++
					return nil, selfShareTransferError(tt.code)
				case args[0] == "rm" && tt.code == "13045":
					if args[2] != cliInbox+"/"+selfShareAttempt {
						t.Fatalf("cleanup escaped attempt inbox: %v", args)
					}
					return json.RawMessage(`{}`), nil
				case args[0] == "ls":
					owner++
					return json.RawMessage(tt.owner), nil
				default:
					t.Fatal("unexpected CLI operation", args[0])
					return nil, nil
				}
			}
			ctx := context.Background()
			at := downloaders.Attempt{ID: selfShareAttempt, Folder: selfShareAttempt, Source: downloaders.Source{Kind: "baidu_share", URL: "https://pan.baidu.com/s/test?pwd=inline"}, ReserveBytes: func(context.Context, int64) error {
				t.Fatal("unverified original reached reservation")
				return nil
			}}
			for range 2 {
				err := a.downloadShare(ctx, at, &cliJob{})
				var p *httpapi.Problem
				if !errors.As(err, &p) || nativeNumber(p.Code) != tt.code || nativeNumber(p.Errno) != tt.code || p.HTTPStatus != 403 || p.RawMessage != "baidupan: API error errno="+tt.code+": prohibit transfer self share link" {
					t.Fatalf("refusal changed: %+v", p)
				}
			}
			if transfer != 1 || (listing == 1) != (tt.code == "13045") || (owner == 1) != tt.ownerCalled {
				t.Fatalf("unexpected operations transfer=%d listing=%d owner=%d", transfer, listing, owner)
			}
			if err := a.CleanupAttempt(ctx, selfShareAttempt); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestSelfShareRootRejectsDirectIDAndPath(t *testing.T) {
	cloud := selfShareTestRoot + "/iso.bin"
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Query().Get("dlink") != "0" || r.URL.Query().Get("method") != "filemetas" {
			t.Error("direct access requested a link or listed the original directory")
		}
		fmt.Fprintf(w, `{"errno":0,"list":[{"fs_id":%s,"path":%q,"size":12,"isdir":0}]}`, selfShareTestID, cloud)
	}))
	defer srv.Close()
	a := newSelfShareTestAdapter(t, srv)
	for _, s := range []downloaders.Source{{Kind: "baidu_path", Path: cloud}, {Kind: "baidu_file_id", FileID: selfShareTestID}} {
		_, err := a.official.api.metadata(context.Background(), s, selfShareAttempt, true)
		var problem *httpapi.Problem
		if !errors.As(err, &problem) || problem.Status != 403 {
			t.Fatalf("direct original access accepted: %v", err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("unexpected requests: %d", calls.Load())
	}
}
