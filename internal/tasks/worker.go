package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/MoMoJee/fetchlane/internal/downloaders"
	"github.com/MoMoJee/fetchlane/internal/httpapi"
)

const surgePreflightFailed = "surge_preflight_failed"

type work struct {
	id, owner, attempt, requested, backend, job, state string
	source, options                                    []byte
	reason, volume, mapping, torrentMagnet             string
	excludedBackend, routingMode, effectiveURL         string
	sourceBytes                                        int64
	ipHint                                             routeHint
	probe                                              bool
	ack, submitStarted                                 bool
}

func (s Service) Run(ctx context.Context) {
	timer := time.NewTicker(time.Second)
	defer timer.Stop()
	var active sync.Map
	var wg sync.WaitGroup
	defer wg.Wait()
	if s.DownloaderHealth != nil {
		wg.Go(func() { s.DownloaderHealth.run(ctx) })
		if c := s.DownloaderHealth.Surge; c != nil {
			wg.Go(func() { c.run(ctx) })
		}
	}
	wg.Add(1)
	go func() { defer wg.Done(); s.sampleMetrics(ctx) }()
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			_ = s.archiveTick(ctx)
			_ = s.cleanExpired(ctx)
			_ = s.cleanupRemovedFile(ctx)
			_ = s.cleanupStaleAttempts(ctx)
			s.pressureTick(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	type dispatchPass struct {
		done      chan struct{}
		allowRace bool
	}
	launch := func(w work, pass *dispatchPass) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer active.Delete(w.id)
			if w.probe {
				if err := s.recordSourceSize(ctx, w); err != nil && ctx.Err() == nil {
					slog.Warn("source size check pending", "task_id", w.id)
				}
				return
			}
			step := s.processWithRace
			if w.routed() {
				<-pass.done
				step = func(ctx context.Context, w work) error { return s.smartStepWithAdmission(ctx, w, pass.allowRace) }
			}
			if err := step(ctx, w); err != nil && ctx.Err() == nil {
				slog.Warn("task processing pending", "task_id", w.id, "state", w.state)
			}
		}()
	}
	launchRace := func(id string, smart bool) {
		key := "race:" + id
		if smart {
			key = id
		}
		if _, running := active.LoadOrStore(key, struct{}{}); running {
			return
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer active.Delete(key)
			if err := s.runRaceTick(ctx, id); err != nil && ctx.Err() == nil {
				slog.Warn("race processing pending", "task_id", id)
			}
		}()
	}
	for {
		s.cancelEndedProbes(ctx)
		pass := &dispatchPass{done: make(chan struct{})}
		pass.allowRace = s.dispatchTick(ctx, &active, func(w work) { launch(w, pass) })
		close(pass.done)
		s.dispatchRaces(ctx, launchRace)
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
}

