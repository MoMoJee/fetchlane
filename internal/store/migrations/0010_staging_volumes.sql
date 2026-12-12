ALTER TABLE tasks ADD COLUMN source_bytes INTEGER NOT NULL DEFAULT -1 CHECK(source_bytes >= -1);
ALTER TABLE tasks ADD COLUMN staging_volume TEXT NOT NULL DEFAULT 'ssd' CHECK(staging_volume IN ('ssd','raid'));
ALTER TABLE tasks ADD COLUMN staging_map TEXT NOT NULL DEFAULT '';
ALTER TABLE staging_cleanup ADD COLUMN staging_volume TEXT NOT NULL DEFAULT 'ssd' CHECK(staging_volume IN ('ssd','raid'));
ALTER TABLE staging_cleanup ADD COLUMN staging_map TEXT NOT NULL DEFAULT '';
