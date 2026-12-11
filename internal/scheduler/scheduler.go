package scheduler

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"catchtable-sniper-mcp/internal/notify"
	"catchtable-sniper-mcp/internal/store"
	"catchtable-sniper-mcp/internal/worker"
)

// Scheduler manages active reservation sniping goroutines, startup recovery, and graceful shutdown.
type Scheduler struct {
	mu       sync.Mutex
	active   map[uuid.UUID]context.CancelFunc
	wg       sync.WaitGroup
	baseCtx  context.Context
	baseStop context.CancelFunc
	store    *store.Store
	engine   *worker.Engine
	notifier notify.Notifier
	logger   *slog.Logger
}

// New creates a Scheduler bound to a Store, Sniper Engine, and Notifier.
func New(st *store.Store, engine *worker.Engine, notifier notify.Notifier, logger *slog.Logger) *Scheduler {
	if logger == nil {
		logger = slog.Default()
	}
	baseCtx, baseStop := context.WithCancel(context.Background())
	return &Scheduler{
		active:   make(map[uuid.UUID]context.CancelFunc),
		baseCtx:  baseCtx,
		baseStop: baseStop,
		store:    st,
		engine:   engine,
		notifier: notifier,
		logger:   logger,
	}
}

// Schedule persists a new job to PostgreSQL and launches its background sniper goroutine.
func (s *Scheduler) Schedule(ctx context.Context, job store.ReservationJob) error {
	if err := s.store.CreateJob(ctx, job); err != nil {
		return err
	}
	s.launch(job)
	return nil
}

// Recover reloads unexecuted future jobs on startup and marks past-window jobs as FAILED.
func (s *Scheduler) Recover(ctx context.Context) (rescheduled int, missed int, err error) {
	jobs, missedCount, err := s.store.RecoverJobs(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, job := range jobs {
		s.launch(job)
	}
	return len(jobs), missedCount, nil
}

// Cancel stops an active job goroutine (if running) and marks it CANCELLED in PostgreSQL.
func (s *Scheduler) Cancel(ctx context.Context, jobID uuid.UUID) error {
	s.mu.Lock()
	cancel, ok := s.active[jobID]
	s.mu.Unlock()
	if ok {
		cancel()
	}
	return s.store.UpdateJobStatus(ctx, jobID, "CANCELLED")
}

// Shutdown cancels all active jobs and waits for in-flight DB finalizations to complete.
func (s *Scheduler) Shutdown(ctx context.Context) {
	s.baseStop()
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		s.logger.Warn("scheduler shutdown timed out waiting for workers")
	}
}

func (s *Scheduler) launch(job store.ReservationJob) {
	jobCtx, cancel := context.WithCancel(s.baseCtx)

	s.mu.Lock()
	s.active[job.ID] = cancel
	s.mu.Unlock()

	spec := worker.JobSpec{
		ID:             job.ID,
		Mode:           job.Mode,
		ShopID:         job.ShopID,
		ShopName:       job.ShopName,
		TargetDate:     job.TargetDate,
		PreferredTimes: job.PreferredTimes,
		PartySize:      job.PartySize,
		TableType:      job.TableType,
		AutoConfirm:    job.AutoConfirm,
		OpenAt:         job.OpenAt,
		LeadTime:       time.Duration(job.LeadTimeMS) * time.Millisecond,
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		defer func() {
			cancel()
			s.mu.Lock()
			delete(s.active, job.ID)
			s.mu.Unlock()
		}()

		hooks := worker.Hooks{
			OnStatusChange: func(ctx context.Context, id uuid.UUID, status string) {
				dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer dbCancel()
				if err := s.store.UpdateJobStatus(dbCtx, id, status); err != nil {
					s.logger.Error("failed to update job status", "job_id", id.String(), "status", status, "err", err)
				}
			},
			OnAlert: func(ctx context.Context, sp worker.JobSpec, title, message string) {
				if s.notifier == nil {
					return
				}
				notifyCtx, nCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer nCancel()
				if err := s.notifier.SendAlert(notifyCtx, title, message); err != nil {
					s.logger.Error("failed to send alert webhook", "job_id", sp.ID.String(), "err", err)
				}
			},
			OnHeld: func(ctx context.Context, sp worker.JobSpec, out worker.JobOutcome) {
				if s.notifier == nil {
					return
				}
				notifyCtx, nCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				defer nCancel()
				if err := s.notifier.SendHeld(notifyCtx, sp, out); err != nil {
					s.logger.Error("failed to send HELD webhook", "job_id", sp.ID.String(), "err", err)
				}
			},
			OnFinalize: func(ctx context.Context, out worker.JobOutcome) {
				// Use WithoutCancel so cancelled jobs still persist their final CANCELLED status.
				dbCtx, dbCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer dbCancel()
				if err := s.store.FinalizeJob(dbCtx, out); err != nil {
					s.logger.Error("failed to finalize job in store", "job_id", out.JobID.String(), "err", err)
				}
			},
		}

		s.engine.Run(jobCtx, spec, hooks)
	}()
}
