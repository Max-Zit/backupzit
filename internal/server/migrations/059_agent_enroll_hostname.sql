-- The host name an agent enrolled with (0.71 S25): the pages show when an
-- agent reports another name later, and the offer to connect the backups of
-- a removed agent with that name warns about it. Agents enrolled before keep
-- the name they report now.
ALTER TABLE agents ADD COLUMN enroll_hostname TEXT NOT NULL DEFAULT '';
UPDATE agents SET enroll_hostname = hostname;
