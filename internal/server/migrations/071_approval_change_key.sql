-- Four-eyes approval (0.72 review R2-3): one pending request per change, not
-- per action and object. Deleting restore points or an empty repository of
-- a storage target and requesting a new user name the change in change_key,
-- so a second, different request no longer collides with the first.
ALTER TABLE approvals ADD COLUMN IF NOT EXISTS change_key TEXT NOT NULL DEFAULT '';
CREATE UNIQUE INDEX IF NOT EXISTS approvals_one_pending_change ON approvals(action, object_id, change_key) WHERE status = 'pending';
DROP INDEX IF EXISTS approvals_one_pending;
