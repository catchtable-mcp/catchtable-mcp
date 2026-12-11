-- 002_add_table_type.sql: Add optional table_type column for venue seating type (e.g. H, B, R)

ALTER TABLE reservation_jobs
    ADD COLUMN IF NOT EXISTS table_type TEXT NOT NULL DEFAULT '';
