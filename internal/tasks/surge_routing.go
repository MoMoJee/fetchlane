package tasks

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/config"
	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

// SurgeRouting holds operator-declared replay hosts and optional Loyalsoldier
// release text lists. List matches only affect cold-start estimates.
type SurgeRouting struct {
	replay, proxy, direct, gfw    domainRules
	proxyNetworks, directNetworks []netip.Prefix
	lookup                        func(context.Context, string, string) ([]netip.Addr, error)
}

type domainRules struct{ full, suffix map[string]bool }

func LoadSurgeRouting(settings config.Surge) (*SurgeRouting, error) {
	r := &SurgeRouting{replay: domainRules{map[string]bool{}, map[string]bool{}}}
	for _, item := range settings.ReplayHosts {
		host, subdomains := strings.CutPrefix(strings.ToLower(item), ".")
		if !surge.AcceptsSource(downloaders.Source{Kind: "url", URL: "https://" + host + "/"}) || strings.ContainsAny(host, "/:#?@") {
			return nil, fmt.Errorf("invalid Surge replay host")
		}
		if subdomains {
			r.replay.suffix[host] = true
		} else {
			r.replay.full[host] = true
		}
	}
	var err error
	if r.proxy, err = loadDomainRules(settings.ProxyRules); err != nil {
		return nil, fmt.Errorf("load Surge proxy domain rules: %w", err)
	}
	if r.direct, err = loadDomainRules(settings.DirectRules); err != nil {
		return nil, fmt.Errorf("load Surge direct domain rules: %w", err)
	}
	if r.gfw, err = loadDomainRules(settings.GFWRules); err != nil {
		return nil, fmt.Errorf("load Surge GFW domain rules: %w", err)
	}
	if r.proxyNetworks, err = parseNetworks(settings.ProxyNetworks); err != nil {
		return nil, fmt.Errorf("Surge proxy networks: %w", err)
	}
	if r.directNetworks, err = parseNetworks(settings.DirectNetworks); err != nil {
		return nil, fmt.Errorf("Surge direct networks: %w", err)
	}
	r.lookup = net.DefaultResolver.LookupNetIP
	return r, nil
}

