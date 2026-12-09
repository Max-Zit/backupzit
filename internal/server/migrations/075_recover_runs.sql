-- Recovering what an interrupted files backup uploaded (#151, 0.73).
-- recover_of: on a recover run, the interrupted backup it recovers (or
-- whose offer it dismisses); on the restore point a recovery added
-- (trigger 'recovered'), the backup it came from. recover_state on the
-- interrupted backup: '' offered, 'recovered' or 'dismissed'.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS recover_of BIGINT;
ALTER TABLE runs ADD COLUMN IF NOT EXISTS recover_state TEXT NOT NULL DEFAULT '';
