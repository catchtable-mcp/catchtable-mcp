package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"catchtable-sniper-mcp/internal/mockserver"
)

func main() {
	addr := flag.String("addr", ":18080", "listen address")
	openInSec := flag.Int("open-in-sec", 10, "seconds from startup until reservations open")
	soldOut := flag.String("sold-out", "", "comma-separated times to mark SOLD_OUT (e.g. 18:00,18:30)")
	requireCookie := flag.String("require-cookie", "", "optional cookie required by /api/v1/session")
	flag.Parse()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))

	soldOutMap := make(map[string]bool)
	for _, t := range strings.Split(*soldOut, ",") {
		t = strings.TrimSpace(t)
		if t != "" {
			soldOutMap[t] = true
		}
	}

	openAt := time.Now().Add(time.Duration(*openInSec) * time.Second)
	ms := mockserver.New(mockserver.Options{
		OpenAt:        openAt,
		SoldOutTimes:  soldOutMap,
		RequireCookie: *requireCookie,
	})

	srv := &http.Server{
		Addr:              *addr,
		Handler:           ms.Handler(),
		ConnState:         ms.ConnState,
		ReadHeaderTimeout: 5 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		logger.Info("mock-server listening",
			"addr", *addr,
			"open_at", openAt.Format(time.RFC3339Nano),
		)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			logger.Error("mock-server error", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	logger.Info("mock-server stopped")
}
