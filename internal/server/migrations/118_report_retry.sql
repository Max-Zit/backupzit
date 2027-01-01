-- 0.88: a scheduled report that fails waits before the next try, and the
-- dashboard says so. An attempt is noted before it begins: one that ends with
-- the console counts too.
ALTER TABLE report_schedules ADD COLUMN failures INTEGER NOT NULL DEFAULT 0;
ALTER TABLE report_schedules ADD COLUMN attempt_at TIMESTAMPTZ;
ALTER TABLE report_schedules ADD COLUMN retry_at TIMESTAMPTZ;
ALTER TABLE report_schedules ADD COLUMN last_error TEXT NOT NULL DEFAULT '';
