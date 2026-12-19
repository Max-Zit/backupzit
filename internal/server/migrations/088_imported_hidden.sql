-- 0.78: the imported backups of a repository (found on storage) are named
-- to its agents on every backup, looked up by target (G3).
CREATE INDEX IF NOT EXISTS runs_imported ON runs(target_id) WHERE trigger = 'imported';
-- A restore point deleted in the console on immutable storage (hardened
-- repository, S3 Object Lock) stays there, hidden, until its lock ends
-- (B2): the earliest end the console can tell, for its run page. NULL for
-- every other restore point.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS hidden_until TIMESTAMPTZ;
