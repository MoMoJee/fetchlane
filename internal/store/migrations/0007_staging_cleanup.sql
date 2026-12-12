CREATE TABLE staging_cleanup (
 backend TEXT NOT NULL,
 attempt_id TEXT NOT NULL PRIMARY KEY,
 cleanup_after INTEGER NOT NULL
);
