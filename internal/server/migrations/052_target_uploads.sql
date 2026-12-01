-- Upload count of an object store target (S3, Azure); 0 = default (4).
ALTER TABLE storage_targets ADD COLUMN uploads INTEGER NOT NULL DEFAULT 0;
