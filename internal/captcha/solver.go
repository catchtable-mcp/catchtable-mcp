package captcha

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// Result describes the outcome of a captcha/Turnstile clearance solve.
type Result struct {
	OK             bool   `json:"ok"`
	CookieHeader   string `json:"cookie_header"`
	HasCFClearance bool   `json:"has_cf_clearance"`
	HasCFBM        bool   `json:"has_cf_bm"`
	CookieCount    int    `json:"cookie_count"`
	Error          string `json:"error,omitempty"`
}

// Solver resolves a CatchTable anti-bot challenge and returns fresh cookies.
type Solver interface {
	Solve(ctx context.Context) (Result, error)
}

// ScriptSolver invokes a Playwright/Python script that solves Cloudflare Turnstile.
// Solves are serialized because a persistent browser profile cannot be opened concurrently.
type ScriptSolver struct {
	pythonBin  string
	scriptPath string
	timeout    time.Duration
	siteKey    string
	logger     *slog.Logger

	mu sync.Mutex
}

// NewScriptSolver creates a solver that runs `pythonBin scriptPath --json`.
func NewScriptSolver(scriptPath, pythonBin string, timeout time.Duration, siteKey string, logger *slog.Logger) *ScriptSolver {
	if strings.TrimSpace(pythonBin) == "" {
		pythonBin = "python3"
	}
	if timeout <= 0 {
		timeout = 45 * time.Second
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &ScriptSolver{
		pythonBin:  pythonBin,
		scriptPath: strings.TrimSpace(scriptPath),
		timeout:    timeout,
		siteKey:    strings.TrimSpace(siteKey),
		logger:     logger,
	}
}

// Solve runs the browser-based Turnstile solver and parses its JSON result.
func (s *ScriptSolver) Solve(ctx context.Context) (Result, error) {
	if s == nil || s.scriptPath == "" {
		return Result{}, fmt.Errorf("captcha solver script is not configured")
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	solveCtx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()

	args := []string{s.scriptPath, "--json"}
	if s.siteKey != "" {
		args = append(args, "--sitekey", s.siteKey)
	}
	cmd := exec.CommandContext(solveCtx, s.pythonBin, args...)
	cmd.Env = append(os.Environ(), "PYTHONUNBUFFERED=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	start := time.Now()
	runErr := cmd.Run()
	if solveCtx.Err() != nil {
		return Result{}, fmt.Errorf("captcha solver timed out after %s: %w", s.timeout, solveCtx.Err())
	}

	trimmed := bytes.TrimSpace(stdout.Bytes())
	var res Result
	if len(trimmed) > 0 {
		if err := json.Unmarshal(trimmed, &res); err != nil {
			return Result{}, fmt.Errorf("decode captcha solver output: %w (stdout=%q)", err, truncateForLog(trimmed, 256))
		}
	}
	if runErr != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = res.Error
		}
		if detail != "" {
			return res, fmt.Errorf("captcha solver failed: %w: %s", runErr, truncateForLog([]byte(detail), 512))
		}
		return res, fmt.Errorf("captcha solver failed: %w", runErr)
	}
	if !res.OK {
		if res.Error != "" {
			return res, fmt.Errorf("captcha solver returned not ok: %s", res.Error)
		}
		return res, fmt.Errorf("captcha solver returned not ok")
	}
	if strings.TrimSpace(res.CookieHeader) == "" {
		return res, fmt.Errorf("captcha solver returned empty cookie header")
	}

	s.logger.Info("captcha solver completed",
		"duration_ms", time.Since(start).Milliseconds(),
		"cookie_count", res.CookieCount,
		"has_cf_clearance", res.HasCFClearance,
		"has_cf_bm", res.HasCFBM,
	)
	return res, nil
}

func truncateForLog(b []byte, maxLen int) string {
	if len(b) <= maxLen {
		return string(b)
	}
	return string(b[:maxLen]) + "..."
}
