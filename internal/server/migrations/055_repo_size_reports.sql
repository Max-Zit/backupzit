-- The size of a repository after the console itself deleted restore points
-- in it (#127): the Storage page then shows the space after the deletion
-- instead of the size the last backup reported.
CREATE TABLE repo_size_reports (
    id         BIGSERIAL PRIMARY KEY,
    target_id  BIGINT NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
    repo_url   TEXT NOT NULL,
    at         TIMESTAMPTZ NOT NULL DEFAULT now(),
    bytes      BIGINT NOT NULL
);
CREATE INDEX repo_size_reports_target ON repo_size_reports (target_id, at);
