package worker

import (
	"context"
	"fmt"
	"log/slog"
	"runtime"
	"time"

	"github.com/google/uuid"

	"catchtable-sniper-mcp/internal/clock"
	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/provider"
	"catchtable-sniper-mcp/internal/transport"
)

// JobSpec defines the immutable reservation sniping parameters for a single job.
type JobSpec struct {
	ID             uuid.UUID
	Mode           string
	ShopID         string
	ShopName       string
	TargetDate     string
	PreferredTimes []string
	PartySize      int
	TableType      string
	AutoConfirm    bool
	OpenAt         time.Time
	LeadTime       time.Duration
}

// AttemptTelemetry captures per-attempt latency and arrival delta without touching DB during the hot path.
type AttemptTelemetry struct {
	AttemptNo      int       `json:"attempt_no"`
	RequestedTime  string    `json:"requested_time"`
	HTTPStatus     int       `json:"http_status"`
	ResponseCode   string    `json:"response_code"`
	ArrivalDeltaMS float64   `json:"arrival_delta_ms"`
	LatencyMS      float64   `json:"latency_ms"`
	ErrorMessage   string    `json:"error_message,omitempty"`
	CreatedAt      time.Time `json:"created_at"`
}

// JobResult summarizes the final outcome persisted in reservation_jobs.result JSONB.
type JobResult struct {
	HeldTime       string  `json:"held_time,omitempty"`
	HoldID         string  `json:"hold_id,omitempty"`
	TableSeqsJSON  string  `json:"-"`
	Confirmed      bool    `json:"confirmed,omitempty"`
	ReservationID  string  `json:"reservation_id,omitempty"`
	PaymentURL     string  `json:"payment_url,omitempty"`
	ExpiresAt      string  `json:"expires_at,omitempty"`
	Resp2          string  `json:"resp2,omitempty"`
	ClockOffsetMS  float64 `json:"clock_offset_ms"`
	MedianRTTMS    float64 `json:"median_rtt_ms"`
	Reason         string  `json:"reason,omitempty"`
	TotalElapsedMS float64 `json:"total_elapsed_ms,omitempty"`
}

// JobOutcome is emitted once the worker finishes or is cancelled/blocked.
type JobOutcome struct {
	JobID    uuid.UUID
	Status   string
	Result   JobResult
	Attempts []AttemptTelemetry
}

// Hooks connects the execution plane to persistence and webhook notifications outside the hot path.
type Hooks struct {
	OnStatusChange func(ctx context.Context, jobID uuid.UUID, status string)
	OnAlert        func(ctx context.Context, spec JobSpec, title, message string)
	OnHeld         func(ctx context.Context, spec JobSpec, outcome JobOutcome)
	OnFinalize     func(ctx context.Context, outcome JobOutcome)
}

// Engine executes the 7-phase high-precision reservation sniper state machine.
type Engine struct {
	cfg      config.Config
	client   *transport.Client
	provider provider.CatchTableProvider
	gcGuard  *GCGuard
	logger   *slog.Logger
}

