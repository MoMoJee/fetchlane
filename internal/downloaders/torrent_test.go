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
	if err != nil || !strings.HasPrefix(magnet, "magnet:?xt=urn:btih:") || parsed.Query().Get("xt") != "urn:btih:"+hex.EncodeToString(h[:]) || size != 7 {
		t.Fatal(magnet, size, err)
	}
	for _, info := range []string{prefix + "7:privatei1ee", prefix + "7:private1:0e", prefix + "7:privatei0e7:privatei1ee", "d12:meta versioni2ee"} {
		if link, _ := InspectPublicTorrent(normalized(info)); link != "" {
			t.Fatal("non-public or invalid torrent was converted", link)
		}
	}
}

func TestCanonicalBTIHMagnetPreservesOtherParameters(t *testing.T) {
	const hash = "a3b4136a174e30b121a6bb6ab75b577ea7eda5f3"
	const encoded = "magnet:?dn=ubuntu-24.04.5-live-server-amd64.iso&tr=https%3A%2F%2Ftorrent.ubuntu.com%2Fannounce&xt=urn%3Abtih%3A" + hash
	const canonical = "magnet:?xt=urn:btih:" + hash + "&dn=ubuntu-24.04.5-live-server-amd64.iso&tr=https%3A%2F%2Ftorrent.ubuntu.com%2Fannounce"
	for _, input := range []string{canonical, encoded} {
		if got := CanonicalBTIHMagnet(input); got != canonical {
			t.Fatal(got)
		}
	}
	for _, input := range []string{"https://example.test/data", "magnet:?xt=urn:btmh:1220"} {
		if got := CanonicalBTIHMagnet(input); got != input {
			t.Fatal(got)
		}
	}
}
