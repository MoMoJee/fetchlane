CREATE TABLE tasks (
 id TEXT PRIMARY KEY, owner_id TEXT NOT NULL REFERENCES users(id), source_json BLOB NOT NULL,
 requested_backend TEXT NOT NULL DEFAULT '', backend TEXT NOT NULL DEFAULT '', job_id TEXT NOT NULL DEFAULT '',
 attempt_id TEXT NOT NULL, state TEXT NOT NULL, progress REAL NOT NULL DEFAULT 0,
 created_at INTEGER NOT NULL, updated_at INTEGER NOT NULL, revision INTEGER NOT NULL DEFAULT 1,
 error_json BLOB, cancel_ack INTEGER NOT NULL DEFAULT 0,
 CHECK(state IN ('queued','dispatching','running','reconciling','finalizing','ready','failed','cancel_requested','cancelled'))
);
CREATE INDEX tasks_owner ON tasks(owner_id, created_at DESC, id DESC);
CREATE INDEX tasks_state ON tasks(state, created_at, id);
CREATE UNIQUE INDEX tasks_backend_job ON tasks(backend,job_id) WHERE job_id<>'';
CREATE TABLE task_idempotency (
 owner_id TEXT NOT NULL REFERENCES users(id), operation TEXT NOT NULL, key TEXT NOT NULL, digest TEXT NOT NULL,
 task_id TEXT NOT NULL REFERENCES tasks(id), PRIMARY KEY(owner_id,operation,key)
);
CREATE TABLE files (
 id TEXT PRIMARY KEY, owner_id TEXT NOT NULL REFERENCES users(id), task_id TEXT NOT NULL REFERENCES tasks(id),
 name TEXT NOT NULL, relative_path TEXT NOT NULL UNIQUE, bytes INTEGER NOT NULL CHECK(bytes >= 0), sha256 TEXT NOT NULL,
 created_at INTEGER NOT NULL, last_access INTEGER NOT NULL, UNIQUE(task_id,name)
);
CREATE INDEX files_owner ON files(owner_id,created_at DESC,id DESC);
