package store_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"catchtable-sniper-mcp/internal/store"
	"catchtable-sniper-mcp/internal/worker"
)

func openTestStore(t *testing.T) *store.Store {
	t.Helper()
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping live PostgreSQL integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	t.Cleanup(st.Close)
	return st
}

func TestStore_IdempotentMigrateCRUDAndRecovery(t *testing.T) {
	st := openTestStore(t)
	ctx := context.Background()

	// 1. Idempotent migrations (run twice)
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate #1: %v", err)
	}
	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate #2: %v", err)
	}

	// 2. CreateJob + FinalizeJob (batch attempts)
	heldID := uuid.New()
	err := st.CreateJob(ctx, store.ReservationJob{
		ID:             heldID,
		ShopID:         "shop-mingles-01",
		ShopName:       "Mingles",
		TargetDate:     "2026-12-24",
		PreferredTimes: []string{"18:00", "19:00"},
		PartySize:      2,
		TableType:      "B",
		OpenAt:         time.Now().Add(1 * time.Hour),
		LeadTimeMS:     5,
		Status:         "SCHEDULED",
	})
	if err != nil {
		t.Fatalf("CreateJob heldID: %v", err)
	}

	err = st.FinalizeJob(ctx, worker.JobOutcome{
		JobID:  heldID,
		Status: "HELD",
		Result: worker.JobResult{
			HeldTime:      "19:00",
			HoldID:        "hold-999",
			PaymentURL:    "https://mock.catchtable.local/pay/hold-999",
			ClockOffsetMS: -1.2,
			MedianRTTMS:   3.4,
		},
		Attempts: []worker.AttemptTelemetry{
			{
				AttemptNo:      1,
				RequestedTime:  "18:00",
				HTTPStatus:     200,
				ResponseCode:   "SOLD_OUT",
				ArrivalDeltaMS: 1.5,
				LatencyMS:      2.1,
				CreatedAt:      time.Now(),
			},
			{
				AttemptNo:      2,
				RequestedTime:  "19:00",
				HTTPStatus:     200,
				ResponseCode:   "HELD",
				ArrivalDeltaMS: 3.8,
				LatencyMS:      2.0,
				CreatedAt:      time.Now(),
			},
		},
	})
	if err != nil {
		t.Fatalf("FinalizeJob: %v", err)
	}

	gotJob, gotAttempts, err := st.GetJobWithAttempts(ctx, heldID)
	if err != nil {
		t.Fatalf("GetJobWithAttempts: %v", err)
	}
	if gotJob.Status != "HELD" || gotJob.TableType != "B" || gotJob.Result == nil || gotJob.Result.HoldID != "hold-999" {
		t.Fatalf("unexpected finalized job: %+v", gotJob)
	}
	if len(gotAttempts) != 2 || gotAttempts[1].ResponseCode != "HELD" {
		t.Fatalf("unexpected attempts: %+v", gotAttempts)
	}

	// 3. RecoverJobs: one past window, one future window
	pastID := uuid.New()
	futureID := uuid.New()
	if err := st.CreateJob(ctx, store.ReservationJob{
		ID:             pastID,
		ShopID:         "shop-past",
		ShopName:       "PastShop",
		TargetDate:     "2026-12-24",
		PreferredTimes: []string{"18:00"},
		PartySize:      2,
		OpenAt:         time.Now().Add(-1 * time.Minute),
		LeadTimeMS:     5,
		Status:         "PREPARING",
	}); err != nil {
		t.Fatalf("CreateJob pastID: %v", err)
	}
	if err := st.CreateJob(ctx, store.ReservationJob{
		ID:             futureID,
		ShopID:         "shop-future",
		ShopName:       "FutureShop",
		TargetDate:     "2026-12-25",
		PreferredTimes: []string{"19:00"},
		PartySize:      4,
		OpenAt:         time.Now().Add(2 * time.Hour),
		LeadTimeMS:     5,
		Status:         "RUNNING",
	}); err != nil {
		t.Fatalf("CreateJob futureID: %v", err)
	}

	recovered, missed, err := st.RecoverJobs(ctx)
	if err != nil {
		t.Fatalf("RecoverJobs: %v", err)
	}
	if missed < 1 {
		t.Fatalf("expected at least 1 missed job, got %d", missed)
	}
	foundFuture := false
	for _, r := range recovered {
		if r.ID == futureID && r.Status == "SCHEDULED" {
			foundFuture = true
		}
	}
	if !foundFuture {
		t.Fatalf("expected futureID (%s) to be recovered as SCHEDULED", futureID)
	}

	pastJob, _, err := st.GetJobWithAttempts(ctx, pastID)
	if err != nil {
		t.Fatalf("GetJobWithAttempts pastID: %v", err)
	}
	if pastJob.Status != "FAILED" || pastJob.Result == nil || pastJob.Result.Reason != "MISSED_WINDOW_ON_RESTART" {
		t.Fatalf("expected past job FAILED with MISSED_WINDOW_ON_RESTART, got %+v", pastJob)
	}

	// Clean up test rows via UpdateJobStatus / cancel
	_ = st.UpdateJobStatus(ctx, futureID, "CANCELLED")
}
