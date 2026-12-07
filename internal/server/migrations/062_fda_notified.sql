-- When the administrators were last told that a Mac agent lost Full Disk
-- Access: at most once a day per agent, however often it flaps (S24).
ALTER TABLE agents ADD COLUMN fda_notified_at TIMESTAMPTZ;
