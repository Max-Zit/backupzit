-- Job templates (0.79): the settings of a job without its agent, saved by an
-- administrator. An API token with may_create_jobs makes jobs only from
-- these, for one agent each (FullZit); it chooses nothing else.
CREATE TABLE job_templates (
    id          BIGSERIAL PRIMARY KEY,
    name        TEXT NOT NULL,
    description TEXT NOT NULL DEFAULT '',
    kind        TEXT NOT NULL,
    target_id   BIGINT NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
    paths       TEXT[] NOT NULL DEFAULT '{}',
    excludes    TEXT[] NOT NULL DEFAULT '{}',
    schedule    TEXT NOT NULL DEFAULT '',
    retention   JSONB NOT NULL DEFAULT '{}',
    options     JSONB NOT NULL DEFAULT '{}',
    created_by  TEXT NOT NULL DEFAULT '',
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- An agent gets at most one job from a template.
ALTER TABLE jobs ADD COLUMN template_id BIGINT REFERENCES job_templates(id) ON DELETE SET NULL;
CREATE UNIQUE INDEX jobs_one_per_template ON jobs (agent_id, template_id) WHERE template_id IS NOT NULL;

-- Off by default: only an administrator turns it on, when creating a token.
ALTER TABLE api_tokens ADD COLUMN may_create_jobs BOOLEAN NOT NULL DEFAULT false;

-- Jobs requested through the API: the daily limit per token and the
-- answer to a repeated request with the same Idempotency-Key.
CREATE TABLE api_job_requests (
    id          BIGSERIAL PRIMARY KEY,
    token_id    BIGINT NOT NULL REFERENCES api_tokens(id) ON DELETE CASCADE,
    idem_key    TEXT NOT NULL DEFAULT '',
    template_id BIGINT NOT NULL,
    agent_id    BIGINT NOT NULL,
    name        TEXT NOT NULL,
    job_id      BIGINT,
    approval_id BIGINT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX api_job_requests_token ON api_job_requests (token_id, created_at);
CREATE INDEX api_job_requests_key ON api_job_requests (token_id, idem_key) WHERE idem_key <> '';
