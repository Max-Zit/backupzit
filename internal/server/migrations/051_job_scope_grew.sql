-- When a job was last edited to back up more (0.65, #111): a folder, VM,
-- database, user or disk added, or an exclusion removed. Until the job's
-- next backup has finished, the ransomware check does not count the new
-- data and the new files of that backup (anomaly.Options.ScopeGrew).
ALTER TABLE jobs ADD COLUMN scope_grew_at TIMESTAMPTZ;
