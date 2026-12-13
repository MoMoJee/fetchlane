ALTER TABLE tasks ADD COLUMN first_byte_at INTEGER;

CREATE TABLE task_races (
    task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
    attempt_id TEXT NOT NULL UNIQUE,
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
    error_json BLOB
);

CREATE INDEX task_races_active ON task_races(phase, backend);
