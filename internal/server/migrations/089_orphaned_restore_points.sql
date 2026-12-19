-- #189: restore points of storage targets deleted before 0.78 stayed on the
-- restore pages although they can no longer be restored (the run's target
-- became NULL). From 0.78 deleting a target expires its restore points; this
-- does the same for the ones left from earlier deletes.
UPDATE runs SET expired = true
WHERE target_id IS NULL AND snapshot_id <> '' AND NOT expired;
