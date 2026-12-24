-- 0.81 (K1, C1, C14): what a backup or a copy holds, kept with the run, so
-- that it can be restored once its job is gone or was changed. source_kind
-- is the kind of the job backed up (for a copy: of the source job), empty
-- when not known. source_ref is the share of a NAS backup or the tenant of a
-- Microsoft 365 backup, empty when not known.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS source_kind TEXT NOT NULL DEFAULT '';
ALTER TABLE runs ADD COLUMN IF NOT EXISTS source_ref TEXT NOT NULL DEFAULT '';

-- The kind and the source of a job never change, so the jobs that are still
-- there tell them for their older runs too.
UPDATE runs r SET source_kind = COALESCE(s.kind, j.kind)
FROM jobs j LEFT JOIN jobs s ON s.id = j.source_job_id
WHERE r.job_id = j.id AND (r.snapshot_id <> '' OR r.status IN ('queued', 'running')) AND COALESCE(s.kind, j.kind) <> 'copy'
  AND r.kind IN ('backup', 'image-backup', 'vm-backup', 'system-backup', 'sql-backup', 'copy');

-- Without a job: the folder of a tenant names Microsoft 365 (folders of
-- agents have a "_" in their name).
UPDATE runs SET source_kind = 'm365'
WHERE source_kind = '' AND snapshot_id <> '' AND kind IN ('backup', 'copy')
  AND regexp_replace(rtrim(split_part(repo_url, '?', 1), '/'), '^.*/', '') ~ '^m365-[^_]+$';

-- A NAS job's folders are relative to the share (none: all of it); those
-- found on storage have the path below the agent's mount folder or the UNC
-- path. Other files backups name full paths.
UPDATE runs SET source_kind = 'nas'
WHERE source_kind = '' AND snapshot_id <> '' AND kind = 'backup'
  AND (NOT EXISTS (SELECT 1 FROM unnest(paths) p WHERE p ~ '^([/\\{%*~]|[A-Za-z]:)')
    OR EXISTS (SELECT 1 FROM unnest(paths) p WHERE p LIKE '/mnt/backupzit-nas/%' OR left(p, 2) = '\\'));

-- The tenant: the job's, unless it was changed since (then its folder is
-- another one); else the one the folder or the imported history names.
UPDATE runs r SET source_ref = lower(COALESCE(s.options, j.options)->>'m365_tenant')
FROM jobs j LEFT JOIN jobs s ON s.id = j.source_job_id
WHERE r.job_id = j.id AND r.source_kind = 'm365' AND COALESCE(s.options, j.options)->>'m365_tenant' <> ''
  AND regexp_replace(rtrim(split_part(r.repo_url, '?', 1), '/'), '^.*/', '') = 'm365-' || replace(lower(COALESCE(s.options, j.options)->>'m365_tenant'), '.', '-');
UPDATE runs SET source_ref = substr(regexp_replace(rtrim(split_part(repo_url, '?', 1), '/'), '^.*/', ''), 6)
WHERE source_kind = 'm365' AND source_ref = ''
  AND regexp_replace(rtrim(split_part(repo_url, '?', 1), '/'), '^.*/', '') ~ '^m365-[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$';
UPDATE runs r SET source_ref = substr(lower(a.hostname), 6)
FROM agents a
WHERE a.id = r.agent_id AND r.source_kind = 'm365' AND r.source_ref = '' AND lower(a.hostname) LIKE 'm365-%'
  AND regexp_replace(rtrim(split_part(r.repo_url, '?', 1), '/'), '^.*/', '') = replace(lower(a.hostname), '.', '-');
