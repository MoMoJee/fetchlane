package downloaders

import (
	"bytes"
	"context"
	"crypto/sha1"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

var metainfoClient = &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 32 << 10}, CheckRedirect: func(r *http.Request, prior []*http.Request) error {
	if len(prior) > 5 {
		return http.ErrUseLastResponse
	}
	r.URL.User = nil
	r.Header.Del("Authorization")
	return nil
}}

func LoadTorrent(ctx context.Context, source Source) (string, error) {
	const maximum = MaxTorrentBytes
	if source.Kind == "torrent_file" || (source.Kind == "torrent_url" && source.Torrent != "") {
		raw, err := base64.StdEncoding.DecodeString(source.Torrent)
		if err != nil || len(raw) == 0 || len(raw) > maximum {
			return "", httpapi.NewProblem(422, "torrent_data", "Invalid torrent encoding or size")
		}
		return source.Torrent, nil
	}
	target, err := url.Parse(source.URL)
	if err != nil || (target.Scheme != "http" && target.Scheme != "https") || target.Hostname() == "" {
		return "", httpapi.NewProblem(422, "torrent_link", "Invalid HTTP(S) torrent link")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return "", err
	}
	response, err := metainfoClient.Do(req)
	if err != nil {
		return "", httpapi.NewProblem(502, "torrent_transport", "Torrent source did not return a response")
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", &httpapi.Problem{Status: 502, Code: response.StatusCode, Source: "torrent_http", HTTPStatus: response.StatusCode, RawMessage: http.StatusText(response.StatusCode)}
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maximum+1))
	if err != nil {
		return "", err
	}
	if len(raw) == 0 || len(raw) > maximum {
		return "", httpapi.NewProblem(422, "torrent_data", "Invalid torrent size")
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// InspectPublicTorrent returns a magnet only for a v1 torrent whose info dictionary
// proves it is public. The v1 hash covers the exact original bencoded info bytes.
func InspectPublicTorrent(encoded string) (magnet string, total int64) {
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(raw) > MaxTorrentBytes {
		return "", 0
	}
	parser := torrentParser{raw: raw}
	root, ok := parser.value(0)
	if !ok || parser.pos != len(raw) || root.dict == nil {
		return "", 0
	}
	info := root.dict["info"]
	if info.dict == nil {
		return "", 0
	}
	length, single := info.dict["length"]
	files, multiple := info.dict["files"]
	if single == multiple || info.dict["name"].text == "" {
		return "", 0
	}
	if single {
		if length.integer == nil || *length.integer < 0 {
			return "", 0
		}
		total = *length.integer
	} else {
		if len(files.list) == 0 {
			return "", 0
		}
		for _, file := range files.list {
			length := file.dict["length"].integer
			if length == nil || *length < 0 || *length > math.MaxInt64-total || len(file.dict["path"].list) == 0 {
				return "", 0
			}
			for _, component := range file.dict["path"].list {
				if component.text == "" {
					return "", 0
				}
			}
			total += *length
		}
	}
	if flag, ok := info.dict["private"]; ok && (flag.integer == nil || *flag.integer != 0) {
		return "", total
	}
	pieces := info.dict["pieces"].text
	pieceLength := info.dict["piece length"].integer
	if total == 0 || len(pieces)%20 != 0 || pieceLength == nil || *pieceLength <= 0 || int64(len(pieces)/20) != (total-1) / *pieceLength + 1 {
		return "", total
	}
	hash := sha1.Sum(raw[info.start:info.end])
	query := url.Values{"xt": {"urn:btih:" + hex.EncodeToString(hash[:])}}
	if name := info.dict["name"].text; name != "" && len(name) <= 255 && utf8.ValidString(name) {
		query.Set("dn", name)
	}
	add := func(value string) {
		if len(query["tr"]) >= 12 || len(value) > 240 {
			return
		}
		parsed, err := url.Parse(value)
		if err != nil || parsed.User != nil || parsed.RawQuery != "" || parsed.Hostname() == "" || parsed.Fragment != "" {
			return
		}
		if parsed.Scheme != "http" && parsed.Scheme != "https" && parsed.Scheme != "udp" {
			return
		}
		if !slices.Contains(query["tr"], value) {
			query.Add("tr", value)
		}
	}
	add(root.dict["announce"].text)
	for _, tier := range root.dict["announce-list"].list {
		for _, tracker := range tier.list {
			add(tracker.text)
		}
	}
	return serializeBTIHMagnet(query), total
}

// CanonicalBTIHMagnet presents a BitTorrent v1 exact topic in the format expected
// by engines that require a literal URN before the optional query parameters.
func CanonicalBTIHMagnet(link string) string {
	u, err := url.Parse(link)
	if err != nil || u.Scheme != "magnet" || u.Host != "" || u.Path != "" || u.Fragment != "" {
		return link
	}
	query, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return link
	}
	if canonical := serializeBTIHMagnet(query); canonical != "" {
		return canonical
	}
	return link
}

