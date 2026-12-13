package baidu

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

type originalEntry struct {
	ID           json.RawMessage `json:"fs_id"`
	StringID     string          `json:"fsid"`
	Path         string          `json:"path"`
	Name         string          `json:"name"`
	ServerName   string          `json:"server_filename"`
	Size         *int64          `json:"size"`
	Dir          json.RawMessage `json:"isdir"`
	AlternateDir json.RawMessage `json:"is_dir"`
	MD5          string          `json:"md5"`
}

func (e originalEntry) regular() bool {
	return (len(e.Dir) != 0 || len(e.AlternateDir) != 0) && regularMarker(e.Dir) && regularMarker(e.AlternateDir)
}

func regularMarker(value json.RawMessage) bool {
	return len(value) == 0 || string(value) == "false" || string(value) == "0"
}

func (e originalEntry) fileID() string {
	id := nativeNumber(e.ID)
	if len(e.ID) == 0 && e.StringID != "" {
		id = e.StringID
	}
	if n, err := strconv.ParseUint(id, 10, 64); err != nil || n == 0 || strconv.FormatUint(n, 10) != id || (e.StringID != "" && e.StringID != id) {
		return ""
	}
	return id
}

func (e originalEntry) agreesWith(f file) bool {
	return e.regular() && e.Size != nil && *e.Size == f.Size && e.fileID() == fileID(f) &&
		matchesOriginalName(path.Base(f.Path), e.Name, e.ServerName)
}

func matchesOriginalName(expected, name, other string) bool {
	return (name != "" || other != "") && (name == "" || name == expected) && (other == "" || other == expected)
}

func (a *CLIAdapter) prepareSelfShare(ctx context.Context, attempt downloaders.Attempt, j *cliJob, folder *os.Root, m *cliManifest) error {
	j.state.Store(new("waiting_transfer"))
	if err := a.validateSelfShare(ctx, attempt, m); err != nil {
		if ctx.Err() == nil {
			m.Failure = m.SelfShareRefusal
			_ = saveCLIManifest(folder, *m)
		}
		return err
	}
	return saveCLIManifest(folder, *m)
}

func (a *CLIAdapter) validateSelfShare(ctx context.Context, attempt downloaders.Attempt, m *cliManifest) error {
	original, outcome := a.verifySelfShare(ctx, attempt.Source)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if outcome == "verified" && len(m.Files) != 0 {
		// A restarted attempt may resume only the original it already verified.
		if len(m.Files) != 1 || m.Files[0].Path != original.Path || m.Files[0].StringID != original.StringID ||
			m.Files[0].Size != original.Size || !strings.EqualFold(m.Files[0].MD5, original.MD5) {
			outcome = "original_changed"
		}
	}
	logBaiduStage(attempt, "self_share", map[string]any{"outcome": outcome, "code": m.SelfShareRefusal.Code})
	if outcome != "verified" {
		return m.SelfShareRefusal
	}
	m.Files = []cliFile{original}
	return nil
}

var selfSharePath = regexp.MustCompile(`^/s/[A-Za-z0-9_-]+/?$`)
var legacyShareID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// The managed directory and the valid share link grant access here. Submit
// only Baidu's share identity to the owner listing, independently of any code.
func normalizedSelfShare(raw string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Port() != "" || (u.Scheme != "http" && u.Scheme != "https") || u.RawPath != "" {
		return "", false
	}
	if !strings.EqualFold(u.Hostname(), "pan.baidu.com") && !strings.EqualFold(u.Hostname(), "yun.baidu.com") {
		return "", false
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return "", false
	}
	if query.Has("shareid") || query.Has("uk") {
		return "", false
	}
	switch {
	case selfSharePath.MatchString(u.Path) && !query.Has("surl"):
		return "https://pan.baidu.com" + strings.TrimSuffix(u.Path, "/"), true
	case u.Path == "/share/init" && len(query["surl"]) == 1 && legacyShareID.MatchString(query.Get("surl")):
		return "https://pan.baidu.com/share/init?" + url.Values{"surl": {query.Get("surl")}}.Encode(), true
	default:
		return "", false
	}
}

