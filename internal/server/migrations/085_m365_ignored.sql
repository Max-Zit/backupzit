-- Single Microsoft 365 items a job skips because they fail on every run
-- (#182): added from a run's warnings, removed on the job's edit page. The
-- key is the item's path in lower case (as the agent compares it), the
-- label the path as reported, clipped.
CREATE TABLE IF NOT EXISTS m365_ignored (
    job_id   BIGINT NOT NULL REFERENCES jobs(id) ON DELETE CASCADE,
    item_key TEXT NOT NULL,
    label    TEXT NOT NULL DEFAULT '',
    added_by TEXT NOT NULL DEFAULT '',
    added_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (job_id, item_key)
);
