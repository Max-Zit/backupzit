-- 0.86: when the session was confirmed by signing in at the identity provider
-- again (single sign-on users have no password here to confirm with).
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS confirmed_at TIMESTAMPTZ;