func parseNetworks(values []string) ([]netip.Prefix, error) {
	var networks []netip.Prefix
	for _, value := range values {
		value = strings.TrimSpace(value)
		if addr, err := netip.ParseAddr(value); err == nil && addr.Zone() == "" {
			addr = addr.Unmap()
			networks = append(networks, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix.Addr().Is4In6() {
			return nil, fmt.Errorf("invalid IP or CIDR %q", value)
		}
		networks = append(networks, prefix.Masked())
	}
	return networks, nil
}

func loadDomainRules(file string) (domainRules, error) {
	r := domainRules{map[string]bool{}, map[string]bool{}}
	if file == "" {
		return r, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return r, err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		line := strings.ToLower(strings.TrimSpace(scan.Text()))
		kind, host, marked := strings.Cut(line, ":")
		switch {
		case marked && kind == "full":
			r.full[host] = true
		case marked && kind == "domain":
			r.suffix[host] = true
		case !marked && strings.Contains(line, ".") && !strings.ContainsAny(line, "# /\t"):
			r.suffix[line] = true
		}
	}
	return r, scan.Err()
}

func (r domainRules) matches(host string) bool {
	if r.full[host] {
		return true
	}
	for host != "" {
		if r.suffix[host] {
			return true
		}
		_, host, _ = strings.Cut(host, ".")
	}
	return false
}

func (r *SurgeRouting) hasReplayHosts() bool {
	return r != nil && (len(r.replay.full) > 0 || len(r.replay.suffix) > 0)
}

func (r *SurgeRouting) replayable(source downloaders.Source) bool {
	if r == nil || !surge.AcceptsSource(source) {
		return false
	}
	u, _ := url.Parse(source.URL)
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	return u.RawQuery == "" && !u.ForceQuery && r.replay.matches(host)
}

type routeHint uint8

const (
	hintProxy routeHint = 1 << iota
	hintDirect
	hintConflict = hintProxy | hintDirect
)

func (r *SurgeRouting) hint(host string, addressHint routeHint) routeHint {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if r.proxy.matches(host) || r.gfw.matches(host) {
		addressHint |= hintProxy
	}
	if r.direct.matches(host) {
		addressHint |= hintDirect
	}
	return addressHint
}

func (r *SurgeRouting) usesNetworks() bool {
	return r != nil && (len(r.proxyNetworks) > 0 || len(r.directNetworks) > 0)
}

func (r *SurgeRouting) addressHint(ctx context.Context, source downloaders.Source) routeHint {
	if !r.usesNetworks() || !surge.AcceptsSource(source) {
		return 0
	}
	u, _ := url.Parse(source.URL)
	host := u.Hostname()
	addresses, err := []netip.Addr(nil), error(nil)
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		addresses = []netip.Addr{addr}
	} else {
		ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		defer cancel()
		addresses, err = r.lookup(ctx, "ip", strings.TrimSuffix(host, ".")+".")
	}
	if err != nil {
		return 0
	}
	var hint routeHint
	for _, addr := range addresses {
		if !surge.PublicAddress(addr) {
			return 0
		}
		addr = addr.Unmap()
		if matchesNetwork(r.proxyNetworks, addr) {
			hint |= hintProxy
		}
		if matchesNetwork(r.directNetworks, addr) {
			hint |= hintDirect
		}
	}
	return hint
}

func matchesNetwork(networks []netip.Prefix, addr netip.Addr) bool {
	for _, network := range networks {
		if network.Contains(addr) {
			return true
		}
	}
	return false
}

type deliveryEvidence struct {
	rate     float64
	firstSec float64
	failures int
	resource bool
}

func (s Service) routingEvidence(ctx context.Context, tx *sql.Tx, source downloaders.Source, cohort selectionCohort, backend string, now time.Time) (deliveryEvidence, error) {
	var data deliveryEvidence
	node := s.surgeNodeID(backend)
	stats, err := cohort.stats(ctx, tx, backend, node, now)
	if err != nil {
		return data, err
	}
	data.failures = stats.failures
	const evidence = `SELECT COALESCE(avg(1.0*result_bytes/max(1,updated_at-started_at)),0) FROM (
		SELECT result_bytes,started_at,updated_at FROM tasks WHERE backend=? AND surge_node_id=? AND source_host=? AND state='ready' AND result_bytes>0
		AND updated_at>=? AND started_at IS NOT NULL AND (?<=0 OR (result_bytes>=?)=(?>=?))
		AND json_extract(CAST(source_json AS TEXT),'$.kind')='url' AND lower(substr(json_extract(CAST(source_json AS TEXT),'$.url'),1,5)) IN ('http:','https')
		ORDER BY updated_at DESC LIMIT 12)`
	if err := tx.QueryRowContext(ctx, evidence, backend, node, cohort.host, now.Add(-7*24*time.Hour).Unix(), cohort.bytes, largeTransferBytes, cohort.bytes, largeTransferBytes).Scan(&data.rate); err != nil {
		return data, err
	}
	var alternateFailures int
	if err := tx.QueryRowContext(ctx, `SELECT min(2,count(*)) FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE r.backend=? AND r.surge_node_id=? AND t.source_host=? AND r.started_at>=? AND r.phase='failed' AND r.submit_started=1`, backend, node, cohort.host, now.Add(-24*time.Hour).Unix()).Scan(&alternateFailures); err != nil {
		return data, err
	}
	data.failures = min(2, data.failures+alternateFailures)
	// A completion for the identical replayable URL is stronger cache evidence
	// than a host average. Signed and otherwise unclassified URLs do not qualify.
	if smartHTTP(source) {
		const query = `SELECT 1.0*result_bytes/max(1,updated_at-started_at) FROM tasks
			WHERE backend=? AND surge_node_id=? AND source_host=? AND state='ready' AND result_bytes>0 AND started_at IS NOT NULL
			AND updated_at>=? AND COALESCE(NULLIF(effective_url,''),json_extract(CAST(source_json AS TEXT),'$.url'))=?
			AND (?<=0 OR result_bytes=?) ORDER BY updated_at DESC LIMIT 1`
		err = tx.QueryRowContext(ctx, query, backend, node, cohort.host, now.Add(-48*time.Hour).Unix(), source.URL, cohort.bytes, cohort.bytes).Scan(&data.rate)
		if err == nil {
			data.resource = true
		} else if err != sql.ErrNoRows {
			return data, err
		}
	}
	const firstByte = `SELECT COALESCE(avg(first_byte_at-started_at),0) FROM (
		SELECT first_byte_at,started_at FROM tasks WHERE backend=? AND surge_node_id=? AND source_host=? AND first_byte_at IS NOT NULL
		AND updated_at>=? ORDER BY updated_at DESC LIMIT 12)`
	err = tx.QueryRowContext(ctx, firstByte, backend, node, cohort.host, now.Add(-7*24*time.Hour).Unix()).Scan(&data.firstSec)
	return data, err
}

type deliveryEstimate struct{ seconds, earliest, latest float64 }

func (d deliveryEvidence) estimate(backend string, bytes int64, load float64, hint routeHint) float64 {
	return d.estimateDelivery(backend, bytes, load, hint).seconds
}

func (d deliveryEvidence) estimateDelivery(backend string, bytes int64, load float64, hint routeHint) deliveryEstimate {
	rate := d.rate
	// The oldest evidence here is scoped to a host, a size band, and one engine.
	// Widen the optimistic bound when we only have a host average or a prior.
	faster := 1.3
	if d.resource {
		faster = 1.15
	}
	if rate <= 0 {
		faster = 1.5
		rate = 2 << 20
		switch backend {
		case "xunlei":
			rate = 3 << 20
		case "surge":
			switch hint {
			case hintProxy:
				rate = 5 << 20
			case hintDirect:
				rate = 1 << 20
			}
		}
	}
	if bytes <= 0 {
		bytes = 64 << 20
	}
	startup := max(2, d.firstSec)
	transfer := float64(bytes) / rate * (1 + .5*load)
	penalty := float64(d.failures) * 15
	return deliveryEstimate{seconds: startup + transfer + penalty, earliest: max(1, startup-1) + transfer/faster + penalty, latest: startup + 1 + transfer*faster + penalty}
}
