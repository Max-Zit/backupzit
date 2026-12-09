-- A confirmed download (password or two-factor code) is remembered for
-- the session for a few minutes, so that further downloads of system
-- files in that time need no new code (0.73 review L1).
ALTER TABLE sessions ADD COLUMN IF NOT EXISTS download_ok_until TIMESTAMPTZ;
