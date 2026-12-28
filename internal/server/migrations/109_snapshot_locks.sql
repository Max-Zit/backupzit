-- 0.84: restore points somebody locked (#212): nothing removes them until they
-- are unlocked. A backup split over several proxies or a database backup with
-- its logs has several snapshots under one lock (lead: its first row).
CREATE TABLE snapshot_locks (
    id           BIGSERIAL PRIMARY KEY,
    lead         BIGINT NOT NULL DEFAULT 0,
    run_id       BIGINT NOT NULL,
    target_id    BIGINT NOT NULL REFERENCES storage_targets(id),
    repo_url     TEXT NOT NULL,
    snapshot_id  TEXT NOT NULL,
    reason       TEXT NOT NULL DEFAULT '',
    locked_by    TEXT NOT NULL,
    locked_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    until        TIMESTAMPTZ,
    -- immutable storage: when the console last extended its protection
    extended_at  TIMESTAMPTZ,
    extend_error TEXT NOT NULL DEFAULT '',
    -- the restore point went all the same (deleted by somebody else)
    lost_at      TIMESTAMPTZ
);
CREATE INDEX snapshot_locks_place ON snapshot_locks (target_id, repo_url, snapshot_id);
CREATE INDEX snapshot_locks_lead ON snapshot_locks (lead);
