-- Repositories without restore points that the console deleted on the
-- storage (#130 V4): the Storage page no longer lists them, unless a later
-- backup wrote to the same location again.
CREATE TABLE repo_deletions (
    target_id  BIGINT NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
    repo_url   TEXT NOT NULL,
    deleted_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    deleted_by TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (target_id, repo_url)
);
