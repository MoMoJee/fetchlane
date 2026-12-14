ALTER TABLE files ADD COLUMN retrieved_at INTEGER;
CREATE TABLE delivery_runs (
 task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
 round INTEGER NOT NULL, start_ms INTEGER NOT NULL, sample TEXT, result TEXT,
 PRIMARY KEY(task_id,round)
);
CREATE TABLE route_samples (
 attempt TEXT PRIMARY KEY, task_id TEXT NOT NULL, round INTEGER NOT NULL,
 owner TEXT NOT NULL, host TEXT NOT NULL, protocol TEXT NOT NULL, large INTEGER NOT NULL,
 backend TEXT NOT NULL, node TEXT NOT NULL, outcome TEXT NOT NULL,
 stamp INTEGER NOT NULL, elapsed INTEGER NOT NULL, bytes INTEGER NOT NULL,
 first_sec INTEGER, snapshot TEXT
);
CREATE INDEX route_history ON route_samples(host,protocol,backend,node,large,stamp DESC);
CREATE INDEX route_round ON route_samples(task_id,round);
CREATE TABLE pressure_removals (
 file_id TEXT PRIMARY KEY, owner TEXT NOT NULL, task_id TEXT NOT NULL,
 bytes INTEGER NOT NULL, reason TEXT NOT NULL, stamp INTEGER NOT NULL, original INTEGER NOT NULL, done INTEGER NOT NULL DEFAULT 0
);
CREATE TRIGGER pressure_done AFTER DELETE ON file_cleanup
WHEN EXISTS(SELECT 1 FROM pressure_removals WHERE file_id=OLD.file_id)
BEGIN
 UPDATE pressure_removals SET done=1 WHERE file_id=OLD.file_id;
 INSERT INTO audit_events(action,subject_id,created_at,detail_json)
 SELECT 'pressure_removed',file_id,unixepoch(),json_object('bytes',bytes,'reason',reason) FROM pressure_removals WHERE file_id=OLD.file_id;
END;
CREATE INDEX pressure_task ON pressure_removals(task_id);
CREATE INDEX pressure_pending ON pressure_removals(done,stamp);
CREATE TRIGGER delivery_dispatch AFTER UPDATE OF state ON tasks
WHEN NEW.state='dispatching' AND OLD.state='queued'
BEGIN
 INSERT OR IGNORE INTO delivery_runs(task_id,round,start_ms) VALUES(NEW.id,NEW.retries,CAST(unixepoch('subsec')*1000 AS INTEGER));
END;
CREATE VIEW route_observations AS
SELECT id task_id,retries round,owner_id owner,source_host host,attempt_id attempt,backend,surge_node_id node,
 started_at,first_byte_at,coalesce(received_bytes,0) bytes,speed_bps,coalesce(byte_total,source_bytes) total FROM tasks
UNION ALL
SELECT t.id,t.retries,t.owner_id,t.source_host,r.attempt_id,r.backend,r.surge_node_id,r.started_at,r.first_byte_at,
 r.received_bytes,r.speed_bps,coalesce(r.total_bytes,t.source_bytes) FROM task_races r JOIN tasks t ON t.id=r.task_id WHERE r.reserved_bytes>0;
CREATE TRIGGER route_feedback AFTER INSERT ON task_route_stops
BEGIN
 INSERT OR IGNORE INTO route_samples
 SELECT attempt,task_id,round,owner,host,'http',total>=1073741824,backend,node,'manual',unixepoch(),
 max(1,unixepoch()-started_at),bytes,first_byte_at-started_at,
 (SELECT json_group_array(json_object('backend',backend,'rate',speed_bps,'received',bytes,'total',total,'age',unixepoch()-started_at)) FROM route_observations WHERE task_id=NEW.task_id)
 FROM route_observations WHERE task_id=NEW.task_id AND attempt=NEW.attempt_id;
END;
CREATE TRIGGER route_finished AFTER UPDATE OF phase ON task_races
WHEN NEW.phase IN ('stopped','failed') AND OLD.phase<>NEW.phase AND NEW.submit_started=1
BEGIN
 INSERT OR IGNORE INTO route_samples
 SELECT NEW.attempt_id,id,retries,owner_id,source_host,'http',coalesce(NEW.total_bytes,source_bytes,0)>=1073741824,
 NEW.backend,NEW.surge_node_id,NEW.phase,unixepoch(),max(1,coalesce(NEW.completed_at,unixepoch())-NEW.started_at),
 NEW.received_bytes,NEW.first_byte_at-NEW.started_at,NULL FROM tasks WHERE id=NEW.task_id;
END;
CREATE VIEW completed_routes AS
SELECT attempt_id attempt,id task_id,retries round,owner_id owner,source_host host,
 CASE WHEN torrent_magnet<>'' OR lower(json_extract(source_json,'$.url')) LIKE 'magnet:%' THEN 'public_bt'
 WHEN lower(json_extract(source_json,'$.url')) LIKE 'http%' THEN 'http' ELSE json_extract(source_json,'$.kind') END protocol,
 result_bytes>=1073741824 large,backend,surge_node_id node,'ready' outcome,finished_at stamp,
 max(1,finished_at-started_at) elapsed,result_bytes bytes,first_byte_at-started_at first_sec,NULL snapshot
 FROM tasks WHERE state='ready' AND started_at IS NOT NULL AND finished_at IS NOT NULL AND result_bytes>0;
INSERT OR IGNORE INTO route_samples SELECT * FROM completed_routes;
CREATE TRIGGER learned_delivery AFTER UPDATE OF state ON tasks WHEN NEW.state='ready'
BEGIN
 INSERT OR IGNORE INTO route_samples SELECT * FROM completed_routes WHERE task_id=NEW.id;
END;
CREATE INDEX route_host_summary ON route_samples(host,stamp);

-- Only public BT has a reliable historical baseline and no HTTP probe requirement.
INSERT INTO delivery_runs(task_id,round,start_ms,result)
SELECT t.id,t.retries,t.started_at*1000,json_object('method','standard','actual_ms',(t.finished_at-t.started_at)*1000,
 'baseline_ms',t.result_bytes/30000,'saved_ms',max(0,t.result_bytes/30000-(t.finished_at-t.started_at)*1000),
 'backend',t.backend,'bytes',t.result_bytes,'version',1)
FROM tasks t JOIN completed_routes c ON c.task_id=t.id
WHERE c.protocol='public_bt' AND t.backend IN ('aria2','xunlei') AND t.finished_at>t.started_at
AND NOT EXISTS(SELECT 1 FROM task_failovers WHERE task_id=t.id)
AND NOT EXISTS(SELECT 1 FROM task_races WHERE task_id=t.id);
