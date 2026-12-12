package baidu

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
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
	token, root, agent, base string
	http                     *http.Client
	share                    ShareProvider
}

type ShareProvider interface {
	Transfer(context.Context, downloaders.Source, string) (string, error)
}

func NewClient(token, root, agent string, share ShareProvider) (*Client, error) {
	if token == "" || !strings.HasPrefix(root, "/apps/") || path.Clean(root) != root || root == "/apps" || !strings.Contains(agent, "pan.baidu.com") {
		return nil, errors.New("Baidu requires directory authorization, an application root and a valid User-Agent")
	}
	return &Client{token: token, root: root, agent: agent, base: openAPI, share: share, http: &http.Client{Transport: http.DefaultTransport, Timeout: 0, CheckRedirect: func(req *http.Request, via []*http.Request) error {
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
	return h == "pan.baidu.com" || strings.HasSuffix(h, ".baidupcs.com") || strings.HasSuffix(h, ".baidubce.com")
}

type file struct {
	ID    json.RawMessage `json:"fs_id"`
	Path  string          `json:"path"`
	Name  string          `json:"server_filename"`
	Size  int64           `json:"size"`
	MD5   string          `json:"md5"`
	IsDir int             `json:"isdir"`
	Link  string          `json:"dlink"`
}

func (c *Client) inRoot(p string) bool { return path.Clean(p) == p && strings.HasPrefix(p, c.root+"/") }

func (c *Client) metadata(ctx context.Context, source downloaders.Source, attempt string) (file, error) {
	var id string
	switch source.Kind {
	case "baidu_share":
		if c.share == nil {
			return file{}, httpapi.NewProblem(422, "baidu_share_unavailable", "An authorized Baidu share provider has not been enabled")
		}
		dir := path.Join(c.root, "inbox", attempt)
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
		if !c.inRoot(source.Path) || strings.HasPrefix(source.Path, path.Join(c.root, "inbox")+"/") && source.Kind != "baidu_share" {
			return file{}, httpapi.NewProblem(403, "baidu_path_scope", "Baidu path is outside the permitted source directory")
		}
		for start := 0; start < 100000; start += 1000 {
			var out struct {
				List []file `json:"list"`
			}
			err := c.call(ctx, "/file", url.Values{"method": {"list"}, "dir": {path.Dir(source.Path)}, "start": {strconv.Itoa(start)}, "limit": {"1000"}}, &out)
			if err != nil {
				return file{}, err
			}
			for _, f := range out.List {
				if f.Path == source.Path && f.IsDir == 0 {
					id = strings.Trim(string(f.ID), `"`)
					break
				}
			}
			if id != "" || len(out.List) < 1000 {
				break
			}
		}
	case "baidu_file_id":
		id = source.FileID
	}
	if _, err := strconv.ParseUint(id, 10, 64); err != nil {
		return file{}, httpapi.NewProblem(404, "baidu_file_not_found", "Baidu file not found in the authorized directory")
	}
	var out struct {
		List []file `json:"list"`
	}
	if err := c.call(ctx, "/multimedia", url.Values{"method": {"filemetas"}, "fsids": {"[" + id + "]"}, "dlink": {"1"}}, &out); err != nil {
		return file{}, err
	}
	if len(out.List) != 1 {
		return file{}, httpapi.NewProblem(404, "baidu_file_not_found", "Baidu did not return the requested file")
	}
	f := out.List[0]
	if strings.Trim(string(f.ID), `"`) != id || f.IsDir != 0 || !c.inRoot(f.Path) || (source.Path != "" && f.Path != source.Path) || (source.Kind == "baidu_file_id" && strings.HasPrefix(f.Path, path.Join(c.root, "inbox")+"/")) {
		return file{}, httpapi.NewProblem(403, "baidu_file_scope", "Baidu file is outside the authorized source scope")
	}
	return f, nil
}

func (c *Client) call(ctx context.Context, endpoint string, q url.Values, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	q.Set("access_token", c.token)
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
	if err := c.problem(res.StatusCode, raw); err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return httpapi.NewProblem(502, "baidu_response", "Unexpected Baidu response")
	}
	return nil
}

func (c *Client) problem(status int, raw []byte) error {
	var body struct {
		Errno        json.RawMessage `json:"errno"`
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
	if c.token != "" {
		text = strings.ReplaceAll(text, c.token, "[redacted]")
	}
	return &httpapi.Problem{Status: 502, Code: code, Errno: native, Source: "baidu", HTTPStatus: status, RawMessage: text}
}

func (c *Client) stream(ctx context.Context, f file, offset int64) (io.ReadCloser, error) {
	u, err := url.Parse(f.Link)
	if err != nil || !baiduHTTPS(u) {
		return nil, httpapi.NewProblem(502, "baidu_download_link", "Unexpected Baidu download URL")
	}
	q := u.Query()
	q.Set("access_token", c.token)
	u.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, httpapi.NewProblem(502, "baidu_request", "Could not create Baidu download request")
	}
	req.Header.Set("User-Agent", c.agent)
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, httpapi.NewProblem(502, "baidu_network", "Baidu download response is unavailable")
	}
	if res.StatusCode != 200 && res.StatusCode != 206 {
		raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
		res.Body.Close()
		return nil, c.problem(res.StatusCode, raw)
	}
	if offset > 0 && (res.StatusCode != 206 || !strings.HasPrefix(res.Header.Get("Content-Range"), fmt.Sprintf("bytes %d-", offset))) {
		res.Body.Close()
		return nil, httpapi.NewProblem(502, "baidu_range", "Baidu did not honor the required download range")
	}
	return res.Body, nil
}
