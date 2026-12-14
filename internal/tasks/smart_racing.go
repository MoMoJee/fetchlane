package tasks

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"sort"
	"sync"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const (
	routeRotate   = "smart_route_rotate"
	routeUserStop = "smart_route_user_stop"
)

func (w work) routed() bool { return w.requested == "" && w.routingMode != "" }

type routeReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func routeTried(ctx context.Context, q routeReader, id string) (map[string]bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT backend FROM task_races WHERE task_id=? AND (attempted=1 OR reserved_bytes>0)
 UNION SELECT backend FROM task_route_stops WHERE task_id=?
 UNION SELECT previous_backend FROM task_failovers WHERE task_id=? AND state='requeued'`, id, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]bool)
	for rows.Next() {
		var backend string
		if err := rows.Scan(&backend); err != nil {
			return nil, err
		}
		result[backend] = true
	}
	return result, rows.Err()
}

func noteRoute(ctx context.Context, tx *sql.Tx, id, backend, reason string) error {
	change, err := tx.ExecContext(ctx, `INSERT INTO task_route_decisions(task_id,backend,reason) VALUES(?,?,?) ON CONFLICT(task_id,backend) DO UPDATE SET reason=excluded.reason WHERE reason<>excluded.reason`, id, backend, reason)
	if err != nil {
		return err
	}
	n, err := change.RowsAffected()
	if err != nil || n == 0 {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('task_route_decision',?,?,json_object('backend',?,'reason',?))`, id, time.Now().Unix(), backend, reason)
	return err
}

// Keep the task row as the only publication lease. A route's native identity
// lives in its own row whenever it is not the current primary.
func (s Service) requeueSmartPrimary(ctx context.Context, tx *sql.Tx, w work, phase, reason string, now int64) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO task_races(task_id,attempt_id,backend,job_id,phase,submit_started,cancel_ack,staging_volume,staging_map,reserved_bytes,started_at,first_byte_at,completed_at,received_bytes,speed_bps,error_json,surge_node_id,total_bytes,sample_at,attempted,stop_reason)
 SELECT id,attempt_id,backend,job_id,?,submit_started,cancel_ack,staging_volume,staging_map,0,COALESCE(started_at,?),first_byte_at,?,COALESCE(received_bytes,0),speed_bps,error_json,surge_node_id,byte_total,sample_at,(job_id<>'' AND ?<>'surge_fault_stopping'),?
 FROM tasks WHERE id=? AND attempt_id=?`, phase, now, now, reason, reason, w.id, w.attempt)
	if err != nil {
		return err
	}
	if err = noteRoute(ctx, tx, w.id, w.backend, reason); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET attempt_id=?,state='queued',backend='',job_id='',reserved_bytes=0,cancel_ack=0,submit_started=0,progress=0,progress_at=NULL,first_byte_at=NULL,progress_high=0,received_high=0,received_bytes=NULL,byte_total=NULL,speed_bps=NULL,speed_source='',sample_at=NULL,native_state='',started_at=NULL,finished_at=NULL,staging_volume='ssd',staging_map='',reason='',error_json=NULL,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=?`, httpapi.RequestID(), now, w.id, w.attempt)
	if err != nil {
		return err
	}
	return tx.Commit()
}

