package tasks

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

const publicBT = "public_bt"
const largeTransferBytes = 1 << 30

type selectionCohort struct {
	protocol, host string
	bytes          int64
}

func newSelectionCohort(source downloaders.Source, magnet string, bytes int64) selectionCohort {
	protocol := source.Kind
	if source.Kind == "url" {
		scheme, _, _ := strings.Cut(source.URL, ":")
		protocol = strings.ToLower(scheme)
	}
	if protocol == "magnet" || magnet != "" {
		return selectionCohort{protocol: publicBT, bytes: bytes}
	}
	if isTorrent(source) {
		protocol = "torrent"
	}
	return selectionCohort{protocol: protocol, host: sourceHost(source), bytes: bytes}
}

type selectionStats struct {
	rate                       float64
	recent, inFlight, failures int
}

// An uploaded public seed and a pasted magnet share the public BT cohort.
// Keep the source host for other protocols and compare known sizes within the same band.
func (c selectionCohort) stats(ctx context.Context, tx *sql.Tx, backend, node string, now time.Time) (selectionStats, error) {
	const query = `WITH classified AS (
        SELECT id,state,reason,result_bytes,started_at,finished_at,updated_at,
            CASE WHEN torrent_magnet<>'' OR (kind='url' AND lower(substr(url,1,7))='magnet:') THEN 'public_bt'
                 WHEN kind IN ('torrent_file','torrent_url') THEN 'torrent'
                 WHEN kind='url' THEN lower(substr(url,1,instr(url,':')-1))
                 ELSE kind END AS protocol
        FROM (SELECT *,json_extract(CAST(source_json AS TEXT),'$.kind') AS kind,
                       json_extract(CAST(source_json AS TEXT),'$.url') AS url
              FROM tasks WHERE backend=? AND surge_node_id=? AND (?='public_bt' OR source_host=?))
    ), cohort AS (SELECT * FROM classified WHERE protocol=?), recent_outcomes AS (
        SELECT state FROM (
            SELECT state,updated_at,id FROM cohort WHERE updated_at>=? AND
                (state='ready' OR (state='failed' AND reason NOT IN ('user_quota','persistent_budget','ssd_budget','raid_budget','failover_no_eligible_downloader')))
            UNION ALL
            SELECT 'failed',created_at,previous_attempt_id FROM task_failovers WHERE previous_backend=? AND previous_surge_node_id=? AND protocol=? AND source_host=? AND cause='native_failure' AND created_at>=?
        ) ORDER BY updated_at DESC,id DESC LIMIT 2
    ), completions AS (
        SELECT result_bytes,finished_at,started_at FROM cohort WHERE state='ready' AND result_bytes>0
            AND finished_at>=? AND started_at IS NOT NULL AND (?<=0 OR (result_bytes>=?)=(?>=?))
        ORDER BY finished_at DESC,id DESC LIMIT 12
    ) SELECT
        COALESCE((SELECT avg(1.0*result_bytes/max(1,finished_at-started_at)) FROM completions),0),
        (SELECT count(*) FROM cohort WHERE started_at>=?),
        (SELECT count(*) FROM cohort WHERE state IN ('dispatching','running','reconciling','finalizing','cancel_requested')),
        (SELECT count(*) FROM recent_outcomes WHERE state='failed')`
	yesterday := now.Add(-24 * time.Hour).Unix()
	var stats selectionStats
	err := tx.QueryRowContext(ctx, query, backend, node, c.protocol, c.host, c.protocol, yesterday, backend, node, c.protocol, c.host, yesterday, now.Add(-7*24*time.Hour).Unix(), c.bytes, largeTransferBytes, c.bytes, largeTransferBytes, yesterday).Scan(&stats.rate, &stats.recent, &stats.inFlight, &stats.failures)
	return stats, err
}
