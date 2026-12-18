package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"catchtable-sniper-mcp/internal/captcha"
	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/mcpserver"
	"catchtable-sniper-mcp/internal/notify"
	"catchtable-sniper-mcp/internal/provider"
	"catchtable-sniper-mcp/internal/scheduler"
	"catchtable-sniper-mcp/internal/store"
	"catchtable-sniper-mcp/internal/transport"
	"catchtable-sniper-mcp/internal/worker"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))
	slog.SetDefault(logger)

	envPath := os.Getenv("ENV_FILE")
	if envPath == "" {
		envPath = ".env"
	}
	config.LoadDotEnv(envPath)

	cfgPath := os.Getenv("CONFIG_PATH")
	if cfgPath == "" {
		if _, err := os.Stat("configs/config.yaml"); err == nil {
			cfgPath = "configs/config.yaml"
		}
	} else if _, err := os.Stat(cfgPath); os.IsNotExist(err) && cfgPath == "/app/configs/config.yaml" {
		logger.Warn("config.yaml not found, falling back to config.example.yaml")
		cfgPath = "/app/configs/config.example.yaml"
	}
	cfg, err := config.LoadConfig(cfgPath)
	if err != nil {
		logger.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	epPath := os.Getenv("ENDPOINTS_PATH")
	if epPath == "" {
		if _, err := os.Stat("configs/endpoints.yaml"); err == nil {
			epPath = "configs/endpoints.yaml"
		} else {
			epPath = "configs/endpoints.example.yaml"
		}
	} else if _, err := os.Stat(epPath); os.IsNotExist(err) && epPath == "/app/configs/endpoints.yaml" {
		logger.Warn("endpoints.yaml not found, falling back to endpoints.example.yaml")
		epPath = "/app/configs/endpoints.example.yaml"
	}
	epCfg, err := config.LoadEndpoints(epPath)
	if err != nil {
		logger.Error("failed to load endpoints config", "err", err)
		os.Exit(1)
	}

	initCtx, initCancel := context.WithTimeout(context.Background(), 15*time.Second)
	st, err := store.New(initCtx, cfg.DatabaseURL)
	if err != nil {
		initCancel()
		logger.Error("failed to connect to postgres", "err", err)
		os.Exit(1)
	}
	if err := st.Migrate(initCtx); err != nil {
		initCancel()
		st.Close()
		logger.Error("failed to run migrations", "err", err)
		os.Exit(1)
	}

	tlsClient, err := transport.NewClient(cfg.TLS)
	if err != nil {
		initCancel()
		st.Close()
		logger.Error("failed to initialize tls client", "err", err)
		os.Exit(1)
	}

	prov, err := provider.NewTemplateProvider(epCfg, tlsClient, cfg.CatchTableCookie, cfg.CatchTableAuthorization, cfg.CatchTableDeviceID)
	if err != nil {
		initCancel()
		st.Close()
		logger.Error("failed to initialize provider", "err", err)
		os.Exit(1)
	}

	if cfg.Captcha.Enabled && strings.TrimSpace(cfg.Captcha.SolverScript) != "" {
		scriptPath := cfg.Captcha.SolverScript
		if info, statErr := os.Stat(scriptPath); statErr == nil && !info.IsDir() {
			solver := captcha.NewScriptSolver(
				scriptPath,
				cfg.Captcha.PythonBin,
				time.Duration(cfg.Captcha.TimeoutMS)*time.Millisecond,
				cfg.Captcha.SiteKey,
				logger,
			)
			prov.SetCaptchaSolver(solver)
			logger.Info("captcha solver enabled", "script", scriptPath, "python", cfg.Captcha.PythonBin)
		} else {
			logger.Warn("captcha solver disabled: script not found", "script", scriptPath)
		}
	}

	notifier := notify.NewWebhookNotifier(cfg)
	engine := worker.NewEngine(cfg, tlsClient, prov, worker.NewGCGuard(), logger)
	sched := scheduler.New(st, engine, notifier, logger)

	rescheduled, missed, err := sched.Recover(initCtx)
	initCancel()
	if err != nil {
		logger.Error("failed to recover jobs on startup", "err", err)
		sched.Shutdown(context.Background())
		st.Close()
		os.Exit(1)
	}
	logger.Info("startup recovery complete",
		"rescheduled", rescheduled,
		"missed", missed,
		"transport", cfg.MCPTransport,
		"cookie_configured", cfg.CatchTableCookie != "",
	)

	mcpSrv := mcpserver.NewMCPServer(mcpserver.Dependencies{
		Config:    cfg,
		Store:     st,
		Scheduler: sched,
		Provider:  prov,
		Client:    tlsClient,
	})

	if cfg.MCPTransport == "stdio" {
		logger.Info("starting MCP server in stdio mode")
		if err := mcpserver.ServeStdio(mcpSrv); err != nil {
			logger.Error("stdio server exited with error", "err", err)
		}
		shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
		sched.Shutdown(shutCtx)
		shutCancel()
		st.Close()
		return
	}

	mux, streamable := mcpserver.NewHTTPMux(mcpSrv, st, cfg.MCPAuthToken)
	httpSrv := &http.Server{
		Addr:              cfg.MCPHTTPAddr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("starting MCP Streamable HTTP server", "addr", cfg.MCPHTTPAddr)
		if err := httpSrv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-sigCtx.Done():
		logger.Info("shutdown signal received")
	case srvErr := <-errCh:
		if srvErr != nil {
			logger.Error("http server error", "err", srvErr)
		}
	}

	shutCtx, shutCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer shutCancel()
	streamable.CloseSessions(shutCtx)
	if err := httpSrv.Shutdown(shutCtx); err != nil {
		logger.Error("http server shutdown error", "err", err)
	}
	sched.Shutdown(shutCtx)
	st.Close()
	logger.Info("catchtable-sniper-mcp stopped cleanly")
}
