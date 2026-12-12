package tasks

import (
	"encoding/base64"
	"encoding/json"
	"net/url"
	"path"
	"strings"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

func normalizeSource(s downloaders.Source) downloaders.Source {
	if s.Kind == "url" || s.Kind == "torrent_url" {
		s.URL = strings.TrimSpace(s.URL)
		target := s.URL
		if inner, ok := decodeThunder(target); ok {
			target = inner
		}
		if u, err := url.Parse(target); err == nil && (u.Scheme == "https" || u.Scheme == "http") && strings.EqualFold(path.Ext(u.Path), ".torrent") {
			s.Kind = "torrent_url"
			s.URL = target
		}
	}
	return s
}

// Official share URLs can supply the same extraction code as the explicit field.
func shareExtractionCode(link, explicit string) (string, error) {
	u, err := url.Parse(link)
	if err != nil || (!strings.EqualFold(u.Hostname(), "pan.baidu.com") && !strings.EqualFold(u.Hostname(), "yun.baidu.com")) {
		return explicit, nil
	}
	code := strings.TrimSpace(explicit)
	for _, embedded := range u.Query()["pwd"] {
		embedded = strings.TrimSpace(embedded)
		if embedded == "" {
			continue
		}
		if code != "" && code != embedded {
			return "", httpapi.NewProblem(422, "baidu_code_conflict", "Conflicting Baidu extraction codes")
		}
		code = embedded
	}
	return code, nil
}

func decodeThunder(link string) (string, bool) {
	if len(link) < 10 || !strings.EqualFold(link[:10], "thunder://") {
		return "", false
	}
	encoded := link[10:]
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		raw, err = base64.RawStdEncoding.DecodeString(encoded)
	}
	if err != nil || len(raw) < 5 || !strings.HasPrefix(string(raw), "AA") || !strings.HasSuffix(string(raw), "ZZ") {
		return "", false
	}
	inner := string(raw[2 : len(raw)-2])
	if strings.HasPrefix(strings.ToLower(inner), "thunder:") {
		return "", false
	}
	return inner, true
}

func linkValid(raw string, torrent bool) bool {
	if len(raw) == 0 || len(raw) > 8192 || strings.ContainsAny(raw, "\r\n\t\x00") {
		return false
	}
	prefix, _, _ := strings.Cut(strings.ToLower(raw), ":")
	if prefix == "ed2k" {
		return !torrent && strings.HasPrefix(strings.ToLower(raw), "ed2k://|file|")
	}
	if prefix == "thunder" {
		inner, ok := decodeThunder(raw)
		return !torrent && ok && linkValid(inner, false)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return false
	}
	switch parsed.Scheme {
	case "http", "https":
		return parsed.Hostname() != ""
	case "ftp", "sftp":
		return !torrent && parsed.Hostname() != ""
	case "magnet":
		return !torrent && parsed.Query().Get("xt") != ""
	}
	return false
}

// List entries use this display label without including the original URL or its query.
func taskTitle(encoded []byte) string {
	var source downloaders.Source
	if json.Unmarshal(encoded, &source) != nil {
		return "下载任务"
	}
	if source.Name != "" {
		return source.Name
	}
	if source.Kind == "baidu_path" {
		return path.Base(source.Path)
	}
	link := source.URL
	if inner, ok := decodeThunder(link); ok {
		link = inner
	}
	if strings.HasPrefix(strings.ToLower(link), "ed2k://|file|") {
		parts := strings.Split(link, "|")
		if len(parts) > 2 {
			return parts[2]
		}
	}
	if u, err := url.Parse(link); err == nil {
		if u.Scheme == "magnet" {
			if name := u.Query().Get("dn"); name != "" {
				return name
			}
			return "磁力下载"
		}
		if base := path.Base(u.Path); base != "." && base != "/" {
			return base
		}
		if host := u.Hostname(); host != "" {
			return host
		}
	}
	return "下载任务"
}
