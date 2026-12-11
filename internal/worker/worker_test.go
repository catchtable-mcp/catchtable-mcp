package worker_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/mockserver"
	"catchtable-sniper-mcp/internal/provider"
	"catchtable-sniper-mcp/internal/transport"
	"catchtable-sniper-mcp/internal/worker"
)

func loadTestEndpoints(baseURL string) config.EndpointsConfig {
	return config.EndpointsConfig{
		BaseURL:     baseURL,
		HeaderOrder: []string{"host", "accept", "content-type", "cookie"},
		DefaultHeaders: map[string]string{
			"accept":       "application/json",
			"content-type": "application/json",
		},
		Endpoints: config.EndpointSet{
			ClockProbe: config.ClockProbeEndpoint{
				Method:              "GET",
				Path:                "/api/v1/health",
				ServerTimeJSONField: "server_time_ms",
			},
			CheckSession: config.CheckSessionEndpoint{
				Method:             "GET",
				Path:               "/api/v1/session",
				ValidJSONField:     "authenticated",
				UserLabelJSONField: "user_label",
			},
			HoldSlot: config.HoldSlotEndpoint{
				Method:                "POST",
				Path:                  "/api/v1/reservations/hold",
				BodyTemplate:          `{"shop_id":"{{.ShopID}}","date":"{{.Date}}","time":"{{.Time}}","party_size":{{.PartySize}}}`,
				ResponseCodeJSONField: "code",
				HoldIDJSONField:       "hold_id",
				PaymentURLJSONField:   "payment_url",
				ExpiresAtJSONField:    "expires_at",
				StatusCodes: config.HoldStatusMapping{
					Held:           []string{"HELD"},
					NotOpenYet:     []string{"NOT_OPEN_YET"},
					SoldOut:        []string{"SOLD_OUT"},
					SessionExpired: []string{"UNAUTHORIZED"},
				},
			},
		},
	}
}

func TestSniperE2E_FiveSecondOpenPrecision(t *testing.T) {
	openAt := time.Now().Add(5 * time.Second)
	ms := mockserver.New(mockserver.Options{
		OpenAt:        openAt,
		SoldOutTimes:  map[string]bool{"18:00": true},
		RequireCookie: "session=valid-test",
	})
	srv := httptest.NewUnstartedServer(ms.Handler())
	srv.Config.ConnState = ms.ConnState
	srv.Start()
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Sniper.PrepareLeadSec = 4
	cfg.Sniper.PrewarmLeadMS = 1500
	cfg.Sniper.GCFreezeLeadMS = 800
	cfg.Sniper.DefaultLeadTimeMS = 2
	cfg.Clock.SampleIntervalMS = 30

	client, err := transport.NewClient(cfg.TLS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	prov, err := provider.NewTemplateProvider(loadTestEndpoints(srv.URL), client, "session=valid-test")
	if err != nil {
		t.Fatalf("NewTemplateProvider: %v", err)
	}

	engine := worker.NewEngine(cfg, client, prov, worker.NewGCGuard(), nil)

	var preparingCalled, heldCalled, finalizedCalled atomic.Bool
	outcome := engine.Run(context.Background(), worker.JobSpec{
		ID:             uuid.New(),
		ShopID:         "shop-mingles-01",
		ShopName:       "Mingles",
		TargetDate:     "2026-12-24",
		PreferredTimes: []string{"18:00", "19:00"},
		PartySize:      2,
		OpenAt:         openAt,
		LeadTime:       2 * time.Millisecond,
	}, worker.Hooks{
		OnStatusChange: func(_ context.Context, _ uuid.UUID, status string) {
			if status == "PREPARING" {
				preparingCalled.Store(true)
			}
		},
		OnHeld: func(_ context.Context, _ worker.JobSpec, _ worker.JobOutcome) {
			heldCalled.Store(true)
		},
		OnFinalize: func(_ context.Context, _ worker.JobOutcome) {
			finalizedCalled.Store(true)
		},
	})

	if outcome.Status != "HELD" {
		t.Fatalf("expected status HELD, got %s (reason=%s, attempts=%+v)", outcome.Status, outcome.Result.Reason, outcome.Attempts)
	}
	if outcome.Result.HeldTime != "19:00" {
		t.Fatalf("expected fallback held_time 19:00, got %s", outcome.Result.HeldTime)
	}
	if outcome.Result.HoldID == "" || outcome.Result.PaymentURL == "" {
		t.Fatalf("expected non-empty hold_id and payment_url")
	}
	if !preparingCalled.Load() || !heldCalled.Load() || !finalizedCalled.Load() {
		t.Fatalf("expected all lifecycle hooks called: preparing=%v held=%v finalized=%v",
			preparingCalled.Load(), heldCalled.Load(), finalizedCalled.Load())
	}

	serverAttempts := ms.Attempts()
	if len(serverAttempts) == 0 {
		t.Fatalf("expected mock server to record attempts")
	}
	firstDelta := serverAttempts[0].ArrivalDeltaMS
	t.Logf("First attempt arrival_delta_ms=%.3fms (total_attempts=%d, conns=%d)",
		firstDelta, len(serverAttempts), ms.NewConnCount())
	if firstDelta < -20.0 || firstDelta > 20.0 {
		t.Fatalf("expected arrival_delta_ms within +-20ms, got %.3fms", firstDelta)
	}
}

func TestSniperE2E_CircuitBreakerOn429(t *testing.T) {
	openAt := time.Now().Add(400 * time.Millisecond)
	ms := mockserver.New(mockserver.Options{
		OpenAt:         openAt,
		SimulateStatus: http.StatusTooManyRequests,
	})
	srv := httptest.NewServer(ms.Handler())
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Sniper.PrepareLeadSec = 2
	cfg.Sniper.PrewarmLeadMS = 200
	cfg.Sniper.GCFreezeLeadMS = 100
	cfg.Clock.Samples = 2
	cfg.Clock.SampleIntervalMS = 10

	client, err := transport.NewClient(cfg.TLS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	prov, err := provider.NewTemplateProvider(loadTestEndpoints(srv.URL), client, "")
	if err != nil {
		t.Fatalf("NewTemplateProvider: %v", err)
	}

	engine := worker.NewEngine(cfg, client, prov, worker.NewGCGuard(), nil)
	outcome := engine.Run(context.Background(), worker.JobSpec{
		ID:             uuid.New(),
		ShopID:         "shop-mingles-01",
		ShopName:       "Mingles",
		TargetDate:     "2026-12-24",
		PreferredTimes: []string{"18:00", "19:00"},
		PartySize:      2,
		OpenAt:         openAt,
	}, worker.Hooks{})

	if outcome.Status != "BLOCKED" {
		t.Fatalf("expected BLOCKED on 429, got %s", outcome.Status)
	}
	if len(outcome.Attempts) != 1 {
		t.Fatalf("expected circuit breaker to stop after 1 attempt, got %d", len(outcome.Attempts))
	}
}

func TestGCGuardConcurrency(t *testing.T) {
	guard := worker.NewGCGuard()
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			guard.Acquire()
			defer guard.Release()
			time.Sleep(5 * time.Millisecond)
		}()
	}
	wg.Wait()
}
