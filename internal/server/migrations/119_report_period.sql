-- 0.88: when the first try of the report that is still to be sent began: it
-- tells the period, which a later try must not lose at midnight.
ALTER TABLE report_schedules ADD COLUMN begun_at TIMESTAMPTZ;
