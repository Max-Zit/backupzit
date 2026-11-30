-- When an agent counts as missing (0.64, #84): how many minutes it may go
-- without contacting the console before the dashboard lists it under Needs
-- attention, GET /api/v1/status reports ok=false and the daily report is
-- marked ATTENTION. 0 is the default (15 minutes), -1 never: agents that are
-- not always on, such as laptops and desktops. The online state (3 minutes)
-- and the RPO of the jobs do not depend on it.
ALTER TABLE agents ADD COLUMN missing_after INTEGER NOT NULL DEFAULT 0;
