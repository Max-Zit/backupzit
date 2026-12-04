-- Recovery codes (for the recovery media) enroll only recovery agents, whatever
-- the enrolling client claims (security review A3). Codes made before this
-- column: the 30-day recovery codes are told from the 7-day agent codes by
-- their expiry.
ALTER TABLE enrollment_tokens ADD COLUMN recovery BOOLEAN NOT NULL DEFAULT false;
UPDATE enrollment_tokens SET recovery = true WHERE NOT single_use AND expires_at > now() + interval '8 days';