func serializeBTIHMagnet(query url.Values) string {
	for index, topic := range query["xt"] {
		if !strings.HasPrefix(strings.ToLower(topic), "urn:btih:") {
			continue
		}
		hash := topic[len("urn:btih:"):]
		_, hexErr := hex.DecodeString(hash)
		if len(hash) != 40 || hexErr != nil {
			decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(hash))
			if err != nil || len(decoded) != sha1.Size {
				continue
			}
			hash = hex.EncodeToString(decoded)
		}
		remaining := slices.Delete(query["xt"], index, index+1)
		query["xt"] = remaining
		suffix := query.Encode()
		result := "magnet:?xt=urn:btih:" + strings.ToLower(hash)
		if suffix != "" {
			result += "&" + suffix
		}
		return result
	}
	return ""
}

type torrentValue struct {
	start, end int
	text       string
	integer    *int64
	dict       map[string]torrentValue
	list       []torrentValue
}

type torrentParser struct {
	raw        []byte
	pos, nodes int
}

func (p *torrentParser) value(depth int) (result torrentValue, valid bool) {
	if depth > 32 || p.nodes >= 50000 || p.pos >= len(p.raw) {
		return result, false
	}
	result.start = p.pos
	p.nodes++
	defer func() { result.end = p.pos }()
	switch p.raw[p.pos] {
	case 'i':
		p.pos++
		span := bytes.IndexByte(p.raw[p.pos:], 'e')
		if span < 1 || span > 21 {
			return result, false
		}
		text := string(p.raw[p.pos : p.pos+span])
		n, err := strconv.ParseInt(text, 10, 64)
		if err != nil || strconv.FormatInt(n, 10) != text {
			return result, false
		}
		p.pos += span + 1
		result.integer = &n
	case 'd', 'l':
		dict := p.raw[p.pos] == 'd'
		p.pos++
		if dict {
			result.dict = map[string]torrentValue{}
		} else {
			result.list = []torrentValue{}
		}
		for p.pos < len(p.raw) && p.raw[p.pos] != 'e' {
			var key string
			if dict {
				var ok bool
				key, ok = p.readText()
				if !ok || len(key) > 1024 {
					return result, false
				}
				if _, exists := result.dict[key]; exists {
					return result, false
				}
			}
			node, ok := p.value(depth + 1)
			if !ok {
				return result, false
			}
			if dict {
				result.dict[key] = node
			} else {
				result.list = append(result.list, node)
			}
		}
		if p.pos >= len(p.raw) {
			return result, false
		}
		p.pos++
	default:
		var ok bool
		result.text, ok = p.readText()
		if !ok {
			return result, false
		}
	}
	return result, true
}

func (p *torrentParser) readText() (string, bool) {
	span := bytes.IndexByte(p.raw[p.pos:], ':')
	if span < 1 || span > 7 {
		return "", false
	}
	field := string(p.raw[p.pos : p.pos+span])
	n, err := strconv.Atoi(field)
	if err != nil || n < 0 || strconv.Itoa(n) != field {
		return "", false
	}
	p.pos += span + 1
	if n > len(p.raw)-p.pos {
		return "", false
	}
	text := string(p.raw[p.pos : p.pos+n])
	p.pos += n
	return text, true
}