func (s Service) dispatchTick(ctx context.Context, active *sync.Map, launch func(work)) bool {
	pending, err := s.pending(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Error("load task queue", "error", err)
		}
		return false
	}
	for _, w := range pending {
		if ctx.Err() != nil {
			return false
		}
		if _, running := active.LoadOrStore(w.id, struct{}{}); running {
			if w.state == "queued" && w.sourceBytes < 0 {
				return false
			}
			continue
		}
		if w.state == "queued" {
			if w.routed() {
				var retained bool
				if err := s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_races WHERE task_id=? AND reserved_bytes>0)`, w.id).Scan(&retained); err != nil {
					active.Delete(w.id)
					continue
				}
				if retained {
					launch(w)
					continue
				}
			}
			ok, err := s.reserve(ctx, &w)
			if w.probe {
				launch(w)
				return false
			}
			if !ok || err != nil {
				active.Delete(w.id)
				// A worker may release a slot after this check. Revisit higher-priority
				// tasks before admitting any lower-priority task from this snapshot.
				if err == nil && w.reason == "platform_concurrency" {
					return false
				}
				continue
			}
		}
		launch(w)
	}
	return true
}

func (s Service) pending(ctx context.Context) ([]work, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT id,owner_id,attempt_id,requested_backend,backend,job_id,state,source_json,options_json,cancel_ack,submit_started,reason,source_bytes,staging_volume,staging_map,torrent_magnet,surge_ip_hint,COALESCE((SELECT previous_backend FROM task_failovers WHERE task_id=tasks.id AND replacement_attempt_id=tasks.attempt_id),'') ,routing_mode,effective_url FROM tasks WHERE state IN ('queued','dispatching','running','reconciling','finalizing','cancel_requested') ORDER BY CASE state WHEN 'queued' THEN 1 ELSE 0 END,MIN(100,COALESCE((SELECT priority FROM user_policies WHERE user_id=tasks.owner_id),0)+MAX(0,(?-updated_at)/600)*10) DESC,created_at,id LIMIT 1024`, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []work
	for rows.Next() {
		var w work
		if err := rows.Scan(&w.id, &w.owner, &w.attempt, &w.requested, &w.backend, &w.job, &w.state, &w.source, &w.options, &w.ack, &w.submitStarted, &w.reason, &w.sourceBytes, &w.volume, &w.mapping, &w.torrentMagnet, &w.ipHint, &w.excludedBackend, &w.routingMode, &w.effectiveURL); err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, rows.Err()
}

func (s Service) reserve(ctx context.Context, w *work) (bool, error) {
	w.reason, w.probe = "", false
	var source downloaders.Source
	if err := json.Unmarshal(w.source, &source); err != nil {
		return false, err
	}
	if err := s.checkAttemptStorage(ssdVolume); err != nil {
		return false, s.wait(ctx, w.id, "storage_unavailable")
	}
	if c := s.surgeControl(); c != nil && (w.requested == "" || w.requested == "surge") {
		c.admission.Lock()
		defer c.admission.Unlock()
	}
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var total, user int
	if err := tx.QueryRowContext(ctx, ``+activeAttemptsCount+``, w.owner).Scan(&total, &user); err != nil {
		return false, err
	}
	var maxUser int
	var quota int64
	var allowed []byte
	var disabled bool
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(p.max_running,?),p.downloaders_json,COALESCE(p.quota_bytes,?),u.disabled FROM users u LEFT JOIN user_policies p ON p.user_id=u.id WHERE u.id=?`, s.UserMaxRunning, s.QuotaBytes, w.owner).Scan(&maxUser, &allowed, &quota, &disabled); err != nil {
		return false, err
	}
	waiting := func(reason string) (bool, error) {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET reason=? WHERE id=? AND state='queued'`, reason, w.id); err != nil {
			return false, err
		}
		w.reason = reason
		return false, tx.Commit()
	}
	if disabled {
		return waiting("user_disabled")
	}
	if total >= s.MaxRunning {
		// The dispatcher ends this sweep on saturation, so mark the whole queue here.
		w.reason = "platform_concurrency"
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET reason=? WHERE state='queued' AND reason<>?`, w.reason, w.reason); err != nil {
			return false, err
		}
		return false, tx.Commit()
	}
	if user >= maxUser {
		return waiting("user_concurrency")
	}
	if s.SmartHTTP && w.requested == "" && smartHTTP(source) && w.routingMode == "" {
		w.probe = true
		return false, nil
	}
	if w.effectiveURL != "" {
		source.URL = w.effectiveURL
	}
	if w.sourceBytes < 0 && (isTorrent(source) || (s.SourceSize != nil && s.RAIDBytes > 0 && source.Kind == "url") || (w.requested == "" && source.Kind == "url" && s.SurgeRouting.usesNetworks())) {
		w.probe = true
		return false, nil
	}
	initial := w.sourceBytes
	if initial <= 0 {
		initial = max(int64(1), min(int64(64<<20), s.SSDBytes/int64(s.MaxRunning), quota/int64(maxUser)))
	}
	volume, reason, err := s.dispatchVolume(ctx, tx, *w, initial)
	if err != nil {
		return false, err
	}
	if reason != "" {
		return waiting(reason)
	}
	var permitted []string
	if allowed != nil && json.Unmarshal(allowed, &permitted) != nil {
		return false, errors.New("invalid stored policy")
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(w.options, &options); err != nil {
		return false, err
	}
	type candidate struct {
		id                string
		estimate          float64
		evidence          deliveryEvidence
		load, rate        float64
		explore, degraded bool
	}
	var choices []candidate
	cohort := newSelectionCohort(source, w.torrentMagnet, w.sourceBytes)
	routed := s.SurgeRouting != nil && w.requested == "" && (cohort.protocol == "http" || cohort.protocol == "https")
	var hint routeHint
	if routed {
		hint = s.SurgeRouting.hint(cohort.host, w.ipHint)
	}
	eligible, mapped, available := 0, 0, 0
	privateTorrentCandidate := false
	tried, err := routeTried(ctx, tx, w.id)
	if err != nil {
		return false, err
	}
	for _, engine := range s.Engines {
		if w.routed() && tried[engine.ID] {
			continue
		}
		if engine.ID == w.excludedBackend || !allowedEngine(permitted, engine.ID) || !engine.supports(source, w.requested) {
			continue
		}
		if _, err := engine.Capability.RPCOptions(options); err != nil {
			continue
		}
		if isTorrent(source) && engine.ID == "xunlei" && w.torrentMagnet == "" {
			privateTorrentCandidate = true
			continue
		}
		eligible++
		if volume == raidVolume && engine.RAIDAdapter == nil {
			continue
		}
		mapped++
		if !engine.readyFor(source) {
			continue
		}
		if w.routed() {
			cooldown, err := routeSubmitCooldown(ctx, tx, w.id, engine.ID, time.Now())
			if err != nil {
				return false, err
			}
			if cooldown {
				continue
			}
		}
		available++
		count, limit, err := backendSlots(ctx, tx, engine)
		if err != nil {
			return false, err
		}
		if count >= limit {
			continue
		}
		choice := candidate{id: engine.ID, load: float64(count) / float64(limit)}
		if routed {
			choice.evidence, err = s.routingEvidence(ctx, tx, source, cohort, engine.ID, time.Now())
			if err != nil {
				return false, err
			}
			learned, e := s.learnRoute(ctx, tx, cohort, w.owner, engine.ID, time.Now())
			if e != nil {
				return false, e
			}
			if !choice.evidence.resource {
				choice.evidence.rate = learned.blend(choice.evidence.rate)
			}
			choice.estimate = choice.evidence.estimate(engine.ID, cohort.bytes, choice.load, hint) * (1 + learned.Penalty)
		} else if w.requested == "" {
			stats, err := cohort.stats(ctx, tx, engine.ID, s.surgeNodeID(engine.ID), time.Now())
			if err != nil {
				return false, err
			}
			learned, e := s.learnRoute(ctx, tx, cohort, w.owner, engine.ID, time.Now())
			if e != nil {
				return false, e
			}
			choice.rate, choice.degraded = learned.blend(stats.rate)/(1+learned.Penalty), stats.failures == 2
			choice.explore = (cohort.host != "" || cohort.protocol == publicBT) && stats.rate == 0 && stats.inFlight == 0 && stats.recent < 2
		}
		choices = append(choices, choice)
	}
	if len(choices) == 0 {
		if eligible == 0 {
			if w.routed() && len(tried) > 0 {
				_, err := tx.ExecContext(ctx, `UPDATE tasks SET state='failed',reason='routes_exhausted',error_json=(SELECT error_json FROM task_races WHERE task_id=tasks.id AND error_json IS NOT NULL ORDER BY started_at DESC LIMIT 1),finished_at=?,revision=revision+1,updated_at=? WHERE id=? AND state='queued'`, time.Now().Unix(), time.Now().Unix(), w.id)
				if err != nil {
					return false, err
				}
				return false, tx.Commit()
			}
			if w.excludedBackend != "" {
				_, err := tx.ExecContext(ctx, `UPDATE tasks SET state='failed',reason='failover_no_eligible_downloader',error_json=(SELECT error_json FROM task_failovers WHERE task_id=tasks.id),updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='queued'`, time.Now().Unix(), w.id, w.attempt)
				if err != nil {
					return false, err
				}
				return false, tx.Commit()
			}
			if privateTorrentCandidate {
				issue := httpapi.NewProblem(422, "xunlei_torrent_conversion", "Xunlei requires a public v1 torrent for magnet conversion")
				_, err := tx.ExecContext(ctx, `UPDATE tasks SET state='failed',error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='queued'`, encodeDiagnostic(issue, w.id), time.Now().Unix(), w.id, w.attempt)
				if err != nil {
					return false, err
				}
				return false, tx.Commit()
			}
			return waiting("no_eligible_downloader")
		}
		if mapped == 0 {
			return waiting("raid_unavailable")
		}
		if available == 0 {
			if w.requested == "surge" {
				if c := s.surgeControl(); c != nil {
					return waiting(c.waitingReason())
				}
			}
			return waiting("downloader_unavailable")
		}
		return waiting("downloader_capacity")
	}
	sort.Slice(choices, func(i, j int) bool {
		a, b := choices[i], choices[j]
		if routed && a.estimate != b.estimate {
			return a.estimate < b.estimate
		}
		if a.degraded != b.degraded {
			return !a.degraded
		}
		if cohort.protocol == publicBT && !a.degraded && (a.id == "xunlei") != (b.id == "xunlei") {
			return a.id == "xunlei"
		}
		// Prefer a cold Xunlei trial over other backend trials. A healthy backend
		// with samples can still lose to a bounded exploration run.
		if a.explore != b.explore {
			return a.explore
		}
		if a.explore && (a.id == "xunlei") != (b.id == "xunlei") {
			return a.id == "xunlei"
		}
		aScore, bScore := a.rate/(1+a.load), b.rate/(1+b.load)
		// Let comparable measured results favor Xunlei without hiding a clear gap.
		if a.id == "xunlei" {
			aScore *= 1.25
		}
		if b.id == "xunlei" {
			bScore *= 1.25
		}
		if aScore != bScore {
			return aScore > bScore
		}
		if (a.id == "xunlei") != (b.id == "xunlei") {
			return a.id == "xunlei"
		}
		if a.load != b.load {
			return a.load < b.load
		}
		return a.id < b.id
	})
	selection := "eligible_capacity"
	switch {
	case w.requested != "":
		selection = "manual"
	case w.excludedBackend != "":
		selection = "automatic_failover"
	case len(choices) == 1:
		selection = "only_eligible"
	case routed && choices[0].evidence.resource:
		selection = "resource_delivery_history"
	case routed && choices[0].evidence.rate > 0:
		selection = "estimated_delivery_time"
	case routed && choices[0].id == "surge" && hint == hintProxy:
		selection = "proxy_domain_hint"
		if s.SurgeRouting.hint(cohort.host, 0) != hintProxy {
			selection = "proxy_network_hint"
		}
	case cohort.protocol == publicBT && choices[0].id == "xunlei" && !choices[0].degraded:
		selection = "bt_xunlei_preferred"
	case choices[0].explore:
		selection = "cold_start"
	case choices[0].rate > 0:
		selection = "measured_throughput"
	}
	next := choices[0].id
	_, mapping, err := s.stagingRoot(next, volume, "")
	if err != nil {
		return false, err
	}
	now := time.Now().Unix()
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET backend=?,surge_node_id=?,staging_volume=?,staging_map=?,selection_reason=?,state='dispatching',reserved_bytes=?,reason='',started_at=?,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND state='queued'`, next, s.surgeNodeID(next), volume, mapping, selection, initial, now, now, w.id, w.attempt)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit_events(action,subject_id,created_at,detail_json) VALUES('task_dispatched',?,?,json_object('backend',?,'reason',?,'volume',?))`, w.id, now, next, selection, volume); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	w.backend, w.volume, w.mapping = next, volume, mapping
	return true, nil
}

func (s Service) wait(ctx context.Context, id, reason string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET reason=? WHERE id=? AND state='queued' AND reason<>?`, reason, id, reason)
	return err
}

