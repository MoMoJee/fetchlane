ALTER TABLE tasks ADD COLUMN routing_mode TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN effective_url TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN source_etag TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN source_modified TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN source_media_type TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN source_filename TEXT NOT NULL DEFAULT '';
ALTER TABLE task_races RENAME TO task_races_previous;
CREATE TABLE task_races (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    attempt_id TEXT PRIMARY KEY,
    backend TEXT NOT NULL,
    job_id TEXT NOT NULL DEFAULT '',
    phase TEXT NOT NULL CHECK(phase IN ('dispatching','running','reconciling','complete','standby','stopping','stopped','failed')),
    saved_state TEXT NOT NULL DEFAULT '',
    submit_started INTEGER NOT NULL DEFAULT 0,
    cancel_ack INTEGER NOT NULL DEFAULT 0,
    staging_volume TEXT NOT NULL,
    staging_map TEXT NOT NULL,
    reserved_bytes INTEGER NOT NULL CHECK(reserved_bytes>=0),
    started_at INTEGER NOT NULL,
    first_byte_at INTEGER,
    completed_at INTEGER,
    received_bytes INTEGER NOT NULL DEFAULT 0,
    speed_bps INTEGER,
    error_json BLOB,
    surge_node_id TEXT NOT NULL DEFAULT '',
    total_bytes INTEGER,
    sample_at INTEGER,
    attempted INTEGER NOT NULL DEFAULT 0,
    stop_reason TEXT NOT NULL DEFAULT ''
);
INSERT INTO task_races(task_id,attempt_id,backend,job_id,phase,saved_state,submit_started,cancel_ack,staging_volume,staging_map,reserved_bytes,started_at,first_byte_at,completed_at,received_bytes,speed_bps,error_json,surge_node_id,attempted)
SELECT task_id,attempt_id,backend,job_id,phase,saved_state,submit_started,cancel_ack,staging_volume,staging_map,reserved_bytes,started_at,first_byte_at,completed_at,received_bytes,speed_bps,error_json,surge_node_id,job_id<>'' FROM task_races_previous;
DROP TABLE task_races_previous;
CREATE INDEX task_races_active ON task_races(phase, backend);
CREATE INDEX task_races_task ON task_races(task_id,started_at);
CREATE TABLE task_route_stops (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    backend TEXT NOT NULL,
    attempt_id TEXT NOT NULL,
    PRIMARY KEY(task_id, backend)
);
CREATE TABLE task_route_decisions (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    backend TEXT NOT NULL,
    reason TEXT NOT NULL,
    PRIMARY KEY(task_id, backend)
);
CREATE INDEX task_effective_source ON tasks(source_host, backend, effective_url) WHERE effective_url<>'';
