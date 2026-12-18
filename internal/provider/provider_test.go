package provider_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"catchtable-sniper-mcp/internal/captcha"
	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/provider"
	"catchtable-sniper-mcp/internal/transport"
)

type fakeSolver struct {
	calls atomic.Int32
	res   captcha.Result
}

func (f *fakeSolver) Solve(_ context.Context) (captcha.Result, error) {
	f.calls.Add(1)
	return f.res, nil
}

func TestConfirmHold_TwoStepPreConfirmChain(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/form":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["holdingSeq"] != "233053993" {
				t.Fatalf("expected holdingSeq=233053993, got %v", req["holdingSeq"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{
					"token":    "one-time-token-xyz",
					"rccParam": map[string]any{"sig": "abc"},
				},
			})
		case "/api/create":
			var req map[string]any
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req["token"] != "one-time-token-xyz" {
				t.Fatalf("expected extracted token, got %v", req["token"])
			}
			rcc, _ := req["rccParam"].(map[string]any)
			if rcc["sig"] != "abc" {
				t.Fatalf("expected extracted rccParam object, got %v", req["rccParam"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"data": map[string]any{"reservationSeq": 987654321},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client, err := transport.NewClient(config.DefaultConfig().TLS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ep := config.EndpointsConfig{
		BaseURL: srv.URL,
		Endpoints: config.EndpointSet{
			HoldSlot: config.HoldSlotEndpoint{BodyTemplate: `{}`},
			ConfirmSlot: config.ConfirmSlotEndpoint{
				Enabled: true,
				PreConfirm: config.PreConfirmEndpoint{
					Enabled:      true,
					Method:       "POST",
					Path:         "/api/form",
					BodyTemplate: `{"holdingSeq":"{{.HoldID}}"}`,
					ExtractFields: map[string]string{
						"token":     "data.token",
						"rcc_param": "data.rccParam",
					},
				},
				Method:                 "POST",
				Path:                   "/api/create",
				BodyTemplate:           `{"token":"{{.Extra.token}}","rccParam":{{.Extra.rcc_param}}}`,
				ReservationIDJSONField: "data.reservationSeq",
			},
		},
	}

	prov, err := provider.NewTemplateProvider(ep, client, "")
	if err != nil {
		t.Fatalf("NewTemplateProvider: %v", err)
	}

	res, err := prov.ConfirmHold(context.Background(), provider.ConfirmRequest{
		ShopID: "shop-1",
		HoldID: "233053993",
	})
	if err != nil {
		t.Fatalf("ConfirmHold: %v", err)
	}
	if !res.Confirmed || res.ReservationID != "987654321" {
		t.Fatalf("unexpected ConfirmResult: %+v", res)
	}
}

func TestConfirmHold_RetriesAfterCloudflareChallenge(t *testing.T) {
	var attempts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		if !strings.Contains(r.Header.Get("Cookie"), "cf_clearance=fresh") {
			w.Header().Set("cf-mitigated", "challenge")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte("<html><title>Just a moment...</title></html>"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"reservationSeq": 12345},
		})
	}))
	defer srv.Close()

	client, err := transport.NewClient(config.DefaultConfig().TLS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	ep := config.EndpointsConfig{
		BaseURL: srv.URL,
		Endpoints: config.EndpointSet{
			HoldSlot: config.HoldSlotEndpoint{BodyTemplate: `{}`},
			ConfirmSlot: config.ConfirmSlotEndpoint{
				Enabled:                true,
				Method:                 "POST",
				Path:                   "/api/create",
				BodyTemplate:           `{"resp2":"{{.Extra.resp2}}"}`,
				ReservationIDJSONField: "data.reservationSeq",
			},
		},
	}
	prov, err := provider.NewTemplateProvider(ep, client, "x-ct-a=keep")
	if err != nil {
		t.Fatalf("NewTemplateProvider: %v", err)
	}
	solver := &fakeSolver{res: captcha.Result{
		OK:             true,
		CookieHeader:   "cf_clearance=fresh; __cf_bm=bm",
		HasCFClearance: true,
		HasCFBM:        true,
		CookieCount:    2,
	}}
	prov.SetCaptchaSolver(solver)

	res, err := prov.ConfirmHold(context.Background(), provider.ConfirmRequest{ShopID: "shop-1", HoldID: "1"})
	if err != nil {
		t.Fatalf("ConfirmHold: %v", err)
	}
	if !res.Confirmed || res.ReservationID != "12345" {
		t.Fatalf("unexpected result: %+v", res)
	}
	if solver.calls.Load() != 1 {
		t.Fatalf("expected solver to be called once, got %d", solver.calls.Load())
	}
	if attempts.Load() != 2 {
		t.Fatalf("expected one challenge + one retry, got %d requests", attempts.Load())
	}
}