func (s Service) process(ctx context.Context, w work) error {
	if w.backend == "surge" && (w.state == "dispatching" || w.state == "running" || w.state == "reconciling") && s.stopForSurgeFault() {
		_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',reason=?,cancel_ack=NOT submit_started AND job_id='',updated_at=?,revision=revision+1
   WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling')`, surgeStopReason, time.Now().Unix(), w.id, w.attempt)
		return err
	}
	if w.state == "dispatching" && w.reason == "race_resume_dispatch" && !w.submitStarted {
		if err := s.cleanAttempt(w.backend, w.attempt, w.volume, w.mapping); err != nil {
			return err
		}
		w.state = "queued"
	}
	if _, _, err := s.stagingRoot(w.backend, w.volume, w.mapping); err != nil {
		return s.recordDiagnostic(ctx, w, err)
	}
	if w.volume == raidVolume {
		if err := s.checkAttemptStorage(w.volume); err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
	}
	if w.state == "cancel_requested" && w.job == "" && w.ack {
		// A pre-submission failure cannot have created a native task.
		return s.finishStoppedAttempt(ctx, w, nil)
	}
	adapter := s.attemptAdapter(w)
	if adapter == nil {
		return errors.New("downloader unavailable")
	}
	var source downloaders.Source
	if err := json.Unmarshal(w.source, &source); err != nil {
		return err
	}
	var options map[string]json.RawMessage
	if err := json.Unmarshal(w.options, &options); err != nil {
		return err
	}
	if w.effectiveURL != "" {
		source.URL = w.effectiveURL
	}
	if w.backend == "xunlei" && isTorrent(source) {
		if w.torrentMagnet == "" {
			return s.recordDiagnostic(ctx, w, httpapi.NewProblem(422, "xunlei_torrent_conversion", "Recorded public magnet is unavailable"))
		}
		source = downloaders.Source{Kind: "url", URL: w.torrentMagnet}
	}
	attempt := downloaders.Attempt{ID: w.attempt, TaskID: w.id, Folder: w.attempt, Source: source, Options: options}
	if w.routed() || w.backend == "xunlei" || w.backend == "aria2" || w.backend == "surge" {
		attempt.BeforeSubmit = func(ctx context.Context) error {
			result, err := s.DB.ExecContext(ctx, `UPDATE tasks SET submit_started=1,started_at=CASE WHEN routing_mode<>'' THEN unixepoch() ELSE started_at END WHERE id=? AND attempt_id=? AND state='dispatching' AND submit_started=0`, w.id, w.attempt)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return httpapi.NewProblem(409, "submission_superseded", "Downloader dispatch is no longer active")
			}
			return nil
		}
		if w.state != "queued" && w.job == "" && !w.submitStarted && (w.state == "dispatching" || w.state == "cancel_requested") {
			// No native mutation could have occurred. Reset only this attempt's private scratch.
			if err := s.checkAttemptStorage(w.volume); err != nil {
				return err
			}
			if err := s.cleanAttempt(w.backend, w.attempt, w.volume, w.mapping); err != nil {
				return s.recordDiagnostic(ctx, w, err)
			}
			_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET state=CASE state WHEN 'cancel_requested' THEN 'cancelled' ELSE 'queued' END, reserved_bytes=0,backend='',staging_volume='ssd',staging_map='',started_at=NULL,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND submit_started=0 AND state IN ('dispatching','cancel_requested')`, time.Now().Unix(), w.id, w.attempt)
			return err
		}
	}
	if w.backend == "baidu" && (w.state == "queued" || w.job == "" || w.state == "reconciling" || w.state == "running") {
		if err := s.DB.QueryRowContext(ctx, `SELECT COALESCE((SELECT priority FROM user_policies WHERE user_id=?),0)`, w.owner).Scan(&attempt.Priority); err != nil {
			return err
		}
	}

	if w.backend == "baidu" {
		if s.BaiduSequentialStorage {
			attempt.OpenRangeBatch = func(ctx context.Context, outputs []downloaders.Output) (func(context.Context, downloaders.RangeStream) error, func() error, error) {
				return s.openSequentialBatch(ctx, w, outputs)
			}
		}
		attempt.StageOutput = func(ctx context.Context, out downloaders.Output) error {
			return s.stageVerifiedOutput(ctx, w, out)
		}
	}

	attempt.ReserveBytes = func(ctx context.Context, size int64) error {
		tx, err := s.DB.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		accepted, err := s.allowReservationGrowth(ctx, tx, w, w.attempt, size, false)
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if !accepted {
			return context.Canceled
		}
		return nil
	}
	if w.state == "queued" {
		if s.SourcePolicy != nil {
			if err := s.SourcePolicy(ctx, source); err != nil {
				return s.recordSubmitError(ctx, w, &downloaders.Unsubmitted{Err: err})
			}
		}
		s.startComparison(ctx, w, source, false)
		o, err := adapter.Submit(ctx, attempt)
		if o.JobID != "" && o.Phase == "failed" {
			return s.observe(ctx, w, o, err)
		}
		if err != nil {
			return s.recordSubmitError(ctx, w, err)
		}
		return s.observe(ctx, w, o, nil)
	}
	if w.job == "" && w.state == "cancel_requested" && (w.backend == "surge" || w.routed()) {
		// An absent record can precede a late submit. Reconcile until we have a
		// native ID to stop, or keep the operation fenced until the drain expires.
		o, err := adapter.Reconcile(ctx, attempt)
		if (err != nil && o.Phase != "failed") || o.JobID == "" {
			return s.recordDiagnostic(ctx, w, err)
		}
		var diagnostic []byte
		if o.Phase == "failed" {
			diagnostic = attemptDiagnostic(err, w)
		}
		_, err = s.DB.ExecContext(ctx, `UPDATE tasks SET job_id=?,error_json=COALESCE(?,error_json) WHERE id=? AND attempt_id=? AND state='cancel_requested'`, o.JobID, diagnostic, w.id, w.attempt)
		return err
	}
	if w.job == "" {
		o, err := adapter.Reconcile(ctx, attempt)
		if err != nil && o.Phase != "failed" {
			return s.recordDiagnostic(ctx, w, err)
		}
		return s.observe(ctx, w, o, err)
	}
	if w.state == "finalizing" {
		if err := s.checkAttemptStorage(w.volume); err != nil {
			return err
		}
		outputs, err := adapter.Outputs(ctx, attempt, w.job)
		if err == nil {
			var racing bool
			err = s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_races WHERE task_id=?)`, w.id).Scan(&racing)
			if err == nil && (racing || w.routingMode == routePublic || w.routingMode == routeUnknown) {
				err = s.checkRaceOutput(ctx, w, outputs, w.sourceBytes, false)
			}
			if err == nil {
				err = s.deliver(ctx, w, outputs)
			}
		}
		if errors.Is(err, downloaders.ErrInvalidOutput) {
			tx, beginErr := s.DB.BeginTx(ctx, nil)
			if beginErr != nil {
				return beginErr
			}
			defer tx.Rollback()
			handled, raceErr := markRacePrimaryFailure(ctx, tx, w, w.job, attemptDiagnostic(err, w))
			if raceErr != nil {
				return raceErr
			}
			if handled {
				return tx.Commit()
			}
			if w.backend == "surge" || w.routed() {
				if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',reason='invalid_output',error_json=?,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND state='finalizing'`, attemptDiagnostic(err, w), time.Now().Unix(), w.id, w.attempt); err != nil {
					return err
				}
				return tx.Commit()
			}
			if rollbackErr := tx.Rollback(); rollbackErr != nil {
				return rollbackErr
			}
		}
		if err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
		return nil
	}
	if w.state == "cancel_requested" {
		status, err := adapter.Query(ctx, w.job)
		missing := errors.Is(err, downloaders.ErrJobMissing)
		confirmedMissing := missing && (w.ack || w.backend == "surge" || w.backend == "baidu" || budgetStop(w.reason))
		if missing && !confirmedMissing && w.reason == "failover_stopping" && (w.backend == "xunlei" || w.backend == "aria2") {
			// These two adapters reconcile by read-only attempt identity. This
			// also closes a crash between native cancellation and its local ack.
			status, err = adapter.Reconcile(ctx, attempt)
			confirmedMissing = errors.Is(err, downloaders.ErrJobMissing)
			if err == nil && status.JobID != "" && status.JobID != w.job {
				_, updateErr := s.DB.ExecContext(ctx, `UPDATE tasks SET job_id=?,cancel_ack=0 WHERE id=? AND attempt_id=? AND state='cancel_requested'`, status.JobID, w.id, w.attempt)
				return updateErr
			}
		}
		complete := err == nil && status.Phase == "complete"
		if complete && w.reason == routeRotate {
			_, err := s.DB.ExecContext(ctx, `UPDATE tasks SET state='finalizing',reason='',revision=revision+1 WHERE id=? AND attempt_id=? AND state='cancel_requested' AND reason=?`, w.id, w.attempt, routeRotate)
			return err
		}
		if complete && (w.reason == "failover_stopping" || w.reason == surgeStopReason) {
			return s.keepCompletedAttempt(ctx, w)
		}
		if confirmedMissing || (err == nil && status.Phase == "cancelled") || complete || status.Phase == "failed" {
			var diagnostic []byte
			if status.Phase == "failed" {
				diagnostic = attemptDiagnostic(err, w)
			}
			return s.finishStoppedAttempt(ctx, w, diagnostic)
		}
		if err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
		if err := adapter.Cancel(ctx, w.job); err != nil {
			return s.recordDiagnostic(ctx, w, err)
		}
		_, err = s.DB.ExecContext(ctx, `UPDATE tasks SET cancel_ack=1 WHERE id=? AND attempt_id=? AND state='cancel_requested'`, w.id, w.attempt)
		return err
	}
	o, err := adapter.Query(ctx, w.job)
	if errors.Is(err, downloaders.ErrJobMissing) {
		o, err = adapter.Reconcile(ctx, attempt)
	}
	if err != nil && o.Phase != "failed" {
		return s.recordDiagnostic(ctx, w, err)
	}
	if err == nil && w.state == "running" && o.Phase == "running" && o.Bytes > 0 && o.Total > o.Bytes && (w.routingMode == routeSingle || w.routingMode == "") && !strings.Contains(source.URL, "?") {
		if u, e := url.Parse(source.URL); e == nil && u.Port() != "" {
			s.startComparison(ctx, w, source, true)
		}
	}
	if resumeErr := resumePaused(ctx, adapter, o); resumeErr != nil {
		return s.recordDiagnostic(ctx, w, resumeErr)
	}
	return s.observe(ctx, w, o, err)
}

