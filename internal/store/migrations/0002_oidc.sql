CREATE TABLE oidc_pending (
    digest BLOB PRIMARY KEY,
    data BLOB NOT NULL,
    expires_at INTEGER NOT NULL
);
