-- Indexes for the queries that scan the whole run history: the notifier's
-- search for runs nobody was told about (every minute), the overview's newest
-- good run of every job and the VM backups with missing guests. All are
-- partial and only ever speed reads up; an older console that does not know
-- them ignores them, so going back to it is safe.
CREATE INDEX IF NOT EXISTS runs_unnotified ON runs(chat_notified, finished_at) WHERE NOT notified AND finished_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS runs_job_good ON runs(job_id, finished_at DESC) WHERE status IN ('success','warning') AND finished_at IS NOT NULL;
CREATE INDEX IF NOT EXISTS runs_vm_good ON runs(job_id, part, finished_at DESC) WHERE kind = 'vm-backup' AND status IN ('success','warning');
