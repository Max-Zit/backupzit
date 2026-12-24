-- A folder on a fast disk of the tape agent where a copy collects data and
-- writes them to tape in one go (branch feature/lto, #124); empty: memory.
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_buffer_dir TEXT NOT NULL DEFAULT '';
ALTER TABLE storage_targets ADD COLUMN IF NOT EXISTS tape_buffer_gib INT NOT NULL DEFAULT 5;
