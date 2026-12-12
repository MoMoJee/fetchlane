package downloaders

import (
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"strings"
	"testing"
)

func TestPublicTorrentMagnetUsesExactInfoAndKeepsPrivateTorrentPrivate(t *testing.T) {
	normalized := func(info string) string { return base64.StdEncoding.EncodeToString([]byte("d4:info" + info + "e")) }
	prefix := "d6:lengthi7e4:name4:test12:piece lengthi16384e6:pieces20:" + strings.Repeat("x", 20)
	public := prefix + "e"
	magnet, size := InspectPublicTorrent(normalized(public))
	parsed, err := url.Parse(magnet)
	h := sha1.Sum([]byte(public))
	if err != nil || parsed.Query().Get("xt") != "urn:btih:"+hex.EncodeToString(h[:]) || size != 7 {
		t.Fatal(magnet, size, err)
	}
	for _, info := range []string{prefix + "7:privatei1ee", prefix + "7:private1:0e", prefix + "7:privatei0e7:privatei1ee", "d12:meta versioni2ee"} {
		if link, _ := InspectPublicTorrent(normalized(info)); link != "" {
			t.Fatal("non-public or invalid torrent was converted", link)
		}
	}
}
