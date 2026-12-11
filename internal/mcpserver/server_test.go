package mcpserver_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/mcpserver"
)

func TestHTTPMux_HealthAndAuth(t *testing.T) {
	mcpSrv := mcpserver.NewMCPServer(mcpserver.Dependencies{
		Config: config.DefaultConfig(),
	})
	handler, _ := mcpserver.NewHTTPMux(mcpSrv, nil, "super-secret-token")

	// /healthz -> 200
	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /healthz 200, got %d", rec.Code)
	}

	// /readyz without DB -> 503
	req = httptest.NewRequest(http.MethodGet, "/readyz", nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected /readyz 503 with nil store, got %d", rec.Code)
	}

	// /mcp without token -> 401
	initBody, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "initialize",
		"params": map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{},
			"clientInfo":      map[string]any{"name": "test", "version": "1.0"},
		},
	})
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected /mcp without auth to return 401, got %d", rec.Code)
	}

	// /mcp with wrong token -> 401
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer wrong-token")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected /mcp with wrong token to return 401, got %d", rec.Code)
	}

	// /mcp with valid Bearer token -> 200
	req = httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(initBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer super-secret-token")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected /mcp with valid token to return 200, got %d (%s)", rec.Code, rec.Body.String())
	}
}
