-- 0.83: several authenticator apps and security keys per account. The apps in
-- use move over; users.totp_enabled still says that two-factor sign-in is on.
-- users.totp_secret keeps the oldest app (the store follows changes), so that
-- a console set back to an older version still finds one that is in use.
CREATE TABLE user_factors (
    id           BIGSERIAL PRIMARY KEY,
    user_id      BIGINT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    kind         TEXT NOT NULL CHECK (kind IN ('app', 'key')),
    name         TEXT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    -- app: the sealed secret and the last accepted time step
    secret       TEXT NOT NULL DEFAULT '',
    last_step    BIGINT NOT NULL DEFAULT 0,
    -- key: WebAuthn credential, bound to the host name rp_id
    rp_id        TEXT NOT NULL DEFAULT '',
    cred_id      TEXT NOT NULL DEFAULT '',
    public_key   BYTEA,
    alg          INT NOT NULL DEFAULT 0,
    sign_count   BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX user_factors_user ON user_factors (user_id, id);
CREATE UNIQUE INDEX user_factors_cred ON user_factors (cred_id) WHERE kind = 'key';
INSERT INTO user_factors (user_id, kind, name, created_at, secret, last_step)
    SELECT id, 'app', '', now(), totp_secret, totp_last_step FROM users WHERE totp_enabled AND totp_secret <> '';
-- An app that is being set up, not confirmed yet.
ALTER TABLE users ADD COLUMN totp_pending TEXT NOT NULL DEFAULT '';
UPDATE users SET totp_pending = totp_secret, totp_secret = '' WHERE NOT totp_enabled;