func (s Service) finishSmartPrimary(ctx context.Context, w work, reason string) error {
	if err := s.checkAttemptStorage(w.volume); err != nil {
		return err
	}
	if w.submitStarted || w.job != "" {
		if err := s.cleanupProviderAttempt(ctx, w.backend, w.attempt, w.volume); err != nil {
			return err
		}
	}
	if err := s.cleanAttempt(w.backend, w.attempt, w.volume, w.mapping); err != nil {
		return err
	}
	if err := s.cleanUnpublishedAttempt(w.attempt); err != nil {
		return err
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var validates bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND attempt_id=? AND state='reconciling' AND reason='race_primary_failed')`, w.id, w.attempt).Scan(&validates); err != nil || !validates {
		return err
	}
	if !w.submitStarted && w.job == "" {
		reason = "submission_unavailable"
	}
	return s.requeueSmartPrimary(ctx, tx, w, "failed", reason, time.Now().Unix())
}

func (s Service) admitSmartRoutes(ctx context.Context, id string, now time.Time, allowParallel bool) error {
	if c := s.surgeControl(); c != nil {
		c.admission.Lock()
		defer c.admission.Unlock()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var w work
	w.id = id
	var started, received, total, reserved, speed, advanced int64
	var freshPrimary bool
	err = tx.QueryRowContext(ctx, `SELECT owner_id,backend,state,reason,attempt_id,source_json,options_json,source_bytes,surge_ip_hint,staging_volume,routing_mode,effective_url,reserved_bytes,COALESCE(started_at,?),COALESCE(received_bytes,0),COALESCE(byte_total,0),COALESCE(speed_bps,0),COALESCE(progress_at,started_at,?),job_id<>''
 FROM tasks WHERE id=? AND requested_backend='' AND routing_mode IN ('public','unknown','serial') AND state IN ('dispatching','running','reconciling')`, now.Unix(), now.Unix(), id).Scan(&w.owner, &w.backend, &w.state, &w.reason, &w.attempt, &w.source, &w.options, &w.sourceBytes, &w.ipHint, &w.volume, &w.routingMode, &w.effectiveURL, &reserved, &started, &received, &total, &speed, &advanced, &freshPrimary)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var source downloaders.Source
	var options map[string]json.RawMessage
	if err = json.Unmarshal(w.source, &source); err != nil {
		return err
	}
	if err = json.Unmarshal(w.options, &options); err != nil {
		return err
	}
	if w.effectiveURL != "" {
		source.URL = w.effectiveURL
	}
	total = max(total, w.sourceBytes)
	cohort := newSelectionCohort(source, "", total)
	hint := routeHint(0)
	if s.SurgeRouting != nil {
		hint = s.SurgeRouting.hint(cohort.host, w.ipHint)
	}
	early := total >= 128<<20 || hint&hintProxy != 0
	if !early && w.routingMode == routePublic {
		evidence, e := s.routingEvidence(ctx, tx, source, cohort, w.backend, now)
		if e != nil {
			return e
		}
		early = evidence.rate <= 0
	}
	age := now.Unix() - started
	if w.routingMode == routeUnknown && !freshPrimary && w.reason != "race_primary_failed" {
		return nil
	}
	if w.routingMode == routeUnknown && freshPrimary && received == 0 && total < largeTransferBytes && w.reason != "race_primary_failed" && age < 10 {
		return nil
	}
	if w.reason != "race_primary_failed" && w.state != "reconciling" && !early && age < 5 {
		return nil
	}
	var active, user, userMax int
	var disabled bool
	if err = tx.QueryRowContext(ctx, activeAttemptsCount, w.owner).Scan(&active, &user); err != nil {
		return err
	}
	if err = tx.QueryRowContext(ctx, `SELECT u.disabled,COALESCE(p.max_running,?) FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE u.id=?`, s.UserMaxRunning, w.owner).Scan(&disabled, &userMax); err != nil {
		return err
	}
	if disabled {
		return nil
	}
	allowed, err := enginePolicy(ctx, tx, w.owner)
	if err != nil {
		return err
	}
	tried, err := routeTried(ctx, tx, id)
	if err != nil {
		return err
	}
	type candidate struct {
		engine    Engine
		eta       float64
		deferSlow bool
	}
	var candidates []candidate
	for _, engine := range s.Engines {
		if engine.ID == w.backend || tried[engine.ID] || !engine.supports(source, "") || !allowedEngine(allowed, engine.ID) {
			continue
		}
		if _, err := engine.Capability.RPCOptions(options); err != nil {
			continue
		}
		why := ""
		if !engine.readyFor(source) {
			why = "downloader_unavailable"
		}
		if why == "" {
			cooldown, err := routeSubmitCooldown(ctx, tx, id, engine.ID, now)
			if err != nil {
				return err
			}
			if cooldown {
				why = "submission_unavailable"
			}
		}
		count, limit, err := backendSlots(ctx, tx, engine)
		if err != nil {
			return err
		}
		if why == "" && count >= limit {
			why = "downloader_capacity"
		}
		if why != "" {
			if err := noteRoute(ctx, tx, id, engine.ID, why); err != nil {
				return err
			}
			continue
		}
		evidence, err := s.routingEvidence(ctx, tx, source, cohort, engine.ID, now)
		if err != nil {
			return err
		}
		learned, e := s.learnRoute(ctx, tx, cohort, w.owner, engine.ID, now)
		if e != nil {
			return e
		}
		if !evidence.resource {
			evidence.rate = learned.blend(evidence.rate)
		}
		eta := evidence.estimate(engine.ID, total, float64(count)/float64(limit), hint) * (1 + learned.Penalty)
		deferSlow := learned.Weight >= 3 && speed > 0 && total > received && eta > 1.5*float64(total-received)/float64(speed)
		candidates = append(candidates, candidate{engine, eta, deferSlow})
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if age < 10 && early && (candidates[i].engine.ID == "surge") != (candidates[j].engine.ID == "surge") && w.backend != "surge" {
			return candidates[i].engine.ID == "surge"
		}
		if candidates[i].eta == candidates[j].eta {
			return candidates[i].engine.ID < candidates[j].engine.ID
		}
		return candidates[i].eta < candidates[j].eta
	})
	var existing int
	if err = tx.QueryRowContext(ctx, `SELECT count(*) FROM task_races WHERE task_id=? AND reserved_bytes>0`, id).Scan(&existing); err != nil {
		return err
	}
	if len(candidates) > 0 && existing == 0 && w.state == "running" && w.reason == "" && (w.routingMode == routeSerial || active >= s.MaxRunning || user >= userMax) {
		// Only yield a slot on sustained slow progress or a real stall. Late faster
		// starts remain in the race while capacity allows parallel work.
		rate, measured, e := measureRaceProgress(ctx, tx, w, now)
		if e != nil {
			return e
		}
		slow := age >= 30 && (now.Unix()-advanced >= 30 || (measured && rate < 1<<20))
		if slow && (speed <= 0 || total <= 0 || total > received+speed*15) {
			_, err = tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',reason=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='running'`, routeRotate, id, w.attempt)
			if err != nil {
				return err
			}
			return tx.Commit()
		}
	}
	if !allowParallel {
		return tx.Commit()
	}
	for _, c := range candidates {
		if w.routingMode == routeSerial {
			if err := noteRoute(ctx, tx, id, c.engine.ID, "serial_source"); err != nil {
				return err
			}
			continue
		}
		why := ""
		if c.deferSlow && w.state == "running" && now.Unix()-advanced < 5 && w.reason == "" {
			why = "awaiting_reassessment"
		} else if active >= s.MaxRunning {
			why = "platform_concurrency"
		} else if user >= userMax {
			why = "user_concurrency"
		}
		if why == "" && age < 10 && !early && w.reason != "race_primary_failed" && w.state != "reconciling" {
			why = "awaiting_reassessment"
		}
		if why != "" {
			if err := noteRoute(ctx, tx, id, c.engine.ID, why); err != nil {
				return err
			}
			continue
		}
		route := w
		route.attempt = httpapi.RequestID()
		lease := max(1, reserved, total)
		volume, reason, err := s.dispatchVolume(ctx, tx, route, lease)
		if err != nil {
			return err
		}
		if reason == "" && volume == raidVolume && c.engine.RAIDAdapter == nil {
			reason = "raid_mapping_unavailable"
		}
		if reason != "" {
			if err := noteRoute(ctx, tx, id, c.engine.ID, reason); err != nil {
				return err
			}
			continue
		}
		_, mapping, err := s.stagingRoot(c.engine.ID, volume, "")
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO task_races(task_id,attempt_id,backend,surge_node_id,phase,staging_volume,staging_map,reserved_bytes,started_at,total_bytes) VALUES(?,?,?,?,'dispatching',?,?,?,?,NULLIF(?,0))`, id, route.attempt, c.engine.ID, s.surgeNodeID(c.engine.ID), volume, mapping, lease, now.Unix(), total); err != nil {
			return err
		}
		if err := noteRoute(ctx, tx, id, c.engine.ID, "race_admitted"); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('task_race_started',?,?,json_object('primary',?,'alternate',?,'attempt_id',?,'volume',?,'reserved_bytes',?))`, id, now.Unix(), w.backend, c.engine.ID, route.attempt, volume, lease); err != nil {
			return err
		}
		active++
		user++
		existing++
	}
	return tx.Commit()
}

