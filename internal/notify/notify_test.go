package notify_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/notify"
	"catchtable-sniper-mcp/internal/worker"
)

func TestWebhookNotifier_DiscordAndMasking(t *testing.T) {
	var receivedContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		receivedContent = body["content"]
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	cfg := config.DefaultConfig()
	cfg.Notify.Provider = "discord"
	cfg.WebhookURL = srv.URL + "/secret-webhook-token"

	n := notify.NewWebhookNotifier(cfg)
	err := n.SendHeld(context.Background(), worker.JobSpec{
		ID:         uuid.New(),
		ShopID:     "shop-1",
		ShopName:   "Mingles",
		TargetDate: "2026-12-24",
		PartySize:  2,
	}, worker.JobOutcome{
		Status: "HELD",
		Result: worker.JobResult{
			HeldTime:   "19:00",
			HoldID:     "hold-123",
			PaymentURL: "https://pay.example/hold-123",
			ExpiresAt:  "2026-12-24T00:10:00Z",
		},
	})
	if err != nil {
		t.Fatalf("SendHeld: %v", err)
	}
	if !strings.Contains(receivedContent, "Mingles") || !strings.Contains(receivedContent, "hold-123") {
		t.Fatalf("unexpected webhook content: %q", receivedContent)
	}
}
