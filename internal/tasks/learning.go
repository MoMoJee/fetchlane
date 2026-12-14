package tasks

import (
	"context"
	"database/sql"
	"time"
)

// Manual evidence affects only its owner. Partial transfers get lower
// weight and cannot outrank a recent, exact resource observation.
type learnedRoute struct {
	Rate    float64
	Weight  float64
	Penalty float64
}

func (s Service) learnRoute(ctx context.Context, tx *sql.Tx, co selectionCohort, owner, backend string, now time.Time) (learnedRoute, error) {
	var l learnedRoute
	protocol := co.protocol
	if protocol == "https" {
		protocol = "http"
	}
	if protocol != "http" && protocol != publicBT {
		return l, nil
	}
	rows, err := tx.QueryContext(ctx, `SELECT outcome,stamp,bytes,elapsed,coalesce((SELECT max(json_extract(value,'$.rate')) FROM json_each(snapshot) WHERE json_extract(value,'$.backend')<>r.backend),0)
 FROM route_samples r WHERE host=? AND protocol=? AND backend=? AND node=? AND (large=? OR ?<=0)
 AND (outcome!='manual' OR owner=?) ORDER BY stamp DESC LIMIT 64`, co.host, protocol, backend, s.surgeNodeID(backend), co.bytes >= largeTransferBytes, co.bytes, owner)
	if err != nil {
		return l, err
	}
	defer rows.Close()
	var success, negative float64
	for rows.Next() {
		var outcome string
		var stamp, b, elapsed, peer int64
		if err := rows.Scan(&outcome, &stamp, &b, &elapsed, &peer); err != nil {
			return l, err
		}
		age := max(0, now.Unix()-stamp)
		weight := 1 / (1 + float64(age)/(14*86400))
		rate := float64(b) / float64(max(1, elapsed))
		switch outcome {
		case "manual":
			if float64(peer) > rate {
				negative += 0.2 * weight
			} else {
				negative += 0.06 * weight
			}
			continue
		case "failed":
			if age > 86400 {
				negative += 0.1 * weight
			}
			continue
		case "stopped":
			if elapsed < 5 || b < 1<<20 {
				continue
			}
			weight *= 0.15
		case "ready":
			success += weight
		default:
			continue
		}
		l.Rate += rate * weight
		l.Weight += weight
	}
	if l.Weight > 0 {
		l.Rate /= l.Weight
	}
	l.Penalty = min(.6, negative/(1+success*.25))
	return l, rows.Err()
}
func (l learnedRoute) blend(recent float64) float64 {
	if l.Weight == 0 {
		return recent
	}
	if recent == 0 {
		return l.Rate
	}
	w := min(.25, l.Weight*.05)
	return recent*(1-w) + l.Rate*w
}

type learningRow struct {
	Backend string `json:"backend"`
	Count   int    `json:"count"`
	Manual  int    `json:"manual"`
	Wins    int    `json:"wins"`
	Since   int64  `json:"since"`
}

func (s Service) learningSummary(ctx context.Context, host, owner string) []learningRow {
	rows, err := s.DB.QueryContext(ctx, `SELECT backend,count(*),sum(outcome='manual'),sum(outcome='ready'),min(stamp) FROM route_samples WHERE host=? AND (outcome<>'manual' OR owner=?) GROUP BY backend ORDER BY backend`, host, owner)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []learningRow
	for rows.Next() {
		var r learningRow
		if rows.Scan(&r.Backend, &r.Count, &r.Manual, &r.Wins, &r.Since) == nil {
			out = append(out, r)
		}
	}
	return out
}
