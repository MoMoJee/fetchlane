package baidu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const sharePageSize = 100
const shareFileLimit = 10000

type shareChild struct {
	ID       string
	Relative string
	Size     int64
	MD5      string
}

type shareTransfer struct {
	Expected      []shareChild
	LogicalParent string `json:"logical_parent,omitempty"`
	// Only one destination batch can have been submitted without confirmation.
	Pending  []shareChild
	Terminal bool
	Retried  bool
	Native   cliState
	Problem  *httpapi.Problem `json:"native_error,omitempty"`
}

func shareArgs(source downloaders.Source, args ...string) []string {
	if source.ExtractionCode != "" {
		args = append(args, "--pwd="+source.ExtractionCode)
	}
	return append(args, source.URL)
}

func (a *CLIAdapter) shareInventory(ctx context.Context, source downloaders.Source) ([]shareChild, error) {
	type directory struct{ upstream, relative string }
	dirs := []directory{{}}
	var expected []shareChild
	paths, ids := map[string]bool{}, map[string]bool{}
	sensitive := []string{source.URL, source.ExtractionCode}
	for index := 0; index < len(dirs); index++ {
		dir := dirs[index]
		for pageNumber := 1; ; pageNumber++ {
			args := []string{"transfer", "list", "--page", fmt.Sprint(pageNumber), "--page-size", fmt.Sprint(sharePageSize)}
			if dir.upstream != "" {
				args = append(args, "--source-dir="+dir.upstream)
			}
			result, err := a.execute(ctx, 45*time.Second, sensitive, shareArgs(source, args...)...)
			if err != nil {
				return nil, err
			}
			var page struct {
				Count *int            `json:"count"`
				More  *bool           `json:"has_more"`
				Items []originalEntry `json:"items"`
			}
			if json.Unmarshal(result, &page) != nil || page.Count == nil || *page.Count != len(page.Items) || page.More == nil || len(page.Items) > sharePageSize || *page.More && len(page.Items) == 0 {
				return nil, rangeProblem("baidu_share_inventory", "Baidu returned an incomplete share inventory page")
			}
			for _, item := range page.Items {
				name := path.Base(item.Path)
				id := item.fileID()
				relative := path.Join(dir.relative, name)
				if id == "" || ids[id] || paths[relative] || !strings.HasPrefix(item.Path, "/") || path.Clean(item.Path) != item.Path ||
					(dir.upstream != "" && path.Dir(item.Path) != dir.upstream) ||
					(item.Name != "" || item.ServerName != "") && !matchesOriginalName(name, item.Name, item.ServerName) {
					return nil, rangeProblem("baidu_share_inventory", "Baidu returned an inconsistent share entry")
				}
				if _, err := localCLIPath("/inventory", "/inventory/"+relative); err != nil {
					return nil, err
				}
				ids[id], paths[relative] = true, true
				switch {
				case item.regular() && item.Size != nil && *item.Size >= 0:
					expected = append(expected, shareChild{id, relative, *item.Size, item.MD5})
				case directoryMarker(item.Dir, item.AlternateDir):
					dirs = append(dirs, directory{item.Path, relative})
				default:
					return nil, rangeProblem("baidu_share_inventory", "Baidu returned an unsupported share entry")
				}
				if len(ids) > shareFileLimit {
					return nil, httpapi.NewProblem(422, "baidu_file_count", "Baidu share exceeds the task file count limit")
				}
			}
			if !*page.More {
				break
			}
		}
	}
	if len(expected) == 0 {
		return nil, rangeProblem("baidu_empty_transfer", "Baidu share contains no files")
	}
	slices.SortFunc(expected, func(a, b shareChild) int { return strings.Compare(a.Relative, b.Relative) })
	return expected, nil
}

func directoryMarker(markers ...json.RawMessage) bool {
	present := false
	for _, mark := range markers {
		switch string(mark) {
		case "true", "1":
			present = true
		case "":
		default:
			return false
		}
	}
	return present
}

// A selection with one logical parent can land directly in the attempt
// directory. Keep the mapping in the receipt so restarts read the same layout.
func commonShareParent(files []shareChild) string {
	if len(files) == 0 {
		return ""
	}
	parent := path.Dir(files[0].Relative)
	if parent == "." {
		return ""
	}
	for _, f := range files[1:] {
		if path.Dir(f.Relative) != parent {
			return ""
		}
	}
	return parent
}

func (x shareTransfer) landedPath(root, relative string) string {
	if x.LogicalParent != "" {
		relative = path.Base(relative)
	}
	return path.Join(root, relative)
}

func (x shareTransfer) localPath(root, cloudPath string) (string, error) {
	if x.LogicalParent == "" {
		return localCLIPath(root, cloudPath)
	}
	if commonShareParent(x.Expected) != x.LogicalParent || path.Dir(cloudPath) != root {
		return "", rangeProblem("baidu_transfer_identity", "Baidu transfer parent mapping does not match the share")
	}
	return localCLIPath(root, path.Join(root, x.LogicalParent, path.Base(cloudPath)))
}

