package clock_test

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"

	"catchtable-sniper-mcp/internal/clock"
	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/mockserver"
	"catchtable-sniper-mcp/internal/transport"
)

func TestCalibrateAndMonotonicFireAt(t *testing.T) {
	ms := mockserver.New(mockserver.Options{
		OpenAt: time.Now().Add(5 * time.Second),
	})
	srv := httptest.NewServer(ms.Handler())
	defer srv.Close()

	client, err := transport.NewClient(config.DefaultConfig().TLS)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	res, err := clock.Calibrate(
		context.Background(),
		client,
		fhttp.MethodGet,
		srv.URL+"/api/v1/health",
		nil,
		nil,
		"server_time_ms",
		5,
		20*time.Millisecond,
	)
	if err != nil {
		t.Fatalf("Calibrate: %v", err)
	}
	if res.Samples != 5 {
		t.Fatalf("expected 5 samples, got %d", res.Samples)
	}
	if res.MedianRTT <= 0 {
		t.Fatalf("expected positive median RTT, got %v", res.MedianRTT)
	}
	if res.OffsetMS < -100 || res.OffsetMS > 100 {
		t.Fatalf("expected local clock offset within +-100ms, got %.2fms", res.OffsetMS)
	}

	target := res.NowServer().Add(250 * time.Millisecond)
	fireAt := res.LocalFireAt(target, 5*time.Millisecond)
	waitDur := time.Until(fireAt)
	if waitDur < 150*time.Millisecond || waitDur > 260*time.Millisecond {
		t.Fatalf("unexpected LocalFireAt wait duration: %v", waitDur)
	}
}
