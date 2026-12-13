package baidu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const openAPI = "https://pan.baidu.com/rest/2.0/xpan"

type Client struct {
	token, tokenFile, root, agent, base, transferRoot string
	selfShareRoot                                     string
	links                                             *linkPacer
	http                                              *http.Client
	share                                             ShareProvider
}

type ShareProvider interface {
	Transfer(context.Context, downloaders.Source, string) (string, error)
}

func NewClient(token, root, agent string, share ShareProvider) (*Client, error) {
	if token == "" || !strings.HasPrefix(root, "/apps/") || path.Clean(root) != root || root == "/apps" || !strings.Contains(agent, "pan.baidu.com") {
		return nil, errors.New("Baidu requires directory authorization, an application root and a valid User-Agent")
	}
	return &Client{token: token, root: root, agent: agent, base: openAPI, share: share, links: newLinkPacer(time.Second), http: &http.Client{Transport: http.DefaultTransport, Timeout: 0, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > 4 || !baiduHTTPS(req.URL) {
			return http.ErrUseLastResponse
		}
		return nil
	}}}, nil
}

func baiduHTTPS(u *url.URL) bool {
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return officialDownloadHost(h) || strings.HasSuffix(h, ".baidupcs.com") || strings.HasSuffix(h, ".baidubce.com")
}

func officialDownloadHost(host string) bool {
	return strings.EqualFold(host, "pan.baidu.com") || strings.EqualFold(host, "d.pcs.baidu.com")
}

type file struct {
	ID       json.RawMessage `json:"fs_id"`
	Path     string          `json:"path"`
	Name     string          `json:"server_filename"`
	Filename string          `json:"filename"`
	Size     int64           `json:"size"`
	MD5      string          `json:"md5"`
	IsDir    *int            `json:"isdir"`
	hasSize  bool
	Link     string `json:"dlink"`
}

func (c *Client) inbox() string {
	if c.transferRoot != "" {
		return c.transferRoot
	}
	if c.root == cliInbox {
		return c.root
	}
	return path.Join(c.root, "inbox")
}

func (c *Client) inRoot(p string) bool { return path.Clean(p) == p && strings.HasPrefix(p, c.root+"/") }

// ProtectSelfShareRoot configures the original-file directory before the client is used.
func (c *Client) ProtectSelfShareRoot(root string) { c.selfShareRoot = root }

func (c *Client) inTransferInbox(p string) bool {
	inbox := c.inbox()
	return p == inbox || strings.HasPrefix(p, inbox+"/")
}

func (c *Client) protectedOriginal(p string) bool {
	return c.selfShareRoot != "" && strings.HasPrefix(p, c.selfShareRoot+"/") && !c.inTransferInbox(p)
}

func (c *Client) metadata(ctx context.Context, source downloaders.Source, attempt string, withLink bool) (file, error) {
	var id string
	switch source.Kind {
	case "baidu_share":
		if c.share == nil {
			return file{}, httpapi.NewProblem(422, "baidu_share_unavailable", "An authorized Baidu share provider has not been enabled")
		}
		dir := path.Join(c.inbox(), attempt)
		p, err := c.share.Transfer(ctx, source, dir)
		if err != nil {
			return file{}, err
		}
		if !strings.HasPrefix(p, dir+"/") || !c.inRoot(p) {
			return file{}, httpapi.NewProblem(502, "baidu_transfer_boundary", "The transferred file is outside its attempt directory")
		}
		source.Path = p
		fallthrough
	case "baidu_path":
		if !c.inRoot(source.Path) || c.protectedOriginal(source.Path) || c.inTransferInbox(source.Path) && source.Kind != "baidu_share" {
			return file{}, httpapi.NewProblem(403, "baidu_path_scope", "Baidu path is outside the permitted source directory")
		}
		found, err := c.pathID(ctx, source.Path)
		if err != nil {
			return file{}, err
		}
		id = found
	case "baidu_file_id":
		id = source.FileID
	}
	if c.selfShareRoot == "" {
		return c.fileMetadata(ctx, id, source.Path, source.Kind == "baidu_share", withLink)
	}
	f, err := c.fileMetadata(ctx, id, source.Path, source.Kind == "baidu_share", false)
	if err != nil {
		return file{}, err
	}
	if c.protectedOriginal(f.Path) {
		return file{}, httpapi.NewProblem(403, "baidu_file_scope", "Baidu file is outside the authorized source scope")
	}
	if withLink {
		return c.fileMetadata(ctx, id, f.Path, source.Kind == "baidu_share", true)
	}
	return f, nil
}

