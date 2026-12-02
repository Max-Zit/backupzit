-- The jobs of a removed agent whose backups are kept, so that connecting
-- its backups to the reinstalled computer's agent brings the jobs back too
-- (#110): each entry {"job": <row>, "runs": [<ids of its runs>]}.
ALTER TABLE agents ADD COLUMN removed_jobs JSONB;
