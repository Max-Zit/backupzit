-- 0.89 (#231): what a suspicious backup of a job does: '' pauses its retention,
-- 'warn' only tells people, 'off' is not checked. files_accepted are the numbers
-- of new, changed and missing files an administrator accepted as usual.
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS anomaly_mode TEXT NOT NULL DEFAULT '' CHECK (anomaly_mode IN ('', 'warn', 'off'));
ALTER TABLE runs ADD COLUMN IF NOT EXISTS files_accepted JSONB;
-- The dashboard names suspicious backups nobody has reviewed. Those of jobs
-- deleted long ago had no page to review them on.
UPDATE runs SET anomaly_ack=true WHERE job_id IS NULL AND anomaly<>'' AND NOT anomaly_ack AND (expired OR finished_at < now() - interval '30 days');
