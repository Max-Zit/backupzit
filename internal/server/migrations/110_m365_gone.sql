-- 0.84: accounts and sites of a Microsoft 365 job that are no longer in the
-- tenant. Their last state stays in every new backup until an administrator
-- removes it (removed_at).
CREATE TABLE m365_gone (
    job_id     BIGINT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    name       TEXT NOT NULL,
    since      TIMESTAMPTZ NOT NULL,
    noted_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    told       BOOLEAN NOT NULL DEFAULT false,
    removed_at TIMESTAMPTZ,
    removed_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (job_id, name)
);
