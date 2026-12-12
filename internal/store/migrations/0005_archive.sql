CREATE TABLE archives (
 id TEXT PRIMARY KEY, owner_id TEXT NOT NULL REFERENCES users(id),
 state TEXT NOT NULL CHECK(state IN ('queued','running','ready','failed','cancelled')),
 key TEXT NOT NULL, digest TEXT NOT NULL, destination_id TEXT REFERENCES files(id) ON DELETE SET NULL,
 created_at INTEGER NOT NULL, error_json BLOB, UNIQUE(owner_id,key)
);
CREATE TABLE archive_inputs (
 archive_id TEXT NOT NULL REFERENCES archives(id) ON DELETE CASCADE,
 file_id TEXT NOT NULL, position INTEGER NOT NULL, PRIMARY KEY(archive_id,file_id)
);
ALTER TABLE files ADD COLUMN archive_id TEXT;
