-- 0.86: backups of a removed agent the console is still deleting: after a
-- restart it goes on with them. Without this they stayed listed as restore
-- points although part of their data was gone.
CREATE TABLE repo_cleanups (
    id           BIGSERIAL PRIMARY KEY,
    agent        TEXT NOT NULL,
    target_id    BIGINT NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
    repo_url     TEXT NOT NULL,
    backups      TEXT NOT NULL,
    requested_by TEXT NOT NULL DEFAULT '',
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);
