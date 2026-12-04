-- VMs that dropped out of a VM backup job compared with its previous good
-- backup (#107), and whether someone confirmed they left on purpose.
ALTER TABLE runs ADD COLUMN missing_guests JSONB;
ALTER TABLE runs ADD COLUMN missing_ack BOOLEAN NOT NULL DEFAULT false;
