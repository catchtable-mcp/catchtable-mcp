#!/usr/bin/env python3
"""
Cloudflare Turnstile solver for CatchTable.

CatchTable's frontend runs an invisible Turnstile preclearance widget with the
public sitekey below. When Cloudflare answers a reservation API request with
`cf-mitigated: challenge`, the browser renders the widget once and retries the
request with the fresh clearance cookies.

This script reproduces that browser step with Playwright, merges the resulting
cookies with the existing `CATCHTABLE_COOKIE` in `.env` (keeping the login
cookie `x-ct-a`), and can optionally apply them to `.env` and restart the
local server. Use `--json` to emit a machine-readable result for the Go server.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import tempfile
from pathlib import Path

ROOT_DIR = Path(__file__).resolve().parent.parent
ENV_PATH = ROOT_DIR / ".env"
PROFILE_DIR = ROOT_DIR / "scripts" / ".chrome-profile"
DEFAULT_URL = "https://app.catchtable.co.kr/"
DEFAULT_SITEKEY = "0x4AAAAAAGm21uEPY32Fv-p7"
TURNSTILE_SCRIPT_URL = "https://challenges.cloudflare.com/turnstile/v0/api.js?render=explicit"

SOLVE_JS = """
async ({ sitekey, scriptUrl, timeoutMs }) => {
  const loadSdk = () => new Promise((resolve, reject) => {
    if (window.turnstile) return resolve(window.turnstile);
    const existing = document.querySelector('script[data-ct-turnstile]');
    if (existing) {
      existing.addEventListener('load', () => resolve(window.turnstile), { once: true });
      existing.addEventListener('error', () => reject(new Error('sdk load error')), { once: true });
      return;
    }
    const script = document.createElement('script');
    script.src = scriptUrl;
    script.async = true;
    script.dataset.ctTurnstile = '1';
    const timer = setTimeout(() => reject(new Error('sdk load timeout')), 8000);
    script.onload = () => {
      clearTimeout(timer);
      window.turnstile ? resolve(window.turnstile) : reject(new Error('sdk missing'));
    };
    script.onerror = () => {
      clearTimeout(timer);
      reject(new Error('sdk load error'));
    };
    document.head.appendChild(script);
  });

  let turnstile;
  try {
    turnstile = await loadSdk();
  } catch (err) {
    return { ok: false, error: String(err) };
  }

  return await new Promise((resolve) => {
    const host = document.createElement('div');
    host.id = 'ct-turnstile-solver-host';
    document.body.appendChild(host);

    let finished = false;
    let widgetId;
    const finish = (result) => {
      if (finished) return;
      finished = true;
      clearTimeout(timer);
      try {
        if (widgetId !== undefined) turnstile.remove(widgetId);
      } catch (_) {}
      try {
        host.remove();
      } catch (_) {}
      resolve(result);
    };

    const timer = setTimeout(() => finish({ ok: false, error: 'timeout' }), timeoutMs);
    try {
      widgetId = turnstile.render(host, {
        sitekey,
        callback: (token) => finish({ ok: true, token: typeof token === 'string' ? token : '' }),
        'error-callback': (code) => finish({ ok: false, error: 'challengeError', code: code ?? null }),
        'timeout-callback': () => finish({ ok: false, error: 'timeoutCallback' }),
        'response-field': false,
        'refresh-expired': 'never',
        retry: 'never',
      });
      if (widgetId === undefined) finish({ ok: false, error: 'sdkError' });
    } catch (err) {
      finish({ ok: false, error: String(err) });
    }
  });
}
"""


def read_env_var(env_file: Path, key: str, default: str = "") -> str:
    if not env_file.exists():
        return default
    prefix = f"{key}="
    for line in env_file.read_text(encoding="utf-8").splitlines():
        if line.startswith(prefix):
            return line[len(prefix):].strip()
    return default


def upsert_env_var(env_file: Path, key: str, value: str) -> None:
    if not env_file.exists():
        env_file.write_text("", encoding="utf-8")
    lines = env_file.read_text(encoding="utf-8").splitlines()
    pattern = re.compile(rf"^{re.escape(key)}=")
    replaced = False
    new_lines: list[str] = []
    for line in lines:
        if pattern.match(line):
            new_lines.append(f"{key}={value}")
            replaced = True
        else:
            new_lines.append(line)
    if not replaced:
        new_lines.append(f"{key}={value}")
    env_file.write_text("\n".join(new_lines) + "\n", encoding="utf-8")


def parse_cookie_header(header: str) -> dict[str, str]:
    cookies: dict[str, str] = {}
    for part in header.split(";"):
        name, sep, value = part.strip().partition("=")
        if sep and name:
            cookies[name.strip()] = value.strip()
    return cookies


def merge_cookie_headers(base: str, fresh: str) -> str:
    merged = parse_cookie_header(base)
    merged.update(parse_cookie_header(fresh))
    return "; ".join(f"{name}={value}" for name, value in merged.items())


def collect_catchtable_cookies(context) -> dict[str, str]:
    cookies: dict[str, str] = {}
    for cookie in context.cookies():
        domain = str(cookie.get("domain") or "")
        name = str(cookie.get("name") or "")
        value = str(cookie.get("value") or "")
        if not name or not value:
            continue
        if "catchtable.co.kr" not in domain:
            continue
        cookies[name] = value
    return cookies


def launch_context(playwright, profile_dir: Path, headless: bool, fresh_profile: bool):
    launch_args = [
        "--disable-blink-features=AutomationControlled",
        "--disable-features=IsolateOrigins,site-per-process",
    ]
    common = {
        "headless": headless,
        "viewport": {"width": 1280, "height": 900},
        "args": launch_args,
    }
    tmp_dir: str | None = None
    user_data_dir: str
    if fresh_profile:
        tmp_dir = tempfile.mkdtemp(prefix="ct-turnstile-")
        user_data_dir = tmp_dir
    else:
        profile_dir.mkdir(parents=True, exist_ok=True)
        user_data_dir = str(profile_dir)

    attempts = [
        {"user_data_dir": user_data_dir, "channel": "chrome", **common},
        {"user_data_dir": user_data_dir, **common},
    ]
    last_err: Exception | None = None
    for kwargs in attempts:
        try:
            context = playwright.chromium.launch_persistent_context(**kwargs)
            context.add_init_script(
                "Object.defineProperty(navigator, 'webdriver', { get: () => undefined });"
            )
            return context, tmp_dir
        except Exception as exc:  # pragma: no cover - depends on local Chrome
            last_err = exc
            continue

    # Existing profile can be locked by another Chrome instance; retry with a temp profile.
    tmp_dir = tmp_dir or tempfile.mkdtemp(prefix="ct-turnstile-")
    try:
        context = playwright.chromium.launch_persistent_context(
            user_data_dir=tmp_dir,
            headless=headless,
            viewport={"width": 1280, "height": 900},
            args=launch_args,
        )
        context.add_init_script(
            "Object.defineProperty(navigator, 'webdriver', { get: () => undefined });"
        )
        return context, tmp_dir
    except Exception:
        raise last_err or RuntimeError("failed to launch browser")


def solve(args: argparse.Namespace) -> dict:
    from playwright.sync_api import sync_playwright

    env_cookie = os.environ.get("CATCHTABLE_COOKIE") or read_env_var(ENV_PATH, "CATCHTABLE_COOKIE")
    result: dict = {
        "ok": False,
        "url": args.url,
        "sitekey": args.sitekey,
        "has_cf_clearance": False,
        "has_cf_bm": False,
        "cookie_count": 0,
        "cookie_header": "",
        "turnstile": {},
    }

    with sync_playwright() as p:
        context, tmp_dir = launch_context(p, PROFILE_DIR, args.headless, args.fresh_profile)
        try:
            page = context.pages[0] if context.pages else context.new_page()
            page.goto(args.url, wait_until="domcontentloaded", timeout=args.navigation_timeout_ms)
            turnstile_result = page.evaluate(
                SOLVE_JS,
                {
                    "sitekey": args.sitekey,
                    "scriptUrl": TURNSTILE_SCRIPT_URL,
                    "timeoutMs": args.timeout_ms,
                },
            )
            result["turnstile"] = turnstile_result or {"ok": False, "error": "empty result"}
            # Let Cloudflare finish writing clearance cookies before reading them.
            page.wait_for_timeout(args.settle_ms)
        finally:
            browser_cookies = collect_catchtable_cookies(context)
            context.close()
            if tmp_dir:
                try:
                    import shutil

                    shutil.rmtree(tmp_dir, ignore_errors=True)
                except Exception:
                    pass

    cookie_header = merge_cookie_headers(
        env_cookie,
        "; ".join(f"{name}={value}" for name, value in browser_cookies.items()),
    )
    cookie_map = parse_cookie_header(cookie_header)
    result["cookie_header"] = cookie_header
    result["cookie_count"] = len(cookie_map)
    result["has_cf_clearance"] = bool(cookie_map.get("cf_clearance"))
    result["has_cf_bm"] = bool(cookie_map.get("__cf_bm"))
    turnstile_ok = bool((result.get("turnstile") or {}).get("ok"))
    result["ok"] = bool(turnstile_ok and cookie_header)

    if not result["ok"]:
        ts = result.get("turnstile") or {}
        result["error"] = str(ts.get("error") or ts.get("code") or "turnstile failed")
    return result


def main() -> int:
    parser = argparse.ArgumentParser(description="Solve CatchTable's Cloudflare Turnstile preclearance challenge")
    parser.add_argument("--url", default=DEFAULT_URL, help="CatchTable page that should host the widget")
    parser.add_argument("--sitekey", default=DEFAULT_SITEKEY, help="Cloudflare Turnstile sitekey")
    parser.add_argument("--timeout-ms", type=int, default=20000, help="Turnstile widget timeout in ms (default 20000)")
    parser.add_argument("--navigation-timeout-ms", type=int, default=30000, help="Page navigation timeout in ms")
    parser.add_argument("--settle-ms", type=int, default=800, help="Wait after Turnstile success before reading cookies")
    parser.add_argument("--fresh-profile", action="store_true", help="Use a temporary browser profile instead of scripts/.chrome-profile")
    parser.add_argument("--headless", action="store_true", help="Run Chrome headless (Turnstile may reject it on some environments; default is headed)")
    parser.add_argument("--json", action="store_true", help="Print a machine-readable JSON result to stdout")
    parser.add_argument("--apply", action="store_true", help="Write the merged cookie header to CATCHTABLE_COOKIE in .env")
    parser.add_argument("--restart", action="store_true", help="With --apply, restart the local catchtable-mcp server via make restart")
    args = parser.parse_args()
    args.headless = bool(args.headless)

    try:
        result = solve(args)
    except Exception as exc:
        result = {"ok": False, "error": str(exc), "cookie_header": "", "cookie_count": 0}

    if args.apply and result.get("cookie_header"):
        upsert_env_var(ENV_PATH, "CATCHTABLE_COOKIE", result["cookie_header"])
        try:
            os.chmod(ENV_PATH, 0o600)
        except OSError:
            pass
        if not args.json:
            print(f".env 업데이트 완료: CATCHTABLE_COOKIE ({result['cookie_count']}개 쿠키)", file=sys.stderr)
        if args.restart:
            subprocess.run(
                ["make", "restart"],
                cwd=str(ROOT_DIR),
                check=True,
            )

    if args.json:
        print(json.dumps(result, ensure_ascii=False))
    else:
        if result.get("ok"):
            print(
                "Turnstile 해결 완료: "
                f"cookies={result['cookie_count']}, "
                f"cf_clearance={result['has_cf_clearance']}, "
                f"__cf_bm={result['has_cf_bm']}",
                file=sys.stderr,
            )
        else:
            print(f"Turnstile 해결 실패: {result.get('error', 'unknown error')}", file=sys.stderr)

    return 0 if result.get("ok") else 1


if __name__ == "__main__":
    raise SystemExit(main())
