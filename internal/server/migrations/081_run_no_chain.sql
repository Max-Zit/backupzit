-- A backup started by hand with "Run this job only" does not start the jobs
-- chained after its job when it finishes (#165). Older runs keep false:
-- they chained as before.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS no_chain BOOLEAN NOT NULL DEFAULT false;
