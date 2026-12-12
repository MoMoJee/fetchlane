ALTER TABLE tasks ADD COLUMN options_json BLOB NOT NULL DEFAULT '{}';
CREATE INDEX tasks_backend_exploration ON tasks(backend,source_host,started_at);
ALTER TABLE tasks ADD COLUMN submit_started INTEGER NOT NULL DEFAULT 0 CHECK(submit_started IN (0,1));
UPDATE tasks SET submit_started=1 WHERE backend='xunlei' AND state IN ('dispatching','reconciling','running','cancel_requested','finalizing');
