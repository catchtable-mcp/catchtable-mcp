package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/worker"
	"catchtable-sniper-mcp/migrations"
)

// ErrNotFound is returned when a requested job does not exist.
var ErrNotFound = errors.New("job not found")

// ReservationJob mirrors a row in reservation_jobs.
type ReservationJob struct {
	ID             uuid.UUID         `json:"id"`
	Mode           string            `json:"mode"`
	ShopID         string            `json:"shop_id"`
	ShopName       string            `json:"shop_name"`
	TargetDate     string            `json:"target_date"`
	PreferredTimes []string          `json:"preferred_times"`
	PartySize      int               `json:"party_size"`
	TableType      string            `json:"table_type,omitempty"`
	AutoConfirm    bool              `json:"auto_confirm"`
	OpenAt         time.Time         `json:"open_at"`
	LeadTimeMS     int               `json:"lead_time_ms"`
	Status         string            `json:"status"`
	Result         *worker.JobResult `json:"result,omitempty"`
	CreatedAt      time.Time         `json:"created_at"`
	UpdatedAt      time.Time         `json:"updated_at"`
}

// Store wraps pgxpool.Pool for reservation job persistence and telemetry batching.
type Store struct {
	pool *pgxpool.Pool
	dsn  string
}

// New connects to PostgreSQL and returns a Store.
func New(ctx context.Context, databaseURL string) (*Store, error) {
	if strings.TrimSpace(databaseURL) == "" {
		return nil, fmt.Errorf("DATABASE_URL is empty")
	}
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse DATABASE_URL (%s): %s", config.MaskDSN(databaseURL), config.SanitizeText(err.Error(), databaseURL))
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect postgres (%s): %s", config.MaskDSN(databaseURL), config.SanitizeText(err.Error(), databaseURL))
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres (%s): %s", config.MaskDSN(databaseURL), config.SanitizeText(err.Error(), databaseURL))
	}
	return &Store{pool: pool, dsn: databaseURL}, nil
}

// Close closes the underlying connection pool.
func (s *Store) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

// Ping verifies database connectivity for /readyz.
func (s *Store) Ping(ctx context.Context) error {
	return s.pool.Ping(ctx)
}

// Migrate applies all embedded *.sql migrations idempotently.
func (s *Store) Migrate(ctx context.Context) error {
	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}
	var sqlFiles []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			sqlFiles = append(sqlFiles, e.Name())
		}
	}
	sort.Strings(sqlFiles)

	for _, name := range sqlFiles {
		sqlBytes, err := fs.ReadFile(migrations.FS, name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}
		if _, err := s.pool.Exec(ctx, string(sqlBytes)); err != nil {
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
	}
	return nil
}

// CreateJob inserts a new SCHEDULED reservation job.
func (s *Store) CreateJob(ctx context.Context, job ReservationJob) error {
	mode := strings.ToLower(strings.TrimSpace(job.Mode))
	if mode == "" {
		mode = "dining"
	}
	const q = `
		INSERT INTO reservation_jobs (
			id, mode, shop_id, shop_name, target_date, preferred_times,
			party_size, table_type, auto_confirm, open_at, lead_time_ms, status
		) VALUES ($1, $2, $3, $4, $5::date, $6, $7, $8, $9, $10, $11, $12)`
	_, err := s.pool.Exec(ctx, q,
		job.ID,
		mode,
		job.ShopID,
		job.ShopName,
		job.TargetDate,
		job.PreferredTimes,
		job.PartySize,
		job.TableType,
		job.AutoConfirm,
		job.OpenAt,
		job.LeadTimeMS,
		job.Status,
	)
	if err != nil {
		return fmt.Errorf("insert reservation_job: %w", err)
	}
	return nil
}

