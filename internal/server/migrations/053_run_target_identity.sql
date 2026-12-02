-- Image restores: the target disk as the user chose it (model, serial
-- number, size, partition table ID), checked by the agent before it writes,
-- since disk numbers can change between choosing and running (#113).
ALTER TABLE runs ADD COLUMN target_identity JSONB;
