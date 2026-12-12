CREATE TABLE metric_minutes (
 minute INTEGER NOT NULL, series TEXT NOT NULL, source TEXT NOT NULL,
 samples INTEGER NOT NULL, total REAL NOT NULL, peak REAL NOT NULL,
 PRIMARY KEY (minute,series)
) WITHOUT ROWID;
CREATE TABLE backend_policies (
 backend TEXT PRIMARY KEY, slots INTEGER NOT NULL CHECK(slots BETWEEN 1 AND 1024)
);
ALTER TABLE audit_events ADD COLUMN detail_json TEXT;
ALTER TABLE tasks ADD COLUMN selection_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN retries INTEGER NOT NULL DEFAULT 0;
CREATE INDEX tasks_admin_state ON tasks(state,created_at,id);
CREATE INDEX tasks_admin_backend ON tasks(backend,created_at,id);
CREATE TABLE file_cleanup (
 relative_path TEXT PRIMARY KEY, file_id TEXT NOT NULL
);
ALTER TABLE api_tokens ADD COLUMN scopes TEXT;
ALTER TABLE api_tokens ADD COLUMN issued_by TEXT;
ALTER TABLE api_tokens ADD COLUMN last_used_at INTEGER;
ALTER TABLE tasks ADD COLUMN torrent_magnet TEXT NOT NULL DEFAULT '';
