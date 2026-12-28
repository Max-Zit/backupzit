-- 0.84: a backup started on its computer, and the copies and chained jobs that
-- follow it: they carry the mark, so that no detour over a copy job starts
-- another computer's job as often as somebody clicks there.
ALTER TABLE runs ADD COLUMN local_start BOOLEAN NOT NULL DEFAULT false;
UPDATE runs SET local_start = true WHERE trigger = 'agent' AND status IN ('queued', 'running');
