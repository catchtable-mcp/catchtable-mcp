package captcha_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"catchtable-sniper-mcp/internal/captcha"
)

func TestMergeCookieHeader(t *testing.T) {
	got := captcha.MergeCookieHeader("x-ct-a=old; keep=1", "x-ct-a=new; cf_clearance=abc")
	cookies := captcha.ParseCookieHeader(got)
	if cookies["x-ct-a"] != "new" {
		t.Fatalf("expected fresh x-ct-a, got %q", cookies["x-ct-a"])
	}
	if cookies["keep"] != "1" {
		t.Fatalf("expected base cookie to be preserved, got %q", cookies["keep"])
	}
	if cookies["cf_clearance"] != "abc" {
		t.Fatalf("expected fresh cf_clearance, got %q", cookies["cf_clearance"])
	}
}

func TestScriptSolver_ParsesJSON(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake_solver.sh")
	body := `#!/bin/sh
printf '%s\n' '{"ok":true,"cookie_header":"x-ct-a=1; cf_clearance=xyz","has_cf_clearance":true,"has_cf_bm":true,"cookie_count":2}'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	solver := captcha.NewScriptSolver(script, "sh", 5*time.Second, "", nil)
	res, err := solver.Solve(context.Background())
	if err != nil {
		t.Fatalf("Solve: %v", err)
	}
	if !res.OK || !res.HasCFClearance || res.CookieCount != 2 {
		t.Fatalf("unexpected result: %+v", res)
	}
	if res.CookieHeader != "x-ct-a=1; cf_clearance=xyz" {
		t.Fatalf("unexpected cookie header: %q", res.CookieHeader)
	}
}

func TestScriptSolver_PropagatesError(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "fake_solver.sh")
	body := `#!/bin/sh
printf '%s\n' '{"ok":false,"error":"challengeError"}'
exit 1
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	solver := captcha.NewScriptSolver(script, "sh", 5*time.Second, "", nil)
	if _, err := solver.Solve(context.Background()); err == nil {
		t.Fatal("expected solver error")
	}
}