// NewEngine constructs a sniper Engine.
func NewEngine(
	cfg config.Config,
	client *transport.Client,
	prov provider.CatchTableProvider,
	gcGuard *GCGuard,
	logger *slog.Logger,
) *Engine {
	if gcGuard == nil {
		gcGuard = NewGCGuard()
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Engine{
		cfg:      cfg,
		client:   client,
		provider: prov,
		gcGuard:  gcGuard,
		logger:   logger,
	}
}

// Run executes a single JobSpec through Wait -> Prepare -> Prewarm -> GC Freeze -> Launch -> Execute -> Finalize.
func (e *Engine) Run(ctx context.Context, spec JobSpec, hooks Hooks) JobOutcome {
	precheckLead := time.Duration(e.cfg.Sniper.SessionPrecheckLeadSec) * time.Second
	prepareLead := time.Duration(e.cfg.Sniper.PrepareLeadSec) * time.Second
	prewarmLead := time.Duration(e.cfg.Sniper.PrewarmLeadMS) * time.Millisecond
	gcFreezeLead := time.Duration(e.cfg.Sniper.GCFreezeLeadMS) * time.Millisecond
	spinThreshold := time.Duration(e.cfg.Sniper.SpinWaitThresholdMS) * time.Millisecond
	earlyInterval := time.Duration(e.cfg.Sniper.EarlyRetryIntervalMS) * time.Millisecond
	hotWindow := time.Duration(e.cfg.Sniper.HotWindowMS) * time.Millisecond

	leadTime := spec.LeadTime
	if leadTime <= 0 {
		leadTime = time.Duration(e.cfg.Sniper.DefaultLeadTimeMS) * time.Millisecond
	}

	// Optional early session pre-check at T - 30m when scheduled sufficiently far ahead.
	if precheckLead > prepareLead && time.Until(spec.OpenAt) > precheckLead+time.Minute {
		precheckAt := spec.OpenAt.Add(-precheckLead)
		if !sleepUntil(ctx, precheckAt) {
			return e.finalize(ctx, spec, hooks, JobOutcome{
				JobID:  spec.ID,
				Status: "CANCELLED",
				Result: JobResult{Reason: "CANCELLED_BEFORE_PRECHECK"},
			})
		}
		if sess, err := e.provider.CheckSession(ctx); err != nil || !sess.Authenticated {
			e.logger.Warn("early session pre-check failed", "job_id", spec.ID.String(), "err", err)
			if hooks.OnAlert != nil {
				hooks.OnAlert(
					ctx,
					spec,
					"CATCHTABLE SESSION EXPIRED (T-30m)",
					fmt.Sprintf("Job %s (%s) session check failed 30m before open. Run `make login` to refresh cookies.", spec.ShopName, spec.ID),
				)
			}
		}
	}

	// Phase 1: Wait until T - prepareLead
	prepareAt := spec.OpenAt.Add(-prepareLead)
	if !sleepUntil(ctx, prepareAt) {
		return e.finalize(ctx, spec, hooks, JobOutcome{
			JobID:  spec.ID,
			Status: "CANCELLED",
			Result: JobResult{Reason: "CANCELLED_BEFORE_PREPARE"},
		})
	}

	// Phase 2: Prepare (Session check, Clock Calibrate, Pre-allocation)
	if hooks.OnStatusChange != nil {
		hooks.OnStatusChange(ctx, spec.ID, "PREPARING")
	}

	sess, err := e.provider.CheckSession(ctx)
	if err != nil || !sess.Authenticated {
		reason := "SESSION_EXPIRED"
		if err != nil {
			reason = fmt.Sprintf("SESSION_CHECK_ERROR: %v", err)
		}
		return e.finalize(ctx, spec, hooks, JobOutcome{
			JobID:  spec.ID,
			Status: "FAILED",
			Result: JobResult{Reason: reason},
		})
	}

	probe := e.provider.ClockProbeSpec()
	clk, err := clock.Calibrate(
		ctx,
		e.client,
		probe.Method,
		probe.URL,
		probe.Headers,
		probe.HeaderOrder,
		probe.ServerTimeJSONField,
		e.cfg.Clock.Samples,
		time.Duration(e.cfg.Clock.SampleIntervalMS)*time.Millisecond,
	)
	if err != nil {
		e.logger.Warn("clock calibration failed, using zero offset", "job_id", spec.ID.String(), "err", err)
		clk = clock.Result{CalibratedAt: time.Now()}
	}

	// Pre-allocate hold requests and telemetry slice before the hot path.
	preparedHolds := make([]*provider.PreparedHold, 0, len(spec.PreferredTimes))
	for _, t := range spec.PreferredTimes {
		prep, prepErr := e.provider.PrepareHoldRequest(provider.HoldRequest{
			Mode:      spec.Mode,
			ShopID:    spec.ShopID,
			Date:      spec.TargetDate,
			Time:      t,
			PartySize: spec.PartySize,
			TableType: spec.TableType,
		})
		if prepErr != nil {
			return e.finalize(ctx, spec, hooks, JobOutcome{
				JobID:  spec.ID,
				Status: "FAILED",
				Result: JobResult{
					ClockOffsetMS: clk.OffsetMS,
					MedianRTTMS:   clk.MedianRTTMS,
					Reason:        fmt.Sprintf("PREPARE_HOLD_ERROR: %v", prepErr),
				},
			})
		}
		preparedHolds = append(preparedHolds, prep)
	}
	if len(preparedHolds) == 0 {
		return e.finalize(ctx, spec, hooks, JobOutcome{
			JobID:  spec.ID,
			Status: "FAILED",
			Result: JobResult{Reason: "NO_PREFERRED_TIMES"},
		})
	}

	attempts := make([]AttemptTelemetry, 0, e.cfg.Sniper.MaxAttempts)

	// Phase 3: Pre-warm TCP/TLS/H2 connection at T - 2.5s
	prewarmAt := clk.LocalFireAt(spec.OpenAt, prewarmLead)
	if !sleepUntil(ctx, prewarmAt) {
		return e.finalize(ctx, spec, hooks, JobOutcome{
			JobID:  spec.ID,
			Status: "CANCELLED",
			Result: JobResult{ClockOffsetMS: clk.OffsetMS, MedianRTTMS: clk.MedianRTTMS, Reason: "CANCELLED_BEFORE_PREWARM"},
		})
	}
	if err := e.client.Prewarm(ctx, probe.Method, probe.URL, probe.Headers, probe.HeaderOrder); err != nil {
		e.logger.Warn("connection prewarm error", "job_id", spec.ID.String(), "err", err)
	}

	// Phase 4: GC Freeze at T - 1.5s (always released via defer or explicit helper)
	gcAt := clk.LocalFireAt(spec.OpenAt, gcFreezeLead)
	if !sleepUntil(ctx, gcAt) {
		return e.finalize(ctx, spec, hooks, JobOutcome{
			JobID:  spec.ID,
			Status: "CANCELLED",
			Result: JobResult{ClockOffsetMS: clk.OffsetMS, MedianRTTMS: clk.MedianRTTMS, Reason: "CANCELLED_BEFORE_GC_FREEZE"},
		})
	}

	outcome := e.runFrozenHotPath(ctx, spec, clk, leadTime, spinThreshold, earlyInterval, hotWindow, preparedHolds, attempts)

	// Phase 7: Finalize (Priority webhook + batched DB transaction)
	return e.finalize(ctx, spec, hooks, outcome)
}

func (e *Engine) runFrozenHotPath(
	ctx context.Context,
	spec JobSpec,
	clk clock.Result,
	leadTime time.Duration,
	spinThreshold time.Duration,
	earlyInterval time.Duration,
	hotWindow time.Duration,
	preparedHolds []*provider.PreparedHold,
	attempts []AttemptTelemetry,
) JobOutcome {
	e.gcGuard.Acquire()
	defer e.gcGuard.Release()

	// Phase 5: Precision Launch (sleep until T - spinThreshold, then monotonic spin-wait)
	localFireAt := clk.LocalFireAt(spec.OpenAt, leadTime)
	if until := time.Until(localFireAt); until > spinThreshold {
		if !sleepUntil(ctx, localFireAt.Add(-spinThreshold)) {
			return JobOutcome{
				JobID:  spec.ID,
				Status: "CANCELLED",
				Result: JobResult{ClockOffsetMS: clk.OffsetMS, MedianRTTMS: clk.MedianRTTMS, Reason: "CANCELLED_DURING_LAUNCH_WAIT"},
			}
		}
	}

	for time.Now().Before(localFireAt) {
		if ctx.Err() != nil {
			return JobOutcome{
				JobID:  spec.ID,
				Status: "CANCELLED",
				Result: JobResult{ClockOffsetMS: clk.OffsetMS, MedianRTTMS: clk.MedianRTTMS, Reason: "CANCELLED_DURING_SPIN_WAIT"},
			}
		}
		runtime.Gosched()
	}

	// Phase 6: Execute & Fallback (ZERO DB I/O inside this loop)
	hotStart := time.Now()
	hotDeadline := hotStart.Add(hotWindow)
	timeIdx := 0
	earlyRetries := 0
	finalStatus := "FAILED"
	finalReason := "MAX_ATTEMPTS_EXCEEDED"
	var heldTime, holdID, tableSeqsJSON, paymentURL, expiresAt, resp2 string

	for attemptNo := 1; attemptNo <= e.cfg.Sniper.MaxAttempts; attemptNo++ {
		if ctx.Err() != nil {
			finalStatus = "CANCELLED"
			finalReason = "CANCELLED_DURING_EXECUTION"
			break
		}
		if time.Now().After(hotDeadline) {
			finalReason = "HOT_WINDOW_EXPIRED"
			break
		}
		if timeIdx >= len(preparedHolds) {
			finalReason = "ALL_SLOTS_SOLD_OUT"
			break
		}

		prep := preparedHolds[timeIdx]
		reqStart := time.Now()
		res, err := e.provider.ExecutePreparedHold(ctx, prep)
		latencyMS := float64(time.Since(reqStart).Microseconds()) / 1000.0

		// If the server didn't report arrival_delta_ms, estimate locally via calibrated clock.
		deltaMS := res.ArrivalDeltaMS
		if deltaMS == 0 {
			deltaMS = float64(clk.NowServer().Sub(spec.OpenAt).Microseconds()) / 1000.0
		}

		rec := AttemptTelemetry{
			AttemptNo:      attemptNo,
			RequestedTime:  prep.RequestedTime,
			HTTPStatus:     res.HTTPStatus,
			ResponseCode:   res.ResponseCode,
			ArrivalDeltaMS: deltaMS,
			LatencyMS:      latencyMS,
			ErrorMessage:   res.ErrorMessage,
			CreatedAt:      reqStart,
		}
		if err != nil && rec.ErrorMessage == "" {
			rec.ErrorMessage = err.Error()
		}
		attempts = append(attempts, rec)

		switch res.Outcome {
		case provider.HoldOutcomeHeld:
			finalStatus = "HELD"
			finalReason = ""
			heldTime = prep.RequestedTime
			holdID = res.HoldID
			tableSeqsJSON = res.TableSeqsJSON
			paymentURL = res.PaymentURL
			expiresAt = res.ExpiresAt
			resp2 = res.Resp2
			goto done
		case provider.HoldOutcomeBlocked:
			finalStatus = "BLOCKED"
			finalReason = fmt.Sprintf("CIRCUIT_BREAKER_%s", res.ResponseCode)
			goto done
		case provider.HoldOutcomeSessionExpired:
			finalStatus = "FAILED"
			finalReason = "SESSION_EXPIRED"
			goto done
		case provider.HoldOutcomeNotOpenYet:
			earlyRetries++
			if earlyRetries > e.cfg.Sniper.EarlyRetryLimit {
				finalReason = "EARLY_RETRY_LIMIT_EXCEEDED"
				goto done
			}
			if !sleepDuration(ctx, earlyInterval) {
				finalStatus = "CANCELLED"
				finalReason = "CANCELLED_DURING_RETRY"
				goto done
			}
		case provider.HoldOutcomeSoldOut:
			timeIdx++
			if timeIdx >= len(preparedHolds) {
				finalReason = "ALL_SLOTS_SOLD_OUT"
				goto done
			}
		default:
			if earlyRetries < e.cfg.Sniper.EarlyRetryLimit {
				earlyRetries++
				if !sleepDuration(ctx, earlyInterval) {
					finalStatus = "CANCELLED"
					finalReason = "CANCELLED_DURING_RETRY"
					goto done
				}
			} else {
				finalReason = "PROVIDER_ERROR"
				goto done
			}
		}
	}

done:
	totalElapsedMS := float64(time.Since(hotStart).Microseconds()) / 1000.0
	return JobOutcome{
		JobID:  spec.ID,
		Status: finalStatus,
		Result: JobResult{
			HeldTime:       heldTime,
			HoldID:         holdID,
			TableSeqsJSON:  tableSeqsJSON,
			PaymentURL:     paymentURL,
			ExpiresAt:      expiresAt,
			Resp2:          resp2,
			ClockOffsetMS:  clk.OffsetMS,
			MedianRTTMS:    clk.MedianRTTMS,
			Reason:         finalReason,
			TotalElapsedMS: totalElapsedMS,
		},
		Attempts: attempts,
	}
}

func (e *Engine) finalize(ctx context.Context, spec JobSpec, hooks Hooks, outcome JobOutcome) JobOutcome {
	if outcome.Status == "HELD" {
		if spec.AutoConfirm {
			extra := make(map[string]string)
			if outcome.Result.TableSeqsJSON != "" {
				extra["table_seqs"] = outcome.Result.TableSeqsJSON
			} else {
				extra["table_seqs"] = "[]"
			}
			if outcome.Result.Resp2 != "" {
				extra["resp2"] = outcome.Result.Resp2
			}
			if confRes, err := e.provider.ConfirmHold(ctx, provider.ConfirmRequest{
				Mode:      spec.Mode,
				ShopID:    spec.ShopID,
				Date:      spec.TargetDate,
				Time:      outcome.Result.HeldTime,
				PartySize: spec.PartySize,
				TableType: spec.TableType,
				HoldID:    outcome.Result.HoldID,
				Extra:     extra,
			}); err != nil {
				e.logger.Warn("post-hold confirmation failed", "job_id", spec.ID.String(), "err", err)
			} else if !confRes.Skipped {
				outcome.Result.Confirmed = confRes.Confirmed
				outcome.Result.ReservationID = confRes.ReservationID
				if !confRes.Confirmed && confRes.ErrorMessage != "" {
					e.logger.Warn("post-hold confirmation not confirmed", "job_id", spec.ID.String(), "err", confRes.ErrorMessage)
				}
			}
		}
		if hooks.OnHeld != nil {
			hooks.OnHeld(ctx, spec, outcome)
		}
	}
	if hooks.OnFinalize != nil {
		hooks.OnFinalize(ctx, outcome)
	}
	return outcome
}

func sleepUntil(ctx context.Context, target time.Time) bool {
	d := time.Until(target)
	if d <= 0 {
		return ctx.Err() == nil
	}
	return sleepDuration(ctx, d)
}

func sleepDuration(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