func (c *Client) listTransferPage(ctx context.Context, parent string, offset, limit int) ([]cliFile, error) {
	var data struct {
		List []file `json:"list"`
	}
	err := c.call(ctx, "/file", url.Values{"method": {"list"}, "dir": {parent}, "start": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}}, &data)
	if err != nil {
		return nil, err
	}
	results := make([]cliFile, 0, len(data.List))
	for _, entry := range data.List {
		if entry.IsDir == nil || (*entry.IsDir != 0 && *entry.IsDir != 1) {
			return nil, rangeProblem("baidu_list_response", "Baidu returned an invalid file type")
		}
		results = append(results, cliFile{Path: entry.Path, ID: entry.ID, Size: entry.Size, MD5: entry.MD5, Dir: *entry.IsDir == 1})
	}
	return results, nil
}

func (c *Client) pathID(ctx context.Context, name string) (string, error) {
	if !c.inRoot(name) {
		return "", rangeProblem("baidu_file_scope", "Baidu path is outside the authorized directory")
	}
	var id string
	for start := 0; start < 100000; start += 1000 {
		var out struct {
			List []file `json:"list"`
		}
		err := c.call(ctx, "/file", url.Values{"method": {"list"}, "dir": {path.Dir(name)}, "start": {strconv.Itoa(start)}, "limit": {"1000"}}, &out)
		if err != nil {
			return "", err
		}
		for _, f := range out.List {
			if f.Path == name && (f.IsDir == nil || *f.IsDir == 0) {
				id = strings.Trim(string(f.ID), `"`)
				break
			}
		}
		if id != "" || len(out.List) < 1000 {
			break
		}
	}
	return id, nil
}

func (c *Client) fileMetadata(ctx context.Context, id, expectedPath string, ownShare, link bool) (file, error) {
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return file{}, httpapi.NewProblem(404, "baidu_file_not_found", "Baidu file not found in the authorized directory")
	}
	files, err := c.filesMetadata(ctx, []string{id}, link)
	if err != nil {
		return file{}, err
	}
	if len(files) != 1 {
		return file{}, httpapi.NewProblem(404, "baidu_file_not_found", "Baidu did not return the requested file")
	}
	f := files[0]
	if fileID(f) != id || (f.IsDir != nil && *f.IsDir != 0) || !c.inRoot(f.Path) || (expectedPath != "" && f.Path != expectedPath) || (!ownShare && c.inTransferInbox(f.Path)) {
		return file{}, httpapi.NewProblem(403, "baidu_file_scope", "Baidu file is outside the authorized source scope")
	}
	return f, nil
}

func (c *Client) filesMetadata(ctx context.Context, ids []string, link bool) ([]file, error) {
	for _, id := range ids {
		n, err := strconv.ParseUint(id, 10, 64)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != id {
			return nil, rangeProblem("baidu_file_id", "Baidu returned an invalid file ID")
		}
	}
	params := url.Values{"method": {"filemetas"}, "fsids": {"[" + strings.Join(ids, ",") + "]"}, "dlink": {"0"}}
	if link {
		params.Set("dlink", "1")
		if err := c.links.wait(ctx); err != nil {
			return nil, err
		}
	}
	var out struct {
		List []struct {
			file
			Bytes *int64 `json:"size"`
		} `json:"list"`
	}
	if err := c.call(ctx, "/multimedia", params, &out); err != nil {
		return nil, err
	}
	files := make([]file, 0, len(out.List))
	for _, entry := range out.List {
		f := entry.file
		if entry.Bytes != nil {
			f.Size, f.hasSize = *entry.Bytes, true
		}
		files = append(files, f)
	}
	return files, nil
}

func fileID(f file) string { return strings.Trim(string(f.ID), `"`) }

