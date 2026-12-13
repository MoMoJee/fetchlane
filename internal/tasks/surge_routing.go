package tasks

import (
	"bufio"
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/downloaders/surge"
)

// SurgeRouting holds operator-declared replay hosts and optional Loyalsoldier
// release text lists. List matches only affect cold-start estimates.
type SurgeRouting struct {
	replay, proxy, direct domainRules
}

type domainRules struct{ full, suffix map[string]bool }

func LoadSurgeRouting(replay []string, proxyFile, directFile string) (*SurgeRouting, error) {
	r := &SurgeRouting{replay: domainRules{map[string]bool{}, map[string]bool{}}}
	for _, item := range replay {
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
	if r.proxy, err = loadDomainRules(proxyFile); err != nil {
		return nil, fmt.Errorf("load Surge proxy domain rules: %w", err)
	}
	if r.direct, err = loadDomainRules(directFile); err != nil {
		return nil, fmt.Errorf("load Surge direct domain rules: %w", err)
	}
	return r, nil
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

func (r *SurgeRouting) hint(host string) int {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if r.proxy.matches(host) == r.direct.matches(host) {
		return 0
	}
	if r.proxy.matches(host) {
		return 1
	}
	return -1
}

type deliveryEvidence struct {
	rate     float64
	firstSec float64
	failures int
	resource bool
}

func (s Service) routingEvidence(ctx context.Context, tx *sql.Tx, source downloaders.Source, cohort selectionCohort, backend string, now time.Time) (deliveryEvidence, error) {
	var data deliveryEvidence
	stats, err := cohort.stats(ctx, tx, backend, now)
	if err != nil {
		return data, err
	}
	data.failures = stats.failures
	const evidence = `SELECT COALESCE(avg(1.0*result_bytes/max(1,updated_at-started_at)),0) FROM (
		SELECT result_bytes,started_at,updated_at FROM tasks WHERE backend=? AND source_host=? AND state='ready' AND result_bytes>0
		AND updated_at>=? AND started_at IS NOT NULL AND (?<=0 OR (result_bytes>=?)=(?>=?))
		AND json_extract(CAST(source_json AS TEXT),'$.kind')='url' AND lower(substr(json_extract(CAST(source_json AS TEXT),'$.url'),1,5)) IN ('http:','https')
		ORDER BY updated_at DESC LIMIT 12)`
	if err := tx.QueryRowContext(ctx, evidence, backend, cohort.host, now.Add(-7*24*time.Hour).Unix(), cohort.bytes, largeTransferBytes, cohort.bytes, largeTransferBytes).Scan(&data.rate); err != nil {
		return data, err
	}
	var alternateFailures int
	if err := tx.QueryRowContext(ctx, `SELECT min(2,count(*)) FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE r.backend=? AND t.source_host=? AND r.started_at>=? AND r.phase='failed' AND r.submit_started=1`, backend, cohort.host, now.Add(-24*time.Hour).Unix()).Scan(&alternateFailures); err != nil {
		return data, err
	}
	data.failures = min(2, data.failures+alternateFailures)
	// A completion for the identical replayable URL is stronger cache evidence
	// than a host average. Signed and otherwise unclassified URLs do not qualify.
	if s.SurgeRouting.replayable(source) {
		const query = `SELECT 1.0*result_bytes/max(1,updated_at-started_at) FROM tasks
			WHERE backend=? AND source_host=? AND state='ready' AND result_bytes>0 AND started_at IS NOT NULL
			AND updated_at>=? AND json_extract(CAST(source_json AS TEXT),'$.url')=?
			AND (?<=0 OR result_bytes=?) ORDER BY updated_at DESC LIMIT 1`
		err = tx.QueryRowContext(ctx, query, backend, cohort.host, now.Add(-48*time.Hour).Unix(), source.URL, cohort.bytes, cohort.bytes).Scan(&data.rate)
		if err == nil {
			data.resource = true
		} else if err != sql.ErrNoRows {
			return data, err
		}
	}
	const firstByte = `SELECT COALESCE(avg(first_byte_at-started_at),0) FROM (
		SELECT first_byte_at,started_at FROM tasks WHERE backend=? AND source_host=? AND first_byte_at IS NOT NULL
		AND updated_at>=? ORDER BY updated_at DESC LIMIT 12)`
	err = tx.QueryRowContext(ctx, firstByte, backend, cohort.host, now.Add(-7*24*time.Hour).Unix()).Scan(&data.firstSec)
	return data, err
}

func (d deliveryEvidence) estimate(backend string, bytes int64, load float64, hint int) float64 {
	rate := d.rate
	if rate <= 0 {
		rate = 2 << 20
		switch backend {
		case "xunlei":
			rate = 3 << 20
		case "surge":
			switch hint {
			case 1:
				rate = 5 << 20
			case -1:
				rate = 1 << 20
			}
		}
	}
	if bytes <= 0 {
		bytes = 64 << 20
	}
	return max(2, d.firstSec) + float64(bytes)/rate*(1+.5*load) + float64(d.failures)*15
}