func resumePaused(ctx context.Context, adapter downloaders.Adapter, o downloaders.Observation) error {
	if resumer, ok := adapter.(downloaders.AttemptResumer); ok && o.NativeState == "paused" && o.JobID != "" {
		return resumer.Resume(ctx, o.JobID)
	}
	return nil
}

func (s Service) observe(ctx context.Context, w work, o downloaders.Observation, nativeErr error) error {
	if o.JobID == "" {
		return errors.New("missing stable job ID")
	}
	next := "running"
	switch o.Phase {
	case "complete":
		next = "finalizing"
	case "failed":
		next = "failed"
	case "cancelled":
		next = "cancelled"
	case "unknown":
		next = "reconciling"
	}
	diagnostic := attemptDiagnostic(nativeErr, w)
	observed := max(o.Total, o.Bytes)
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if next != "failed" && next != "cancelled" {
		accepted, err := s.allowReservationGrowth(ctx, tx, w, o.JobID, observed, o.Total <= 0 || w.backend == "xunlei")
		if err != nil {
			return err
		}
		if !accepted {
			return tx.Commit()
		}
	}
	var received, total any
	if o.Total > 0 {
		total = o.Total
	}
	if o.Bytes > 0 || (o.Total > 0 && w.backend != "xunlei") {
		received = o.Bytes
	}
	if w.backend == "xunlei" && o.Bytes == 0 && o.Total > 0 {
		received = int64(float64(o.Total) * o.Progress / 100)
	}
	now := time.Now()
	var receivedCount int64
	if count, ok := received.(int64); ok {
		receivedCount = count
	}
	if next == "running" && w.requested == "" && canMeasureStall(o.NativeState) {
		if received != nil && s.samplesRace(w) {
			if err := recordRaceProgress(ctx, tx, w, now, receivedCount); err != nil {
				return err
			}
		}
		receiving := o.SpeedSource == "baidu_range_stream" && o.Speed != nil && *o.Speed > 0
		var last int64
		if err := tx.QueryRowContext(ctx, `UPDATE tasks SET progress_at=CASE WHEN ? > progress_high OR ?>received_high OR ? THEN ? ELSE COALESCE(progress_at,?) END,progress_high=max(progress_high,?),received_high=max(received_high,?) WHERE id=? AND attempt_id=? RETURNING progress_at`, o.Progress, receivedCount, receiving, now.Unix(), now.Unix(), o.Progress, receivedCount, w.id, w.attempt).Scan(&last); err != nil {
			return err
		}
		if now.Sub(time.Unix(last, 0)) >= stallTimeout {
			entered, err := s.startFailover(ctx, tx, w, o.JobID, "no_progress", nil, false)
			if err != nil {
				return err
			}
			if entered {
				return tx.Commit()
			}
		}
	}
	if (next == "failed" || next == "cancelled") && w.routed() && w.routingMode != routeSingle {
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET state='reconciling',reason='race_primary_failed',job_id=?,error_json=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling')`, o.JobID, diagnostic, w.id, w.attempt)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if next == "failed" {
		if handled, err := markRacePrimaryFailure(ctx, tx, w, o.JobID, diagnostic); handled || err != nil {
			if err != nil {
				return err
			}
			return tx.Commit()
		}
		entered, err := s.startFailover(ctx, tx, w, o.JobID, "native_failure", diagnostic, true)
		if err != nil {
			return err
		}
		if entered {
			return tx.Commit()
		}
		if c := s.surgeControl(); w.backend == "surge" && c != nil && viewFault(c.snapshot()) {
			// Surge can reach a terminal error before the fault drain timer.
			// Keep the logical task eligible after the old attempt is reclaimed.
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',job_id=?,cancel_ack=1,reason=?,error_json=?,updated_at=?,revision=revision+1
                WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling')`, o.JobID, surgeStopReason, diagnostic, now.Unix(), w.id, w.attempt); err != nil {
				return err
			}
			return tx.Commit()
		}
		// Delayed staging cleanup only carries an attempt ID. Persist the
		// preflight UUID and reclaim it before allowing a manual retry.
		if w.backend == "surge" && o.JobID != w.attempt {
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',job_id=?,reason=?,error_json=?,updated_at=?,revision=revision+1
				WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling')`, o.JobID, surgePreflightFailed, diagnostic, now.Unix(), w.id, w.attempt); err != nil {
				return err
			}
			return tx.Commit()
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET received_bytes=COALESCE(?,received_bytes),byte_total=COALESCE(?,byte_total),speed_bps=?,speed_source=?,sample_at=?,native_state=?,first_byte_at=CASE WHEN ?>0 THEN COALESCE(first_byte_at,?) ELSE first_byte_at END WHERE id=? AND attempt_id=?`, received, total, o.Speed, o.SpeedSource, time.Now().Unix(), o.NativeState, receivedCount, now.Unix(), w.id, w.attempt); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET job_id=?,state=CASE WHEN state='cancel_requested' THEN state ELSE ? END,reason=CASE reason WHEN 'race_resume_dispatch' THEN '' ELSE reason END,progress=?,finished_at=CASE WHEN ?='finalizing' THEN COALESCE(finished_at,?) ELSE finished_at END,reserved_bytes=CASE WHEN state='cancel_requested' THEN reserved_bytes WHEN ? IN ('failed','cancelled') THEN 0 ELSE reserved_bytes END,error_json=CASE WHEN state='cancel_requested' THEN error_json ELSE ? END,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state IN ('dispatching','running','reconciling','cancel_requested')`, o.JobID, next, o.Progress, next, time.Now().Unix(), next, diagnostic, time.Now().Unix(), w.id, w.attempt)
	if err != nil {
		return err
	}
	if next == "failed" || next == "cancelled" {
		if _, err := tx.ExecContext(ctx, `INSERT INTO staging_cleanup (backend,attempt_id,cleanup_after,staging_volume,staging_map) SELECT backend,attempt_id,?,staging_volume,staging_map FROM tasks WHERE id=? AND attempt_id=? AND state IN ('failed','cancelled') ON CONFLICT(attempt_id) DO NOTHING`, time.Now().Add(24*time.Hour).Unix(), w.id, w.attempt); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s Service) recordSubmitError(ctx context.Context, w work, err error) error {
	next := "reconciling"
	var notSent *downloaders.Unsubmitted
	if errors.As(err, &notSent) {
		next = "failed"
	}
	tx, updateErr := s.DB.BeginTx(ctx, nil)
	if updateErr != nil {
		return updateErr
	}
	defer tx.Rollback()
	if notSent != nil && w.routed() && w.routingMode != routeSingle {
		_, err := tx.ExecContext(ctx, `UPDATE tasks SET state='reconciling',reason='race_primary_failed',submit_started=0,error_json=?,revision=revision+1 WHERE id=? AND attempt_id=? AND state='dispatching'`, attemptDiagnostic(err, w), w.id, w.attempt)
		if err != nil {
			return err
		}
		return tx.Commit()
	}
	if notSent != nil {
		var issue *httpapi.Problem
		if w.backend == "surge" && s.surgeControl() != nil && errors.As(err, &issue) && issue.Code == "surge_unavailable" {
			// The proxy can lose readiness between reservation and the native fence.
			// Keep this logical task waiting for a functioning route.
			if handled, markErr := markRacePrimaryFailure(ctx, tx, w, "", attemptDiagnostic(err, w)); handled || markErr != nil {
				if markErr != nil {
					return markErr
				}
				return tx.Commit()
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET state='cancel_requested',cancel_ack=1,reason=?,revision=revision+1,updated_at=? WHERE id=? AND attempt_id=? AND state='dispatching'`, surgeStopReason, time.Now().Unix(), w.id, w.attempt); err != nil {
				return err
			}
			return tx.Commit()
		}
		if handled, err := markRacePrimaryFailure(ctx, tx, w, "", attemptDiagnostic(err, w)); handled || err != nil {
			if err != nil {
				return err
			}
			return tx.Commit()
		}
		entered, fallbackErr := s.startFailover(ctx, tx, w, "", "native_failure", attemptDiagnostic(err, w), true)
		if fallbackErr != nil {
			return fallbackErr
		}
		if entered {
			return tx.Commit()
		}
	}
	_, updateErr = tx.ExecContext(ctx, `UPDATE tasks SET state=CASE WHEN state='cancel_requested' THEN CASE WHEN ?='failed' THEN 'cancelled' ELSE state END ELSE ? END,reserved_bytes=CASE WHEN ?='failed' THEN 0 ELSE reserved_bytes END,error_json=?,updated_at=?,revision=revision+1 WHERE id=? AND attempt_id=?`, next, next, next, attemptDiagnostic(err, w), time.Now().Unix(), w.id, w.attempt)
	if updateErr != nil {
		return updateErr
	}
	if notSent != nil && notSent.Cleanup {
		if _, updateErr = tx.ExecContext(ctx, `INSERT INTO staging_cleanup(backend,attempt_id,cleanup_after,staging_volume,staging_map) VALUES(?,?,?,?,?) ON CONFLICT(attempt_id) DO NOTHING`, w.backend, w.attempt, time.Now().Unix(), stagingVolume(w.volume), w.mapping); updateErr != nil {
			return updateErr
		}
	}
	return tx.Commit()
}

func (s Service) recordDiagnostic(ctx context.Context, w work, err error) error {
	_, updateErr := s.DB.ExecContext(ctx, `UPDATE tasks SET error_json=?,updated_at=? WHERE id=? AND attempt_id=?`, attemptDiagnostic(err, w), time.Now().Unix(), w.id, w.attempt)
	return updateErr
}

func encodeDiagnostic(err error, id string) []byte {
	if err == nil {
		return nil
	}
	var p *httpapi.Problem
	if !errors.As(err, &p) {
		p = httpapi.NewProblem(502, "backend_unconfirmed", "Backend status is not confirmed")
		var errno syscall.Errno
		if errors.As(err, &errno) {
			p.Source, p.Code, p.RawMessage = "filesystem", uint64(errno), errno.Error()
		}
	}
	copy := *p
	copy.TaskID = id
	raw, _ := json.Marshal(&copy)
	return raw
}

func canMeasureStall(state string) bool {
	switch state {
	case "transferring", "waiting_transfer", "verifying", "fetching_link", "probing":
		return false
	default:
		return true
	}
}

func attemptDiagnostic(err error, w work) []byte {
	if err == nil || !w.routed() || w.routingMode == routePublic {
		return encodeDiagnostic(err, w.id)
	}
	var problem *httpapi.Problem
	if !errors.As(err, &problem) {
		return encodeDiagnostic(err, w.id)
	}
	safe := *problem
	safe.RawMessage = "Downloader did not complete the HTTP transfer"
	safe.UpstreamRequestID, safe.HitCode = nil, nil
	return encodeDiagnostic(&safe, w.id)
}
