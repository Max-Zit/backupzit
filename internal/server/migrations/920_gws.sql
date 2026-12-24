-- Google Workspace (test builds).

-- The service account key of a restore into Google Workspace, encrypted. It
-- is given for one restore and deleted as soon as the run ends, however that
-- happens: by this trigger, so that no code path that ends a run can forget
-- it. The scheduler also deletes keys older than a day. The backup of the
-- console leaves the column out.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS gws_restore_key TEXT;

CREATE OR REPLACE FUNCTION drop_gws_restore_key() RETURNS trigger AS $$
BEGIN
    NEW.gws_restore_key := NULL;
    RETURN NEW;
END
$$ LANGUAGE plpgsql;

DROP TRIGGER IF EXISTS runs_drop_gws_restore_key ON runs;
CREATE TRIGGER runs_drop_gws_restore_key BEFORE INSERT OR UPDATE ON runs
    FOR EACH ROW WHEN (NEW.gws_restore_key IS NOT NULL AND NEW.status NOT IN ('queued', 'running'))
    EXECUTE FUNCTION drop_gws_restore_key();
