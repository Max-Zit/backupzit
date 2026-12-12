-- Tape (LTO) storage targets and their catalog (branch feature/lto; the
-- 900+ numbers keep clear of the numbering on main).
--
-- A tape target is bound to one Linux agent, the computer the drive (and
-- the changer, if any) is connected to. Copy jobs write tape sets to it: a
-- set starts with a full session and takes incremental sessions until the
-- copy job starts the next set.
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_agent_id BIGINT REFERENCES agents(id) ON DELETE SET NULL;
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_drive TEXT NOT NULL DEFAULT '';
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_changer TEXT NOT NULL DEFAULT '';
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_drive_index INT NOT NULL DEFAULT 0;
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_block_size INT NOT NULL DEFAULT 0;
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_pools TEXT[] NOT NULL DEFAULT '{}';
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_mirror_dir TEXT NOT NULL DEFAULT '';
-- How many tape sets of each copy job are kept; older sets are recycled.
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_keep_sets INT NOT NULL DEFAULT 0;

-- A tape set: one copy job's self-contained series of tapes (full session
-- plus incrementals). id is the set UUID the agent wrote into the labels.
-- state: open (takes further sessions), closed (a newer set started),
-- expired (recycled: its tapes may be overwritten).
CREATE TABLE IF NOT EXISTS tape_sets (
    id          TEXT PRIMARY KEY,
    target_id   BIGINT NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
    job_id      BIGINT REFERENCES jobs(id) ON DELETE SET NULL,
    pool        TEXT NOT NULL DEFAULT '',
    started_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    closed_at   TIMESTAMPTZ,
    expired_at  TIMESTAMPTZ,
    state       TEXT NOT NULL DEFAULT 'open'
);
CREATE INDEX IF NOT EXISTS tape_sets_target_job ON tape_sets(target_id, job_id, started_at DESC);

-- One copy run to tape: a session of a set, with the tapes it wrote on
-- (JSON list of api.TapeMedia) and the snapshots it holds. run_id links
-- the restore point (the copy run) to its set and session.
CREATE TABLE IF NOT EXISTS tape_sessions (
    set_id        TEXT NOT NULL REFERENCES tape_sets(id) ON DELETE CASCADE,
    session       INT NOT NULL,
    run_id        BIGINT REFERENCES runs(id) ON DELETE SET NULL,
    full_session  BOOLEAN NOT NULL DEFAULT false,
    tapes         JSONB NOT NULL DEFAULT '[]',
    records       INT NOT NULL DEFAULT 0,
    bytes         BIGINT NOT NULL DEFAULT 0,
    snapshots     TEXT[] NOT NULL DEFAULT '{}',
    created_at    TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (set_id, session)
);
CREATE INDEX IF NOT EXISTS tape_sessions_run ON tape_sessions(run_id);

-- The tapes of a target. state: blank (labeled or new, empty), in_set,
-- full, recyclable (may be overwritten), foreign (not written by this
-- console), damaged. location: slot, drive, offline (not in the library),
-- offsite (taken away, e.g. to a safe).
CREATE TABLE IF NOT EXISTS tape_media (
    id             BIGSERIAL PRIMARY KEY,
    target_id      BIGINT NOT NULL REFERENCES storage_targets(id) ON DELETE CASCADE,
    barcode        TEXT NOT NULL DEFAULT '',
    uuid           TEXT NOT NULL DEFAULT '',
    pool           TEXT NOT NULL DEFAULT '',
    set_id         TEXT NOT NULL DEFAULT '',
    seq            INT NOT NULL DEFAULT 0,
    state          TEXT NOT NULL DEFAULT 'blank',
    location       TEXT NOT NULL DEFAULT '',
    slot           INT NOT NULL DEFAULT 0,
    bytes_written  BIGINT NOT NULL DEFAULT 0,
    last_seen      TIMESTAMPTZ,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE UNIQUE INDEX IF NOT EXISTS tape_media_barcode ON tape_media(target_id, barcode) WHERE barcode <> '';
CREATE UNIQUE INDEX IF NOT EXISTS tape_media_uuid ON tape_media(target_id, uuid) WHERE uuid <> '';
CREATE INDEX IF NOT EXISTS tape_media_set ON tape_media(set_id) WHERE set_id <> '';

-- A run that waits for a tape (standalone drive, or no suitable tape in the
-- changer). answer: '' (waiting), continue (a user inserted the tape),
-- cancel. notified: the alert channels were told.
CREATE TABLE IF NOT EXISTS tape_waits (
    run_id        BIGINT PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
    pool          TEXT NOT NULL DEFAULT '',
    want_uuid     TEXT NOT NULL DEFAULT '',
    want_barcode  TEXT NOT NULL DEFAULT '',
    want_seq      INT NOT NULL DEFAULT 0,
    reason        TEXT NOT NULL DEFAULT '',
    since         TIMESTAMPTZ NOT NULL DEFAULT now(),
    answer        TEXT NOT NULL DEFAULT '',
    answered_by   TEXT NOT NULL DEFAULT '',
    notified      BOOLEAN NOT NULL DEFAULT false
);
