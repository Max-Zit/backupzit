-- 0.84: a FullZit connection may restore single files into a new folder, if
-- the administrator allowed it: beside the original, and with a right of its
-- own on another computer. restore_ask: an administrator approves each restore.
ALTER TABLE api_tokens ADD COLUMN restore_files BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE api_tokens ADD COLUMN restore_other BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE api_tokens ADD COLUMN restore_ask   BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE fullzit_connect_codes ADD COLUMN restore_files BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE fullzit_connect_codes ADD COLUMN restore_other BOOLEAN NOT NULL DEFAULT false;
ALTER TABLE fullzit_connect_codes ADD COLUMN restore_ask   BOOLEAN NOT NULL DEFAULT true;
-- '' = no new folder; 'beside' or 'elsewhere'.
ALTER TABLE runs ADD COLUMN restore_new TEXT NOT NULL DEFAULT '';
-- What was asked for, for the limits and the Idempotency-Key.
CREATE TABLE file_restores (
    id            BIGSERIAL PRIMARY KEY,
    connection_id BIGINT NOT NULL,
    idem_key      TEXT NOT NULL DEFAULT '',
    request       TEXT NOT NULL,
    run_id        BIGINT,
    approval_id   BIGINT,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX file_restores_connection ON file_restores (connection_id, created_at);
-- From which computer to which other one files may go for some days.
CREATE TABLE restore_pairs (
    connection_id BIGINT NOT NULL,
    from_agent    BIGINT NOT NULL,
    to_agent      BIGINT NOT NULL,
    approved_by   TEXT NOT NULL,
    expires_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (connection_id, from_agent, to_agent)
);
