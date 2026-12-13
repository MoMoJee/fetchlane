package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
)

const (
	racingRateWindow      = 30 * time.Second
	racingSampleAge       = 5 * time.Second
	racingSampleRetention = 45 * time.Second
)

type raceProgress struct {
	started, received, advanced, total int64
	speed, recentRate                  float64
	measured                           bool
}

func recordRaceProgress(ctx context.Context, tx *sql.Tx, w work, now time.Time, received int64) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM race_progress_samples WHERE observed_at<?`, now.Add(-racingSampleRetention).Unix()); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO race_progress_samples(task_id,attempt_id,observed_at,received_bytes) VALUES(?,?,?,?)
		ON CONFLICT(task_id,attempt_id,observed_at) DO UPDATE SET received_bytes=excluded.received_bytes`, w.id, w.attempt, now.Unix(), received)
	return err
}

func (s Service) samplesRace(w work) bool {
	if w.routed() {
		return w.routingMode != routeSingle
	}
	if !s.SurgeRouting.hasReplayHosts() || w.requested != "" || (w.backend != "aria2" && w.backend != "surge" && w.backend != "xunlei") {
		return false
	}
	var source downloaders.Source
	return json.Unmarshal(w.source, &source) == nil && s.SurgeRouting.replayable(source)
}

func measureRaceProgress(ctx context.Context, tx *sql.Tx, w work, now time.Time) (float64, bool, error) {
	const query = `WITH latest AS (
		SELECT observed_at,received_bytes FROM race_progress_samples WHERE task_id=? AND attempt_id=? AND observed_at BETWEEN ? AND ?
		ORDER BY observed_at DESC LIMIT 1
	), baseline AS (
		SELECT s.observed_at,s.received_bytes FROM race_progress_samples s,latest l WHERE s.task_id=? AND s.attempt_id=?
		AND s.observed_at BETWEEN ? AND l.observed_at-? ORDER BY s.observed_at DESC LIMIT 1
	) SELECT l.observed_at-b.observed_at,l.received_bytes-b.received_bytes FROM latest l,baseline b
	WHERE EXISTS(SELECT 1 FROM race_progress_samples s WHERE s.task_id=? AND s.attempt_id=? AND s.observed_at>b.observed_at AND s.observed_at<l.observed_at)`
	var seconds, bytes int64
	err := tx.QueryRowContext(ctx, query, w.id, w.attempt, now.Add(-racingSampleAge).Unix(), now.Unix(), w.id, w.attempt,
		now.Add(-racingSampleRetention).Unix(), int64(racingRateWindow/time.Second), w.id, w.attempt).Scan(&seconds, &bytes)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && bytes < 0) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return float64(bytes) / float64(seconds), true, nil
}

func (p raceProgress) warrantsRace(now time.Time, history deliveryEvidence, next deliveryEstimate) bool {
	age := max(1, now.Unix()-p.started)
	if p.received == 0 {
		return float64(age) >= max(10, history.firstSec*1.5)
	}
	if p.total > 0 && p.received >= p.total {
		return false
	}
	if now.Unix()-p.advanced >= 10 {
		return true
	}
	slowRate := max(float64(1<<20), history.rate/2)
	if p.measured && p.recentRate < slowRate {
		return true
	}
	if p.total <= 0 {
		return false
	}
	if p.speed <= 0 {
		p.speed = float64(p.received) / float64(age)
	}
	remaining := float64(p.total - p.received)
	point := remaining / p.speed
	first, last := point, point
	if p.measured && p.recentRate > 0 {
		window := remaining / p.recentRate
		first, last = min(first, window), max(last, window)
	}
	// Allow one second of polling granularity when comparing the bounds.
	overlap := next.earliest <= last+1 && next.latest >= first-1
	fastStable := p.speed >= slowRate && (point <= 5 || (p.measured && p.recentRate >= slowRate &&
		min(p.recentRate, p.speed) >= .8*max(p.recentRate, p.speed)))
	if overlap {
		return !fastStable
	}
	return next.seconds < point
}
