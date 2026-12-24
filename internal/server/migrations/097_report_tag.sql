-- 0.81 (#199): a scheduled report may be limited to the agents with a tag.
-- The tag is kept as text and looked up when the report is made, so agents
-- tagged later are included. '' = no tag, as before.
ALTER TABLE report_schedules ADD COLUMN tag TEXT NOT NULL DEFAULT '';
