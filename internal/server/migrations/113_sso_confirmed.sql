-- 0.86: when the session was confirmed by signing in at the identity provider
-- again (single sign-on users have no password here to confirm with).
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS confirmed_at TIMESTAMPTZ;
-- The requester's e-mail address when they made the request: accounts with one
-- address are one person, also when it is changed afterwards. '' = none, or a
-- request from before.
ALTER TABLE approvals ADD COLUMN IF NOT EXISTS requester_email TEXT NOT NULL DEFAULT '';
-- When the address of an account was last changed on the user page.
ALTER TABLE users ADD COLUMN IF NOT EXISTS email_changed_at TIMESTAMPTZ;
