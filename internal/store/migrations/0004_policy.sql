CREATE TABLE user_policies (
 user_id TEXT PRIMARY KEY REFERENCES users(id),
 quota_bytes INTEGER NOT NULL CHECK(quota_bytes > 0),
 max_running INTEGER NOT NULL CHECK(max_running > 0),
 priority INTEGER NOT NULL DEFAULT 0,
 downloaders_json TEXT,
 version INTEGER NOT NULL DEFAULT 1
);
