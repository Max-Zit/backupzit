-- 0.81 (C10): the job a run was of once the job is deleted: N of the tag
-- job:N its backups carry on the storage (0: not known). So the log backups
-- that belong to a full database backup are found without the job.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS job_ref BIGINT NOT NULL DEFAULT 0;
