-- 0.82: warn when the backups on a storage target take more than this many
-- bytes (0: no warning). Only a warning; nothing is stopped or deleted.
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS warn_bytes BIGINT NOT NULL DEFAULT 0;
