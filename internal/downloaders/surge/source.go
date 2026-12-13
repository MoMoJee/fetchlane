package surge

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"path"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

// AcceptsSource rejects unsupported input before it can become a candidate.
func AcceptsSource(source downloaders.Source) bool {
	u, err := url.Parse(source.URL)
	// Surge interprets raw commas as an inline mirror list.
	if err != nil || strings.Contains(source.URL, ",") || source.Kind != "url" || u.User != nil || u.Fragment != "" || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	if strings.EqualFold(path.Ext(u.Path), ".torrent") {
		return false
	}
	port := u.Port()
	if port != "" && !((u.Scheme == "https" && port == "443") || (u.Scheme == "http" && port == "80")) {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if addr, err := netip.ParseAddr(host); err == nil {
		return PublicAddress(addr)
	}
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".internal") || strings.HasSuffix(host, ".onion") {
		return false
	}
	// Reject ambiguous numeric spellings accepted as IPv4 by some resolvers.
	last := host[strings.LastIndexByte(host, '.')+1:]
	if last == "" || strings.Trim(last, "0123456789") == "" || strings.HasPrefix(last, "0x") {
		return false
	}
	return true
}

var nonPublic = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

var ErrNonPublicSource = errors.New("source resolved outside the public network")

var globalIPv6 = netip.MustParsePrefix("2000::/3")

// PublicAddress classifies an IP without making a DNS or network request.
func PublicAddress(addr netip.Addr) bool {
	if addr.Zone() != "" {
		return false
	}
	addr = addr.Unmap()
	if !addr.IsGlobalUnicast() || addr.IsPrivate() || (addr.Is6() && !globalIPv6.Contains(addr)) {
		return false
	}
	for _, prefix := range nonPublic {
		if prefix.Contains(addr) {
			return false
		}
	}
	return true
}

type lookupIPs func(context.Context, string, string) ([]netip.Addr, error)

func checkSource(ctx context.Context, source downloaders.Source, lookup lookupIPs) error {
	invalid := errors.New("Surge requires a public HTTP or HTTPS source")
	if !AcceptsSource(source) {
		return invalid
	}
	u, _ := url.Parse(source.URL)
	if _, err := netip.ParseAddr(u.Hostname()); err == nil {
		return nil
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	host := strings.TrimSuffix(u.Hostname(), ".") + "."
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addresses, err := lookup(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return invalid
	}
	for _, addr := range addresses {
		if !PublicAddress(addr) {
			return invalid
		}
	}
	return nil
}

// DialPublic resolves and pins a public destination for FetchLane's own HEAD
// hint. The Surge proxy must perform equivalent checks on its own data path.
func DialPublic(ctx context.Context, network, address string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(address)
	if err != nil || (port != "80" && port != "443") {
		return nil, errors.New("invalid public source address")
	}
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addresses) == 0 {
		return nil, errors.New("public source did not resolve")
	}
	for _, addr := range addresses {
		if !PublicAddress(addr) {
			return nil, ErrNonPublicSource
		}
	}
	dialer := net.Dialer{}
	for _, addr := range addresses {
		conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.String(), port))
		if err == nil {
			return conn, nil
		}
	}
	return nil, errors.New("public source connection unavailable")
}