func (c *Client) call(ctx context.Context, endpoint string, q url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	token, err := c.credential()
	if err != nil {
		return err
	}
	q.Set("access_token", token)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+endpoint+"?"+q.Encode(), nil)
	if err != nil {
		return httpapi.NewProblem(502, "baidu_request", "Could not create Baidu request")
	}
	req.Header.Set("User-Agent", c.agent)
	res, err := c.http.Do(req)
	if err != nil {
		return httpapi.NewProblem(502, "baidu_transport", "Baidu did not return a response")
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if err != nil {
		return err
	}
	if err := c.problem(res.StatusCode, raw, token); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return httpapi.NewProblem(502, "baidu_response", "Unexpected Baidu response")
	}
	return nil
}

func (c *Client) problem(status int, raw []byte, secrets ...string) error {
	var body struct {
		Errno        json.RawMessage `json:"errno"`
		HitCode      json.RawMessage `json:"hitcode"`
		RequestID    json.RawMessage `json:"request_id"`
		RequestIDAlt json.RawMessage `json:"requestid"`
		Message      string          `json:"errmsg"`
		Error        string          `json:"error_msg"`
		OAuthCode    string          `json:"error"`
		OAuthMessage string          `json:"error_description"`
	}
	_ = json.Unmarshal(raw, &body)
	errno := len(body.Errno) > 0 && !bytes.Equal(body.Errno, []byte("null")) && !bytes.Equal(body.Errno, []byte("0")) && !bytes.Equal(body.Errno, []byte(`"0"`))
	if status >= 200 && status < 300 && !errno && body.OAuthCode == "" {
		return nil
	}
	var code any = status
	var native any
	if errno {
		native = body.Errno
		code = native
	} else if body.OAuthCode != "" {
		code = body.OAuthCode
	}
	text := body.Message
	if text == "" {
		text = body.Error
	}
	if text == "" {
		text = body.OAuthMessage
	}
	if text == "" {
		text = http.StatusText(status)
	}
	secrets = append(secrets, c.token)
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
			text = strings.ReplaceAll(text, url.QueryEscape(secret), "[redacted]")
		}
	}
	text = signedURLPattern.ReplaceAllString(text, "[redacted URL]")
	if len(body.RequestID) == 0 {
		body.RequestID = body.RequestIDAlt
	}
	return &httpapi.Problem{Status: 502, Code: code, Errno: native, Source: "baidu", HTTPStatus: status, RawMessage: text, UpstreamRequestID: body.RequestID, HitCode: body.HitCode}
}

func (c *Client) stream(ctx context.Context, f file, offset int64, priority int) (io.ReadCloser, error) {
	u, err := url.Parse(f.Link)
	if err != nil || !baiduHTTPS(u) {
		return nil, httpapi.NewProblem(502, "baidu_download_link", "Unexpected Baidu download URL")
	}
	var token string
	if officialDownloadHost(u.Hostname()) {
		token, err = c.credential()
		if err != nil {
			return nil, err
		}
		q := u.Query()
		q.Set("access_token", token)
		u.RawQuery = q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, httpapi.NewProblem(502, "baidu_request", "Could not create Baidu download request")
	}
	req.Header.Set("User-Agent", c.agent)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	pool := newDataPool(&productionBudget, priority, 1, "", netip.Addr{})
	defer func() {
		if pool != nil {
			pool.close()
		}
	}()
	pool.CheckRedirect = c.http.CheckRedirect
	if err := c.links.wait(ctx); err != nil {
		return nil, err
	}
	res, err := pool.Do(req)
	if err != nil {
		return nil, httpapi.NewProblem(502, "baidu_network", "Baidu download response is unavailable")
	}

	if res.StatusCode != 200 && res.StatusCode != 206 {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		return nil, c.problem(res.StatusCode, raw, token)
	}
	if offset > 0 && (res.StatusCode != 206 || !strings.HasPrefix(res.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", offset))) {
		res.Body.Close()
		return nil, httpapi.NewProblem(502, "baidu_range", "Baidu did not honor the required download range")
	}
	body := &pooledBody{ReadCloser: res.Body, pool: pool}
	pool = nil
	return body, nil
}

type pooledBody struct {
	io.ReadCloser
	pool *dataPool
}

func (b *pooledBody) Close() error { err := b.ReadCloser.Close(); b.pool.close(); return err }
