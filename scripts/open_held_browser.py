#!/usr/bin/env python3
"""
Human-in-the-loop helper for catchtable-mcp.

Watches local MCP `list_jobs(status_filter="HELD")` and opens the held
reservation URL in the user's default browser (or persistent Playwright Chrome
with `--playwright`) so the user can manually complete verification and payment.
Does not automate or bypass any CAPTCHA, anti-bot challenge, or payment.
"""

from __future__ import annotations

import argparse
import json
import sys
import time
import urllib.request
import webbrowser
from pathlib import Path

ROOT_DIR = Path(__file__).resolve().parent.parent
ENV_PATH = ROOT_DIR / ".env"
PROFILE_DIR = ROOT_DIR / "scripts" / ".chrome-profile"


def read_env_var(env_file: Path, key: str, default: str = "") -> str:
    if not env_file.exists():
        return default
    prefix = f"{key}="
    for line in env_file.read_text(encoding="utf-8").splitlines():
        if line.startswith(prefix):
            return line[len(prefix):].strip()
    return default


def fetch_held_jobs(mcp_url: str, token: str) -> list[dict]:
    sid: str | None = None

    def call(method: str, params: dict, req_id: int) -> dict:
        nonlocal sid
        body = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}).encode()
        headers = {"Content-Type": "application/json", "Authorization": f"Bearer {token}"}
        if sid:
            headers["Mcp-Session-Id"] = sid
        req = urllib.request.Request(mcp_url, data=body, headers=headers, method="POST")
        with urllib.request.urlopen(req, timeout=10) as resp:
            sid = resp.headers.get("Mcp-Session-Id") or sid
            return json.loads(resp.read().decode())

    call(
        "initialize",
        {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "held-watcher", "version": "1.0"}},
        1,
    )
    res = call("tools/call", {"name": "list_jobs", "arguments": {"status_filter": "HELD", "limit": 10}}, 2)
    payload = json.loads(res["result"]["content"][0]["text"])
    return payload.get("jobs") or []


def build_target_url(job: dict) -> str:
    result = job.get("result") or {}
    if result.get("payment_url"):
        return str(result["payment_url"])
    date_str = str(job.get("target_date", "")).replace("-", "")
    yymmdd = date_str[2:] if len(date_str) == 8 else date_str
    shop_id = str(job.get("shop_id", ""))
    party_size = int(job.get("party_size", 2) or 2)
    return f"https://app.catchtable.co.kr/ct/shop/{shop_id}?date={yymmdd}&personCount={party_size}"


def main() -> int:
    parser = argparse.ArgumentParser(description="Open newly HELD jobs in browser for manual confirmation")
    parser.add_argument("--interval", type=float, default=3.0, help="Poll interval in seconds (default: 3.0)")
    parser.add_argument("--include-existing", action="store_true", help="Also open already-HELD jobs on startup")
    parser.add_argument("--playwright", action="store_true", help="Use scripts/.chrome-profile via Playwright instead of default OS browser")
    args = parser.parse_args()

    token = read_env_var(ENV_PATH, "MCP_AUTH_TOKEN", "change-me-to-a-strong-random-token")
    addr = read_env_var(ENV_PATH, "MCP_HTTP_ADDR", ":8080")
    port = addr.split(":")[-1] if ":" in addr else "8080"
    mcp_url = f"http://127.0.0.1:{port}/mcp"

    seen_ids: set[str] = set()
    if not args.include_existing:
        try:
            for j in fetch_held_jobs(mcp_url, token):
                if j.get("id"):
                    seen_ids.add(j["id"])
        except Exception as exc:
            print(f"초기 HELD 목록 조회 대기 중 ({exc})", file=sys.stderr)

    print(f"HELD 작업 감시 시작 ({mcp_url}) — 새 선점 발생 시 브라우저를 엽니다.", file=sys.stderr)

    if not args.playwright:
        try:
            while True:
                try:
                    for job in fetch_held_jobs(mcp_url, token):
                        jid = job.get("id")
                        if not jid or jid in seen_ids:
                            continue
                        seen_ids.add(jid)
                        target_url = build_target_url(job)
                        print(f"[HELD 감지] {job.get('shop_name')} ({jid}) -> 브라우저 열기: {target_url}", file=sys.stderr)
                        webbrowser.open(target_url, new=2)
                except Exception as exc:
                    print(f"폴링 오류: {exc}", file=sys.stderr)
                time.sleep(args.interval)
        except KeyboardInterrupt:
            print("\n감시 종료", file=sys.stderr)
        return 0

    from playwright.sync_api import sync_playwright

    with sync_playwright() as p:
        PROFILE_DIR.mkdir(parents=True, exist_ok=True)
        try:
            context = p.chromium.launch_persistent_context(
                user_data_dir=str(PROFILE_DIR),
                channel="chrome",
                headless=False,
                viewport={"width": 1280, "height": 900},
            )
        except Exception:
            context = p.chromium.launch_persistent_context(
                user_data_dir=str(PROFILE_DIR),
                headless=False,
                viewport={"width": 1280, "height": 900},
            )

        try:
            while True:
                try:
                    for job in fetch_held_jobs(mcp_url, token):
                        jid = job.get("id")
                        if not jid or jid in seen_ids:
                            continue
                        seen_ids.add(jid)
                        target_url = build_target_url(job)
                        print(f"[HELD 감지] {job.get('shop_name')} ({jid}) -> 브라우저 열기: {target_url}", file=sys.stderr)
                        page = context.new_page()
                        page.goto(target_url, wait_until="domcontentloaded")
                        page.bring_to_front()
                except Exception as exc:
                    print(f"폴링 오류: {exc}", file=sys.stderr)
                time.sleep(args.interval)
        except KeyboardInterrupt:
            print("\n감시 종료", file=sys.stderr)
        finally:
            context.close()

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
