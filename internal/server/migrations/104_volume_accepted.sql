-- 0.83 (#204): an administrator who reviewed a suspicious backup accepted its
-- amount of new data as usual from then on.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS volume_accepted BOOLEAN NOT NULL DEFAULT false;