func routeOnlyStop(reason string) bool {
	return reason == routeRotate || reason == routeUserStop || reason == surgeStopReason
}

func (s Service) liveRaces(ctx context.Context, id string) ([]raceWork, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT attempt_id FROM task_races WHERE task_id=? AND reserved_bytes>0 ORDER BY CASE phase WHEN 'complete' THEN 0 WHEN 'standby' THEN 1 WHEN 'running' THEN 2 ELSE 3 END, COALESCE(completed_at,started_at),attempt_id`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var attempt string
		if err := rows.Scan(&attempt); err != nil {
			return nil, err
		}
		ids = append(ids, attempt)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()
	races := make([]raceWork, 0, len(ids))
	for _, attempt := range ids {
		r, err := s.loadRace(ctx, id, attempt)
		if err != nil {
			return nil, err
		}
		races = append(races, r)
	}
	return races, nil
}

func (s Service) runRaceTick(ctx context.Context, id string) error {
	var mode string
	if err := s.DB.QueryRowContext(ctx, `SELECT routing_mode FROM tasks WHERE id=?`, id).Scan(&mode); err != nil {
		return err
	}
	if mode == "" {
		return s.raceStep(ctx, id)
	}
	races, err := s.liveRaces(ctx, id)
	if err != nil {
		return err
	}
	return s.pollSmartRaces(ctx, races)
}

func (s Service) pollSmartRaces(ctx context.Context, races []raceWork) error {
	var wg sync.WaitGroup
	issues := make([]error, len(races))
	for i, r := range races {
		wg.Go(func() { issues[i] = s.processRace(ctx, r) })
	}
	wg.Wait()
	return errors.Join(issues...)
}

// Dispatch and native polling may overlap, but only this task's worker moves
// the publication lease between attempts. Wait for all native calls before
// the next tick can adopt an existing attempt.
func (s Service) smartStepWithAdmission(ctx context.Context, w work, allowRace bool) error {
	if (w.state != "queued" || w.backend != "") && w.state != "cancel_requested" {
		if err := s.admitSmartRoutes(ctx, w.id, time.Now(), allowRace); err != nil {
			return err
		}
	}
	races, err := s.liveRaces(ctx, w.id)
	if err != nil {
		return err
	}
	for _, r := range races {
		if w.state == "cancel_requested" || w.state == "finalizing" {
			break
		}
		if r.state == "complete" || (r.state == "standby" && w.reason == "race_primary_failed" && r.savedState != "race_primary_failed") || (w.state == "queued" && w.backend == "" && r.state == "running") {
			return s.promoteRace(ctx, w, r)
		}
	}
	var primaryErr error
	var wg sync.WaitGroup
	if w.backend != "" {
		wg.Go(func() {
			if w.reason == "race_primary_failed" && w.state == "reconciling" {
				primaryErr = s.finishSmartPrimary(ctx, w, "native_failure")
			} else {
				primaryErr = s.process(ctx, w)
			}
		})
	}
	raceErrors := make([]error, len(races))
	for i, r := range races {
		wg.Go(func() { raceErrors[i] = s.processRace(ctx, r) })
	}
	wg.Wait()
	return errors.Join(primaryErr, errors.Join(raceErrors...))
}

func routeSubmitCooldown(ctx context.Context, tx *sql.Tx, id, backend string, now time.Time) (bool, error) {
	var waiting bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_races WHERE task_id=? AND backend=? AND attempted=0 AND stop_reason='submission_unavailable' AND completed_at>?)`, id, backend, now.Add(-10*time.Second).Unix()).Scan(&waiting)
	return waiting, err
}
