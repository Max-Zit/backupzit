-- 0.89 (#231): what a suspicious backup of a job does: '' pauses its retention,
-- 'warn' only tells people, 'off' is not checked. files_accepted are the numbers
-- of new, changed and missing files an administrator accepted as usual.
ALTER TABLE jobs ADD COLUMN IF NOT EXISTS anomaly_mode TEXT NOT NULL DEFAULT '' CHECK (anomaly_mode IN ('', 'warn', 'off'));
ALTER TABLE runs ADD COLUMN IF NOT EXISTS files_accepted JSONB;