func (x shareTransfer) missingFiles(landed []cliFile, root string) ([]shareChild, error) {
	if x.LogicalParent != "" && commonShareParent(x.Expected) != x.LogicalParent {
		return nil, rangeProblem("baidu_transfer_identity", "Baidu transfer parent mapping does not match the share")
	}
	byPath := make(map[string]shareChild, len(x.Expected))
	for _, f := range x.Expected {
		byPath[x.landedPath(root, f.Relative)] = f
	}
	for _, got := range landed {
		want, ok := byPath[got.Path]
		if !ok || want.Size != got.Size || isMD5(want.MD5) && isMD5(got.MD5) && !strings.EqualFold(want.MD5, got.MD5) {
			return nil, rangeProblem("baidu_transfer_identity", "Baidu transferred an unexpected path, size or checksum")
		}
		delete(byPath, got.Path)
	}
	missing := make([]shareChild, 0, len(byPath))
	for _, f := range x.Expected {
		if _, ok := byPath[x.landedPath(root, f.Relative)]; ok {
			missing = append(missing, f)
		}
	}
	return missing, nil
}

func (a *CLIAdapter) prepareSelectedShare(ctx context.Context, attempt downloaders.Attempt, j *cliJob, folder *os.Root, m *cliManifest, remote string) error {
	started := time.Now()
	source := attempt.Source
	secrets := []string{source.URL, source.ExtractionCode}
	prepared := false
	haveSnapshot := m.Selection == nil && !m.TransferStarted
	var landed []cliFile
	if m.Selection == nil || len(m.Selection.Expected) == 0 {
		m.Selection = &shareTransfer{}
		if err := saveCLIManifest(folder, *m); err != nil {
			return err
		}
		// Preparation mutates only this task's directory and can overlap the
		// read-only share inventory. Always join it before adapter cleanup.
		prepare, stop := context.WithCancel(ctx)
		dirReady := make(chan error, 1)
		go func() { dirReady <- a.makeTransferDirectory(prepare, remote) }()
		files, err := a.shareInventory(ctx, source)
		if err != nil {
			stop()
		}
		dirErr := <-dirReady
		stop()
		if err != nil {
			return err
		}
		if dirErr != nil {
			return dirErr
		}
		prepared = true
		m.Selection = &shareTransfer{Expected: files, LogicalParent: commonShareParent(files)}
		if err := saveCLIManifest(folder, *m); err != nil {
			return err
		}
		logBaiduStage(attempt, "share_inventory", map[string]any{"files": len(files), "direct_parent": m.Selection.LogicalParent != "", "duration_ms": time.Since(started).Milliseconds()})
	}
	x := m.Selection
	for {
		if len(x.Pending) == 0 {
			if !m.TransferStarted && !prepared {
				// The exact attempt-owned directory may not exist yet.
				if err := a.makeTransferDirectory(ctx, remote); err != nil {
					return err
				}
			}
			if !haveSnapshot {
				var err error
				landed, err = a.listFiles(ctx, remote)
				if err != nil {
					return err
				}
			}
			missing, err := x.missingFiles(landed, remote)
			if err != nil {
				return err
			}
			if len(missing) == 0 {
				m.Files, m.TransferDone = landed, true
				logBaiduStage(attempt, "selected_transfer_confirmed", map[string]any{"files": len(landed), "duration_ms": time.Since(started).Milliseconds()})
				return saveCLIManifest(folder, *m)
			}
			parent := path.Dir(missing[0].Relative)
			x.Pending = nil
			for _, item := range missing {
				if path.Dir(item.Relative) == parent && len(x.Pending) < sharePageSize {
					x.Pending = append(x.Pending, item)
				}
			}
			x.Retried = false
			if err := a.submitShareBatch(ctx, source, secrets, j, folder, m, remote); err != nil {
				return err
			}
		}
		j.state.Store(new("waiting_transfer"))
		missing, snapshot, err := a.confirmShareBatch(ctx, m, remote, secrets)
		if err != nil {
			return err
		}
		if len(missing) != 0 {
			if x.Retried {
				return rangeProblem("baidu_transfer_missing", "Baidu did not produce all selected files")
			}
			x.Pending, x.Retried = missing, true
			if err := a.submitShareBatch(ctx, source, secrets, j, folder, m, remote); err != nil {
				return err
			}
			continue
		}
		landed, haveSnapshot = snapshot, true
		x.Pending, x.Native, x.Terminal, x.Problem = nil, cliState{}, false, nil
		if err := saveCLIManifest(folder, *m); err != nil {
			return err
		}
	}
}

func (a *CLIAdapter) makeTransferDirectory(ctx context.Context, remote string) error {
	for retry := 0; ; retry++ {
		_, err := a.execute(ctx, 45*time.Second, nil, "mkdir", remote)
		var native *httpapi.Problem
		if !errors.As(err, &native) {
			return err
		}
		switch nativeNumber(native.Errno) {
		case "-8":
			// An earlier preparation can survive a restart. The subsequent
			// directory listing still has to prove the expected contents.
			return nil
		case "20013":
			if a.confirmTransferDirectory(ctx, remote) {
				return nil
			}
			if retry == 2 {
				return err
			}
			if canceled := waitUntil(ctx, time.Now().Add(time.Duration(1<<retry)*time.Second)); canceled != nil {
				return canceled
			}
		default:
			return err
		}
	}
}

