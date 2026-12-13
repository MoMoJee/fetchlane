CREATE TABLE race_progress_samples (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    attempt_id TEXT NOT NULL,
    observed_at INTEGER NOT NULL,
    received_bytes INTEGER NOT NULL CHECK(received_bytes>=0),
    PRIMARY KEY(task_id,attempt_id,observed_at)
) WITHOUT ROWID;

CREATE INDEX race_progress_sample_expiry ON race_progress_samples(observed_at);
