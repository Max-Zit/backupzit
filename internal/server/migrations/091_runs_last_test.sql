-- 0.79: the newest restore test of every job (last_test in GET
-- /api/v1/jobs, polled by FullZit) without reading the whole run history.
-- Partial and only ever speeds reads up; an older console ignores it.
-- Migrations run in a transaction, so not CONCURRENTLY: the runs of one
-- kind are few next to all runs, the build is short.
CREATE INDEX IF NOT EXISTS runs_last_test ON runs(job_id, finished_at DESC) WHERE kind = 'verify' AND finished_at IS NOT NULL;
