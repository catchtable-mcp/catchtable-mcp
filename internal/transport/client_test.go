package transport_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/mockserver"
	"catchtable-sniper-mcp/internal/transport"
)

func TestClientKeepAliveReuseAndPrewarm(t *testing.T) {
	ms := mockserver.New(mockserver.Options{
		OpenAt: time.Now().Add(10 * time.Second),
	})
	srv := httptest.NewUnstartedServer(ms.Handler())
	srv.Config.ConnState = ms.ConnState
	srv.Start()
	defer srv.Close()

	client, err := transport.NewClient(config.TLSConfig{
		ClientProfile: "safari_ios_18_0",
		TimeoutMS:     3000,
		KeepAlive:     true,
	})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx := context.Background()
	headers := map[string]string{
		"accept":     "application/json",
		"user-agent": "sniper-test",
	}
	order := []string{"accept", "user-agent"}

	if err := client.Prewarm(ctx, fhttp.MethodHead, srv.URL+"/api/v1/health", headers, order); err != nil {
		t.Fatalf("Prewarm: %v", err)
	}

	const calls = 8
	for range calls {
		resp, err := client.Do(ctx, fhttp.MethodGet, srv.URL+"/api/v1/health", headers, order, nil)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("expected 200, got %d", resp.StatusCode)
		}
	}

	if got := ms.TotalReqCount(); got != calls+1 {
		t.Fatalf("expected %d total requests, got %d", calls+1, got)
	}
	if conns := ms.NewConnCount(); conns != 1 {
		t.Fatalf("expected Keep-Alive connection reuse (1 TCP conn), got %d", conns)
	}
}

func TestClientDoesNotFollowRedirects(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/target", http.StatusFound)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client, err := transport.NewClient(config.DefaultConfig().TLS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	resp, err := client.Do(context.Background(), fhttp.MethodGet, srv.URL+"/redirect", nil, nil, nil)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("expected 302 without following redirect, got %d", resp.StatusCode)
	}
}