// A failed CLI preflight can be followed by a read-only, directory-scoped
// OAuth check. Only an exact directory match can skip an idempotent mkdir.
func (a *CLIAdapter) confirmTransferDirectory(ctx context.Context, remote string) bool {
	if a.official == nil {
		return false
	}
	api := a.official.api
	parent := path.Dir(remote)
	if !api.inRoot(remote) || !api.inTransferInbox(parent) {
		return false
	}
	check, stop := context.WithTimeout(ctx, 3*time.Second)
	defer stop()
	const limit = 1000
	for offset := 0; offset < 10000; offset += limit {
		page, err := api.listTransferPage(check, parent, offset, limit)
		if err != nil {
			return false
		}
		for _, entry := range page {
			if entry.Dir && entry.Path == remote {
				return true
			}
		}
		if len(page) < limit {
			break
		}
	}
	return false
}

func (a *CLIAdapter) submitShareBatch(ctx context.Context, source downloaders.Source, secrets []string, j *cliJob, folder *os.Root, m *cliManifest, remote string) error {
	x := m.Selection
	dir := path.Dir(x.landedPath(remote, x.Pending[0].Relative))
	if dir != remote {
		parent := remote
		for _, component := range strings.Split(path.Dir(x.Pending[0].Relative), "/") {
			parent = path.Join(parent, component)
			if err := a.makeTransferDirectory(ctx, parent); err != nil {
				return err
			}
		}
	}
	m.TransferStarted = true
	x.Native, x.Terminal, x.Problem = cliState{}, false, nil
	if err := saveCLIManifest(folder, *m); err != nil {
		return err
	}
	ids := make([]string, 0, len(x.Pending))
	for _, item := range x.Pending {
		ids = append(ids, item.ID)
	}
	j.state.Store(new("transferring"))
	args := []string{"transfer", "select", "--fsid", strings.Join(ids, ","), "--dir", dir}
	result, err := a.execute(ctx, 10*time.Minute, secrets, shareArgs(source, args...)...)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var native *httpapi.Problem
		if errors.As(err, &native) {
			if nativeNumber(native.Errno) == "13045" {
				return err
			}
			x.Problem = native
			return saveCLIManifest(folder, *m)
		}
		// Check the destination even if the CLI timed out or its response
		// could not be decoded. The durable fence prevents duplicate submits.
		landed, listErr := a.listFiles(ctx, remote)
		missing, checkErr := x.missingFiles(landed, remote)
		if listErr == nil && checkErr == nil && len(missing) == 0 {
			return nil
		}
		return err
	}
	if err := json.Unmarshal(result, &x.Native); err != nil {
		return err
	}
	switch x.Native.Status {
	case "ok", "succeeded", "completed":
		x.Terminal = true
	case "submitted", "pending", "":
	default:
		return cliProblem(nil, nil, x.Native.HTTPStatus, x.Native, x.Native.Message, secrets)
	}
	return saveCLIManifest(folder, *m)
}

func (a *CLIAdapter) confirmShareBatch(ctx context.Context, m *cliManifest, remote string, secrets []string) ([]shareChild, []cliFile, error) {
	x := m.Selection
	run, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	preferOAuth := x.Problem != nil && nativeNumber(x.Problem.Errno) == "20013"
	delay := 300 * time.Millisecond
	if preferOAuth {
		delay = time.Second
	}
	for {
		landed, err := a.listCloudFiles(run, remote, preferOAuth)
		if err != nil && run.Err() == nil {
			if x.Problem != nil {
				return nil, nil, x.Problem
			}
			return nil, nil, err
		}
		if err == nil {
			missing, err := x.missingFiles(landed, remote)
			if err != nil {
				return nil, nil, err
			}
			pending := make(map[string]bool, len(x.Pending))
			for _, item := range x.Pending {
				pending[item.Relative] = true
			}
			missing = slices.DeleteFunc(missing, func(item shareChild) bool { return !pending[item.Relative] })
			if len(missing) == 0 || x.Terminal {
				return missing, landed, nil
			}
			if x.Problem != nil && nativeNumber(x.Problem.Errno) != "20013" {
				return nil, nil, x.Problem
			}
		}
		if err := waitUntil(run, time.Now().Add(delay)); err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			if x.Problem != nil {
				return nil, nil, x.Problem
			}
			if x.Native.Status != "" {
				return nil, nil, cliProblem(nil, nil, x.Native.HTTPStatus, x.Native, strings.TrimSpace(x.Native.Message+" task_id="+string(x.Native.TaskID)), secrets)
			}
			return nil, nil, rangeProblem("baidu_transfer_unconfirmed", "Baidu selected transfer was not confirmed; it was not submitted again")
		}
	}
}
