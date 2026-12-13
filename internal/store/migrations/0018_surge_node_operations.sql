CREATE TABLE surge_node_operations (
    id TEXT PRIMARY KEY,
    actor_id TEXT NOT NULL DEFAULT '',
    mode TEXT NOT NULL CHECK(mode IN ('manual','failover')),
    target_node_id TEXT NOT NULL DEFAULT '',
    previous_node_id TEXT NOT NULL DEFAULT '',
    actual_node_id TEXT NOT NULL DEFAULT '',
    restore_node_id TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK(state IN ('draining','authorized','succeeded','restored','failed')),
    reason TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    authorized_at INTEGER,
    finished_at INTEGER
);

CREATE UNIQUE INDEX surge_single_operation ON surge_node_operations ((1))
    WHERE state IN ('draining','authorized');
ALTER TABLE tasks ADD COLUMN surge_node_id TEXT NOT NULL DEFAULT '';
ALTER TABLE task_races ADD COLUMN surge_node_id TEXT NOT NULL DEFAULT '';
ALTER TABLE task_failovers ADD COLUMN previous_surge_node_id TEXT NOT NULL DEFAULT '';
