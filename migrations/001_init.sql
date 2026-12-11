-- 001_init.sql: Idempotent initial schema for catchtable-sniper-mcp

CREATE TABLE IF NOT EXISTS reservation_jobs (
    id              UUID PRIMARY KEY,
    shop_id         TEXT NOT NULL,
    shop_name       TEXT NOT NULL,
    target_date     DATE NOT NULL,
    preferred_times TEXT[] NOT NULL,
    party_size      INT NOT NULL,
    open_at         TIMESTAMPTZ NOT NULL,
    lead_time_ms    INT NOT NULL DEFAULT 5,
    status          TEXT NOT NULL,
    result          JSONB,
    created_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at      TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    CONSTRAINT chk_reservation_jobs_status CHECK (
        status IN ('SCHEDULED', 'PREPARING', 'RUNNING', 'HELD', 'FAILED', 'BLOCKED', 'CANCELLED')
    ),
    CONSTRAINT chk_reservation_jobs_party_size CHECK (party_size > 0)
);

CREATE INDEX IF NOT EXISTS idx_reservation_jobs_status_open_at
    ON reservation_jobs (status, open_at);

CREATE TABLE IF NOT EXISTS job_attempts (
    id               BIGSERIAL PRIMARY KEY,
    job_id           UUID NOT NULL REFERENCES reservation_jobs(id) ON DELETE CASCADE,
    attempt_no       INT NOT NULL,
    requested_time   TEXT NOT NULL,
    http_status      INT,
    response_code    TEXT,
    arrival_delta_ms DOUBLE PRECISION,
    latency_ms       DOUBLE PRECISION,
    error_message    TEXT,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX IF NOT EXISTS idx_job_attempts_job_id_attempt_no
    ON job_attempts (job_id, attempt_no);

