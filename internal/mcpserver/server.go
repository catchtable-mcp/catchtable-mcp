package mcpserver

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"catchtable-sniper-mcp/internal/captcha"
	"catchtable-sniper-mcp/internal/clock"
	"catchtable-sniper-mcp/internal/config"
	"catchtable-sniper-mcp/internal/provider"
	"catchtable-sniper-mcp/internal/scheduler"
	"catchtable-sniper-mcp/internal/store"
	"catchtable-sniper-mcp/internal/transport"
)

// Dependencies bundles the control-plane and execution-plane dependencies needed by MCP tools.
type Dependencies struct {
	Config    config.Config
	Store     *store.Store
	Scheduler *scheduler.Scheduler
	Provider  provider.CatchTableProvider
	Client    *transport.Client
}

// NewMCPServer constructs the MCPServer and registers all 8 CatchTable sniper tools.
func NewMCPServer(deps Dependencies) *server.MCPServer {
	s := server.NewMCPServer(
		"catchtable-sniper-mcp",
		"1.1.0",
		server.WithToolCapabilities(false),
	)

	// 1. search_restaurant
	s.AddTool(
		mcp.NewTool("search_restaurant",
			mcp.WithDescription("Search CatchTable restaurants by name or keyword and return shop_id and open policy."),
			mcp.WithString("query", mcp.Required(), mcp.Description("Restaurant name or search keyword")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			query, err := req.RequireString("query")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			items, err := deps.Provider.SearchRestaurants(ctx, query)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(map[string]any{"restaurants": items, "count": len(items)})
		},
	)

	// 2. check_session
	s.AddTool(
		mcp.NewTool("check_session",
			mcp.WithDescription("Verify whether the configured CatchTable session cookie is valid and return masked account info."),
		),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			status, err := deps.Provider.CheckSession(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(status)
		},
	)

	// 2b. solve_captcha
	s.AddTool(
		mcp.NewTool("solve_captcha",
			mcp.WithDescription("Solve CatchTable's Cloudflare Turnstile anti-bot preclearance in a real browser and refresh session cookies. Use when confirm/hold requests are blocked by cf-mitigated challenge."),
		),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			refresher, ok := deps.Provider.(interface {
				RefreshCaptcha(context.Context) (captcha.Result, error)
			})
			if !ok {
				return mcp.NewToolResultError("captcha solver is not supported by the configured provider"), nil
			}
			res, err := refresher.RefreshCaptcha(ctx)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(map[string]any{
				"solved":           true,
				"has_cf_clearance": res.HasCFClearance,
				"has_cf_bm":        res.HasCFBM,
				"cookie_count":     res.CookieCount,
			})
		},
	)

	// 3. calibrate_clock
	s.AddTool(
		mcp.NewTool("calibrate_clock",
			mcp.WithDescription("Measure network RTT and server clock offset (ms) against the configured target host."),
		),
		func(ctx context.Context, _ mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			probe := deps.Provider.ClockProbeSpec()
			res, err := clock.Calibrate(
				ctx,
				deps.Client,
				probe.Method,
				probe.URL,
				probe.Headers,
				probe.HeaderOrder,
				probe.ServerTimeJSONField,
				deps.Config.Clock.Samples,
				time.Duration(deps.Config.Clock.SampleIntervalMS)*time.Millisecond,
			)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(res)
		},
	)

	// 4. schedule_reservation
	s.AddTool(
		mcp.NewTool("schedule_reservation",
			mcp.WithDescription("Persist and schedule a high-precision CatchTable reservation sniping job."),
			mcp.WithString("shop_id", mcp.Required(), mcp.Description("CatchTable shop_id, slug, or full shop URL (resolved automatically when resolve_shop is configured)")),
			mcp.WithString("shop_name", mcp.Required(), mcp.Description("Restaurant display name")),
			mcp.WithString("date", mcp.Required(), mcp.Description("Target reservation date in YYYY-MM-DD format")),
			mcp.WithArray("preferred_times", mcp.Required(), mcp.WithStringItems(), mcp.Description("Ordered list of preferred times (e.g. [\"18:00\", \"19:00\"] or [\"1800\"])")),
			mcp.WithNumber("party_size", mcp.Required(), mcp.Description("Number of guests (>= 1)")),
			mcp.WithString("table_type", mcp.Description("Optional seating table type (e.g. H for Hall, B for Bar)")),
			mcp.WithString("mode", mcp.Description("Reservation mode defined in endpoints.yaml (default 'dining'; e.g. 'dining', 'waiting')")),
			mcp.WithBoolean("auto_confirm", mcp.Description("When true and confirm_slot is enabled in endpoints.yaml, automatically execute post-hold confirmation/payment after HELD")),
			mcp.WithString("open_at_iso", mcp.Required(), mcp.Description("Reservation open timestamp in RFC3339/ISO8601 format (e.g. 2026-12-24T00:00:00+09:00)")),
			mcp.WithNumber("lead_time_ms", mcp.Description("Optional pre-fire lead time in milliseconds (default from config)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			shopID, err := req.RequireString("shop_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			shopName, err := req.RequireString("shop_name")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if deps.Provider != nil && (strings.Contains(shopID, "http") || !strings.Contains(shopID, "-")) {
				if resolved, resErr := deps.Provider.ResolveShop(ctx, shopID); resErr == nil && resolved.ShopID != "" {
					shopID = resolved.ShopID
					if resolved.ShopName != "" {
						shopName = resolved.ShopName
					}
				}
			}
			targetDate, err := req.RequireString("date")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			if _, parseErr := time.Parse("2006-01-02", targetDate); parseErr != nil {
				return mcp.NewToolResultError("invalid date format: expected YYYY-MM-DD"), nil
			}
			preferredTimes, err := req.RequireStringSlice("preferred_times")
			if err != nil || len(preferredTimes) == 0 {
				return mcp.NewToolResultError("preferred_times must be a non-empty string array"), nil
			}
			partySize, err := req.RequireInt("party_size")
			if err != nil || partySize <= 0 {
				return mcp.NewToolResultError("party_size must be an integer >= 1"), nil
			}
			tableType := strings.TrimSpace(req.GetString("table_type", ""))
			mode := strings.ToLower(strings.TrimSpace(req.GetString("mode", "dining")))
			if mode == "" {
				mode = "dining"
			}
			autoConfirm := req.GetBool("auto_confirm", false)
			openAtISO, err := req.RequireString("open_at_iso")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			openAt, parseErr := time.Parse(time.RFC3339Nano, openAtISO)
			if parseErr != nil {
				return mcp.NewToolResultError("invalid open_at_iso: expected RFC3339/ISO8601 timestamp"), nil
			}
			leadTimeMS := req.GetInt("lead_time_ms", deps.Config.Sniper.DefaultLeadTimeMS)
			if leadTimeMS < 0 {
				leadTimeMS = deps.Config.Sniper.DefaultLeadTimeMS
			}

			job := store.ReservationJob{
				ID:             uuid.New(),
				Mode:           mode,
				ShopID:         shopID,
				ShopName:       shopName,
				TargetDate:     targetDate,
				PreferredTimes: preferredTimes,
				PartySize:      partySize,
				TableType:      tableType,
				AutoConfirm:    autoConfirm,
				OpenAt:         openAt,
				LeadTimeMS:     leadTimeMS,
				Status:         "SCHEDULED",
			}
			if err := deps.Scheduler.Schedule(ctx, job); err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(map[string]any{
				"job_id":  job.ID.String(),
				"status":  job.Status,
				"open_at": job.OpenAt.Format(time.RFC3339Nano),
			})
		},
	)

	// 5. list_jobs
	s.AddTool(
		mcp.NewTool("list_jobs",
			mcp.WithDescription("List scheduled or completed reservation jobs, optionally filtered by status."),
			mcp.WithString("status_filter", mcp.Description("Optional status filter: SCHEDULED, PREPARING, RUNNING, HELD, FAILED, BLOCKED, CANCELLED")),
			mcp.WithNumber("limit", mcp.Description("Maximum number of jobs to return (default 20, max 100)")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			statusFilter := req.GetString("status_filter", "")
			limit := req.GetInt("limit", 20)
			jobs, err := deps.Store.ListJobs(ctx, statusFilter, limit)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(map[string]any{"jobs": jobs, "count": len(jobs)})
		},
	)

	// 6. get_job_result
	s.AddTool(
		mcp.NewTool("get_job_result",
			mcp.WithDescription("Fetch detailed outcome and per-attempt latency/arrival_delta_ms telemetry for a job."),
			mcp.WithString("job_id", mcp.Required(), mcp.Description("UUID of the reservation job")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			rawID, err := req.RequireString("job_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			id, err := uuid.Parse(rawID)
			if err != nil {
				return mcp.NewToolResultError("invalid job_id UUID"), nil
			}
			job, attempts, err := deps.Store.GetJobWithAttempts(ctx, id)
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(map[string]any{
				"job":      job,
				"attempts": attempts,
			})
		},
	)

	// 7. cancel_job
	s.AddTool(
		mcp.NewTool("cancel_job",
			mcp.WithDescription("Cancel a pending reservation sniping job and mark it CANCELLED in PostgreSQL."),
			mcp.WithString("job_id", mcp.Required(), mcp.Description("UUID of the reservation job to cancel")),
		),
		func(ctx context.Context, req mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			rawID, err := req.RequireString("job_id")
			if err != nil {
				return mcp.NewToolResultError(err.Error()), nil
			}
			id, err := uuid.Parse(rawID)
			if err != nil {
				return mcp.NewToolResultError("invalid job_id UUID"), nil
			}
			if err := deps.Scheduler.Cancel(ctx, id); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return mcp.NewToolResultError("job not found"), nil
				}
				return mcp.NewToolResultError(err.Error()), nil
			}
			return jsonToolResult(map[string]any{
				"job_id": id.String(),
				"status": "CANCELLED",
			})
		},
	)

	return s
}

// NewHTTPMux builds the Streamable HTTP mux with /mcp (Bearer auth), /healthz, and /readyz.
func NewHTTPMux(mcpSrv *server.MCPServer, st *store.Store, authToken string) (http.Handler, *server.StreamableHTTPServer) {
	streamable := server.NewStreamableHTTPServer(mcpSrv)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if st == nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable"}`))
			return
		}
		pingCtx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if err := st.Ping(pingCtx); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"status":"unavailable"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ready"}`))
	})
	mux.Handle("/mcp", bearerAuthMiddleware(authToken, streamable))
	return mux, streamable
}

// ServeStdio runs the MCP server over stdin/stdout (stdout reserved strictly for JSON-RPC frames).
func ServeStdio(mcpSrv *server.MCPServer) error {
	return server.ServeStdio(mcpSrv)
}

func bearerAuthMiddleware(expectedToken string, next http.Handler) http.Handler {
	expected := []byte(expectedToken)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if len(expected) == 0 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		auth := r.Header.Get("Authorization")
		const prefix = "Bearer "
		if !strings.HasPrefix(auth, prefix) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		got := []byte(strings.TrimPrefix(auth, prefix))
		if subtle.ConstantTimeCompare(got, expected) != 1 {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func jsonToolResult(v any) (*mcp.CallToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return mcp.NewToolResultError(err.Error()), nil
	}
	return mcp.NewToolResultText(string(b)), nil
}