func (a *CLIAdapter) verifySelfShare(ctx context.Context, source downloaders.Source) (cliFile, string) {
	if a.official == nil || a.official.api.selfShareRoot == "" {
		return cliFile{}, "disabled"
	}
	c := a.official.api
	link, ok := normalizedSelfShare(source.URL)
	if !ok {
		return cliFile{}, "invalid_share_url"
	}
	data, err := a.execute(ctx, 45*time.Second, []string{link}, "transfer", "list", "--page", "1", "--page-size", "2", link)
	var page struct {
		Errno  json.RawMessage `json:"errno"`
		Status string          `json:"status"`
		Count  *int            `json:"count"`
		More   *bool           `json:"has_more"`
		Items  []originalEntry `json:"items"`
		Files  []originalEntry `json:"files"`
		List   []originalEntry `json:"list"`
	}
	if err != nil || json.Unmarshal(data, &page) != nil || page.Count == nil || *page.Count != 1 || page.More == nil || *page.More || !noCLIError(page.Errno) ||
		(page.Status != "" && page.Status != "success" && page.Status != "completed") {
		return cliFile{}, "share_listing"
	}
	var entries []originalEntry
	for _, rows := range [][]originalEntry{page.Items, page.Files, page.List} {
		if rows != nil {
			if entries != nil {
				return cliFile{}, "share_listing"
			}
			entries = rows
		}
	}
	if len(entries) != 1 || !entries[0].regular() || entries[0].fileID() == "" || entries[0].Size == nil || *entries[0].Size < 0 {
		return cliFile{}, "share_entry"
	}
	entry := entries[0]
	f, err := c.fileMetadata(ctx, entry.fileID(), "", false, false)
	if err != nil || !f.hasSize || f.IsDir == nil || !c.protectedOriginal(f.Path) ||
		!matchesOriginalName(path.Base(f.Path), f.Name, f.Filename) || !entry.agreesWith(f) {
		return cliFile{}, "official_metadata"
	}
	if _, err := localCLIPath(path.Dir(f.Path), f.Path); err != nil {
		return cliFile{}, "official_path"
	}
	owner, ok := a.originalInOwnerDirectory(ctx, f)
	if !ok {
		return cliFile{}, "owner_metadata"
	}
	var checksum string
	for _, md5 := range []string{f.MD5, entry.MD5, owner.MD5} {
		if isMD5(md5) {
			if checksum != "" && !strings.EqualFold(checksum, md5) {
				return cliFile{}, "checksum_mismatch"
			}
			checksum = strings.ToLower(md5)
		}
	}
	return cliFile{Path: f.Path, StringID: fileID(f), Size: f.Size, MD5: checksum}, "verified"
}

func (a *CLIAdapter) originalInOwnerDirectory(ctx context.Context, f file) (originalEntry, bool) {
	const limit = 1000
	for offset := 0; offset < 10000; offset += limit {
		data, err := a.execute(ctx, 45*time.Second, nil, "ls", path.Dir(f.Path), "--limit", strconv.Itoa(limit), "--start", strconv.Itoa(offset))
		if err != nil {
			return originalEntry{}, false
		}
		var rows []originalEntry
		if json.Unmarshal(data, &rows) != nil {
			var wrapped struct {
				Files []originalEntry `json:"files"`
			}
			if json.Unmarshal(data, &wrapped) != nil {
				return originalEntry{}, false
			}
			rows = wrapped.Files
		}
		var found originalEntry
		for _, row := range rows {
			if row.Path != f.Path {
				continue
			}
			if found.Path != "" || !row.agreesWith(f) {
				return originalEntry{}, false
			}
			found = row
		}
		if found.Path != "" || len(rows) < limit {
			return found, found.Path != ""
		}
	}
	return originalEntry{}, false
}
