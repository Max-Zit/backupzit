-- 0.83 (#207): the installation script of an enrollment code downloads the
-- agent package from the console with a key of its own. That key opens the
-- packages only; the enrollment token itself is never part of an address.
ALTER TABLE enrollment_tokens ADD COLUMN download_hash BYTEA;
CREATE INDEX enrollment_tokens_download ON enrollment_tokens (download_hash) WHERE download_hash IS NOT NULL;