// UpdateJobStatus updates a job's status outside the hot path.
func (s *Store) UpdateJobStatus(ctx context.Context, jobID uuid.UUID, status string) error {
	const q = `UPDATE reservation_jobs SET status = $2, updated_at = NOW() WHERE id = $1`
	tag, err := s.pool.Exec(ctx, q, jobID, status)
	if err != nil {
		return fmt.Errorf("update job status: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// FinalizeJob persists the final job status/result and batches all job_attempts in one transaction.
func (s *Store) FinalizeJob(ctx context.Context, outcome worker.JobOutcome) error {
	resultJSON, err := json.Marshal(outcome.Result)
	if err != nil {
		return fmt.Errorf("marshal job result: %w", err)
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin finalize tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	const updateQ = `
		UPDATE reservation_jobs
		SET status = $2, result = $3::jsonb, updated_at = NOW()
		WHERE id = $1`
	if _, err := tx.Exec(ctx, updateQ, outcome.JobID, outcome.Status, resultJSON); err != nil {
		return fmt.Errorf("update finalized job: %w", err)
	}

	if len(outcome.Attempts) > 0 {
		rows := make([][]any, 0, len(outcome.Attempts))
		for _, a := range outcome.Attempts {
			rows = append(rows, []any{
				outcome.JobID,
				a.AttemptNo,
				a.RequestedTime,
				a.HTTPStatus,
				a.ResponseCode,
				a.ArrivalDeltaMS,
				a.LatencyMS,
				a.ErrorMessage,
				a.CreatedAt,
			})
		}
		_, err = tx.CopyFrom(
			ctx,
			pgx.Identifier{"job_attempts"},
			[]string{
				"job_id", "attempt_no", "requested_time", "http_status",
				"response_code", "arrival_delta_ms", "latency_ms", "error_message", "created_at",
			},
			pgx.CopyFromRows(rows),
		)
		if err != nil {
			return fmt.Errorf("batch insert job_attempts: %w", err)
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit finalize tx: %w", err)
	}
	return nil
}

// ListJobs returns recent reservation jobs optionally filtered by status.
func (s *Store) ListJobs(ctx context.Context, statusFilter string, limit int) ([]ReservationJob, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	var (
		rows pgx.Rows
		err  error
	)
	if strings.TrimSpace(statusFilter) != "" {
		rows, err = s.pool.Query(ctx, `
			SELECT id, mode, shop_id, shop_name, TO_CHAR(target_date, 'YYYY-MM-DD'),
			       preferred_times, party_size, table_type, auto_confirm, open_at, lead_time_ms, status, result, created_at, updated_at
			FROM reservation_jobs
			WHERE status = $1
			ORDER BY open_at DESC
			LIMIT $2`, strings.ToUpper(strings.TrimSpace(statusFilter)), limit)
	} else {
		rows, err = s.pool.Query(ctx, `
			SELECT id, mode, shop_id, shop_name, TO_CHAR(target_date, 'YYYY-MM-DD'),
			       preferred_times, party_size, table_type, auto_confirm, open_at, lead_time_ms, status, result, created_at, updated_at
			FROM reservation_jobs
			ORDER BY open_at DESC
			LIMIT $1`, limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	defer rows.Close()

	var jobs []ReservationJob
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		jobs = append(jobs, job)
	}
	return jobs, rows.Err()
}

// GetJobWithAttempts returns a single job and its ordered attempt telemetry.
func (s *Store) GetJobWithAttempts(ctx context.Context, jobID uuid.UUID) (ReservationJob, []worker.AttemptTelemetry, error) {
	row := s.pool.QueryRow(ctx, `
		SELECT id, mode, shop_id, shop_name, TO_CHAR(target_date, 'YYYY-MM-DD'),
		       preferred_times, party_size, table_type, auto_confirm, open_at, lead_time_ms, status, result, created_at, updated_at
		FROM reservation_jobs
		WHERE id = $1`, jobID)

	job, err := scanJob(row)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ReservationJob{}, nil, ErrNotFound
		}
		return ReservationJob{}, nil, err
	}

	rows, err := s.pool.Query(ctx, `
		SELECT attempt_no, requested_time, COALESCE(http_status, 0), COALESCE(response_code, ''),
		       COALESCE(arrival_delta_ms, 0), COALESCE(latency_ms, 0), COALESCE(error_message, ''), created_at
		FROM job_attempts
		WHERE job_id = $1
		ORDER BY attempt_no ASC`, jobID)
	if err != nil {
		return ReservationJob{}, nil, fmt.Errorf("query job_attempts: %w", err)
	}
	defer rows.Close()

	var attempts []worker.AttemptTelemetry
	for rows.Next() {
		var a worker.AttemptTelemetry
		if err := rows.Scan(
			&a.AttemptNo, &a.RequestedTime, &a.HTTPStatus, &a.ResponseCode,
			&a.ArrivalDeltaMS, &a.LatencyMS, &a.ErrorMessage, &a.CreatedAt,
		); err != nil {
			return ReservationJob{}, nil, fmt.Errorf("scan job_attempt: %w", err)
		}
		attempts = append(attempts, a)
	}
	return job, attempts, rows.Err()
}

// RecoverJobs inspects uncompleted jobs on startup:
// - open_at > NOW(): reset to SCHEDULED and return for re-scheduling.
// - open_at <= NOW(): mark FAILED with reason MISSED_WINDOW_ON_RESTART.
func (s *Store) RecoverJobs(ctx context.Context) ([]ReservationJob, int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, 0, fmt.Errorf("begin recover tx: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	missedTag, err := tx.Exec(ctx, `
		UPDATE reservation_jobs
		SET status = 'FAILED',
		    result = '{"reason": "MISSED_WINDOW_ON_RESTART"}'::jsonb,
		    updated_at = NOW()
		WHERE status IN ('SCHEDULED', 'PREPARING', 'RUNNING')
		  AND open_at <= NOW()`)
	if err != nil {
		return nil, 0, fmt.Errorf("mark missed jobs: %w", err)
	}

	rows, err := tx.Query(ctx, `
		UPDATE reservation_jobs
		SET status = 'SCHEDULED', updated_at = NOW()
		WHERE status IN ('SCHEDULED', 'PREPARING', 'RUNNING')
		  AND open_at > NOW()
		RETURNING id, mode, shop_id, shop_name, TO_CHAR(target_date, 'YYYY-MM-DD'),
		          preferred_times, party_size, table_type, auto_confirm, open_at, lead_time_ms, status, result, created_at, updated_at`)
	if err != nil {
		return nil, 0, fmt.Errorf("query recoverable jobs: %w", err)
	}
	defer rows.Close()

	var recoverable []ReservationJob
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, 0, scanErr
		}
		recoverable = append(recoverable, job)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, 0, fmt.Errorf("commit recover tx: %w", err)
	}
	return recoverable, int(missedTag.RowsAffected()), nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanJob(r rowScanner) (ReservationJob, error) {
	var job ReservationJob
	var resultBytes []byte
	err := r.Scan(
		&job.ID,
		&job.Mode,
		&job.ShopID,
		&job.ShopName,
		&job.TargetDate,
		&job.PreferredTimes,
		&job.PartySize,
		&job.TableType,
		&job.AutoConfirm,
		&job.OpenAt,
		&job.LeadTimeMS,
		&job.Status,
		&resultBytes,
		&job.CreatedAt,
		&job.UpdatedAt,
	)
	if err != nil {
		return ReservationJob{}, err
	}
	if len(resultBytes) > 0 {
		var res worker.JobResult
		if unmarshalErr := json.Unmarshal(resultBytes, &res); unmarshalErr == nil {
			job.Result = &res
		}
	}
	return job, nil
}
