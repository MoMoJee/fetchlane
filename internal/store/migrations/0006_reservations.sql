ALTER TABLE tasks ADD COLUMN reserved_bytes INTEGER NOT NULL DEFAULT 0 CHECK(reserved_bytes >= 0);
ALTER TABLE tasks ADD COLUMN reason TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN source_host TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN started_at INTEGER;
ALTER TABLE tasks ADD COLUMN finished_at INTEGER;
ALTER TABLE tasks ADD COLUMN result_bytes INTEGER NOT NULL DEFAULT 0 CHECK(result_bytes >= 0);
CREATE INDEX tasks_backend_history ON tasks(backend,source_host,finished_at DESC) WHERE state='ready';
