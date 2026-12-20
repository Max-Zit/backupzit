-- The disks (mount point or drive, size, free) and memory an agent reports
-- every few minutes (0.76, #163), shown on the Agents pages and next to the
-- agent choice of restores. NULL: not reported (agents before 0.76).
ALTER TABLE agents ADD COLUMN IF NOT EXISTS resources JSONB;
ALTER TABLE agents ADD COLUMN IF NOT EXISTS resources_at TIMESTAMPTZ;
