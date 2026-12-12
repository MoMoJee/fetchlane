ALTER TABLE tasks ADD COLUMN progress_at INTEGER;
ALTER TABLE tasks ADD COLUMN progress_high REAL NOT NULL DEFAULT 0;
ALTER TABLE tasks ADD COLUMN received_high INTEGER NOT NULL DEFAULT 0;
CREATE TABLE task_failovers (
 task_id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE,
 previous_attempt_id TEXT NOT NULL,
 previous_backend TEXT NOT NULL,
 previous_selection_reason TEXT NOT NULL,
 protocol TEXT NOT NULL,
 source_host TEXT NOT NULL,
 cause TEXT NOT NULL CHECK(cause IN ('native_failure','no_progress')),
 error_json BLOB,
 state TEXT NOT NULL CHECK(state IN ('stopping','requeued','aborted')),
 replacement_attempt_id TEXT,
 created_at INTEGER NOT NULL
);
CREATE INDEX task_failovers_backend_history ON task_failovers(previous_backend,protocol,created_at);
