-- 0.88: application permissions of the app of a Microsoft 365 job that do more
-- than read. client is the app they were seen on; told are those a backup run
-- has warned about already.
CREATE TABLE m365_rights (
    job_id   BIGINT PRIMARY KEY REFERENCES jobs(id) ON DELETE CASCADE,
    client   TEXT NOT NULL,
    rights   TEXT[] NOT NULL,
    told     TEXT[] NOT NULL DEFAULT '{}',
    noted_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
