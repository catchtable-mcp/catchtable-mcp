-- 003_add_mode.sql: Add reservation mode column (e.g. 'dining', 'waiting')

ALTER TABLE reservation_jobs
    ADD COLUMN IF NOT EXISTS mode TEXT NOT NULL DEFAULT 'dining';
