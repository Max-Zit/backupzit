-- 0.78: the imported backups of a repository (found on storage) are named
-- to its agents on every backup, looked up by target (G3).
CREATE INDEX IF NOT EXISTS runs_imported ON runs(target_id) WHERE trigger = 'imported';
