-- 0.80: API tokens with a narrow right, and the one-click connection of
-- FullZit (CONNECT v1).

-- '' = the token may do what its role allows, as before. 'actions' = it reads
-- like a viewer and may run, test, check, enable and disable jobs, nothing
-- else (tokenscope.go).
ALTER TABLE api_tokens ADD COLUMN scope TEXT NOT NULL DEFAULT '';

-- A connected FullZit, known by the origin of its address. It lives as long
-- as its token for reading: whatever deletes that token (the approver is
-- deleted or disabled, their password was reset, someone revoked it) ends the
-- connection, and with it the token for actions.
CREATE TABLE fullzit_connections (
    id            BIGSERIAL PRIMARY KEY,
    origin        TEXT NOT NULL UNIQUE,
    read_token_id BIGINT NOT NULL UNIQUE REFERENCES api_tokens(id) ON DELETE CASCADE,
    last_code_id  BIGINT NOT NULL,
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);
-- No foreign key: with the one above it would be a cycle, and the console
-- backup loads the tables one after the other. A token whose connection is
-- gone is refused (tokenUser) and deleted with it (connectstore.go).
ALTER TABLE api_tokens ADD COLUMN connection_id BIGINT;
CREATE INDEX api_tokens_connection ON api_tokens (connection_id) WHERE connection_id IS NOT NULL;

-- What an administrator allowed, until FullZit exchanges the code (2 minutes,
-- once). Only the hash of the code is kept. Used rows stay a while, so that a
-- second use is noticed.
CREATE TABLE fullzit_connect_codes (
    id            BIGSERIAL PRIMARY KEY,
    code_hash     BYTEA NOT NULL UNIQUE,
    user_id       BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    origin        TEXT NOT NULL,
    redirect_uri  TEXT NOT NULL,
    challenge     TEXT NOT NULL,
    actions       BOOLEAN NOT NULL,
    create_jobs   BOOLEAN NOT NULL,
    connection_id BIGINT REFERENCES fullzit_connections(id) ON DELETE SET NULL,
    expires_at    TIMESTAMPTZ NOT NULL,
    used_at       TIMESTAMPTZ
);
