-- 0.81 (C9): the reports and the figures of the last 24 hours count runs by
-- when they finished.
CREATE INDEX IF NOT EXISTS runs_finished ON runs(finished_at) WHERE finished_at IS NOT NULL;
