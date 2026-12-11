package scheduler_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/notify"
	"catchtable-sniper-mcp/internal/provider"
	"catchtable-sniper-mcp/internal/scheduler"
	"catchtable-sniper-mcp/internal/store"
	"catchtable-sniper-mcp/internal/transport"
	"catchtable-sniper-mcp/internal/worker"
)

func TestScheduler_ScheduleAndCancelRace(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set; skipping scheduler integration test")
	}

	ctx := context.Background()
	st, err := store.New(ctx, dsn)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	defer st.Close()

	if err := st.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	cfg := config.DefaultConfig()
	client, err := transport.NewClient(cfg.TLS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ep := config.EndpointsConfig{
		BaseURL: "http://127.0.0.1:18080",
		Endpoints: config.EndpointSet{
			HoldSlot: config.HoldSlotEndpoint{BodyTemplate: `{}`},
		},
	}
	prov, err := provider.NewTemplateProvider(ep, client, "")
	if err != nil {
		t.Fatalf("NewTemplateProvider: %v", err)
	}

	engine := worker.NewEngine(cfg, client, prov, worker.NewGCGuard(), nil)
	sched := scheduler.New(st, engine, notify.NewWebhookNotifier(cfg), nil)

	jobID := uuid.New()
	err = sched.Schedule(ctx, store.ReservationJob{
		ID:             jobID,
		ShopID:         "shop-cancel",
		ShopName:       "CancelTest",
		TargetDate:     "2026-12-31",
		PreferredTimes: []string{"18:00"},
		PartySize:      2,
		OpenAt:         time.Now().Add(10 * time.Minute),
		LeadTimeMS:     5,
		Status:         "SCHEDULED",
	})
	if err != nil {
		t.Fatalf("Schedule: %v", err)
	}

	if err := sched.Cancel(ctx, jobID); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	shutdownCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sched.Shutdown(shutdownCtx)

	got, _, err := st.GetJobWithAttempts(ctx, jobID)
	if err != nil {
		t.Fatalf("GetJobWithAttempts: %v", err)
	}
	if got.Status != "CANCELLED" {
		t.Fatalf("expected CANCELLED, got %s", got.Status)
	}
}
