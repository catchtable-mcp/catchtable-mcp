-- 004_add_auto_confirm.sql: Add auto_confirm flag to allow user-requested post-hold confirmation

ALTER TABLE reservation_jobs
    ADD COLUMN IF NOT EXISTS auto_confirm BOOLEAN NOT NULL DEFAULT FALSE;
