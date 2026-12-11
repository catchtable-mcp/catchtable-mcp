#!/usr/bin/env python3
"""
Semi-automatic CatchTable cookie & API metadata capture helper.

Opens a real Google Chrome window via Playwright so you can log in manually
(including social login / 2FA), then extracts HttpOnly + regular cookies into
.env (CATCHTABLE_COOKIE) without printing raw cookie values to stdout.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import urllib.request
from pathlib import Path
from urllib.parse import urlparse

from playwright.sync_api import sync_playwright

ROOT_DIR = Path(__file__).resolve().parent.parent
ENV_PATH = ROOT_DIR / ".env"
ENV_EXAMPLE_PATH = ROOT_DIR / ".env.example"
CAPTURE_OUT_PATH = ROOT_DIR / "scripts" / ".last_capture.json"
PROFILE_DIR = ROOT_DIR / "scripts" / ".chrome-profile"


SENSITIVE_KEYS = {
    "name", "username", "displayname", "phone", "phonenumber", "mobile",
    "email", "card", "cardno", "password", "ctuseridentifier", "userseq",
}


def sanitize_json(obj: object) -> object:
    if isinstance(obj, dict):
        out: dict[str, object] = {}
        for k, v in obj.items():
            if k.lower() in SENSITIVE_KEYS:
                out[k] = "<redacted>"
            else:
                out[k] = sanitize_json(v)
        return out
    if isinstance(obj, list):
        return [sanitize_json(item) for item in obj[:10]]
    return obj


def mask_secret(value: str) -> str:
    value = value.strip()
    if not value:
        return ""
    if len(value) <= 8:
        return "****"
    return f"{value[:4]}****{value[-4:]}"


def upsert_env_var(env_file: Path, key: str, value: str) -> None:
    if not env_file.exists():
        if ENV_EXAMPLE_PATH.exists():
            env_file.write_text(ENV_EXAMPLE_PATH.read_text(encoding="utf-8"), encoding="utf-8")
        else:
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


def read_env_var(env_file: Path, key: str, default: str = "") -> str:
    if not env_file.exists():
        return default
    prefix = f"{key}="
    for line in env_file.read_text(encoding="utf-8").splitlines():
        if line.startswith(prefix):
            return line[len(prefix):].strip()
    return default


def verify_mcp_session(env_file: Path) -> None:
    token = read_env_var(env_file, "MCP_AUTH_TOKEN", "change-me-to-a-strong-random-token")
    addr = read_env_var(env_file, "MCP_HTTP_ADDR", ":8080")
    port = addr.split(":")[-1] if ":" in addr else "8080"
    url = f"http://127.0.0.1:{port}/mcp"

    def call(method: str, params: dict, req_id: int, sid: str | None = None) -> tuple[dict, str | None]:
        body = json.dumps({"jsonrpc": "2.0", "id": req_id, "method": method, "params": params}).encode()
        headers = {"Content-Type": "application/json", "Authorization": f"Bearer {token}"}
        if sid:
            headers["Mcp-Session-Id"] = sid
        req = urllib.request.Request(url, data=body, headers=headers, method="POST")
        with urllib.request.urlopen(req, timeout=15) as resp:
            new_sid = resp.headers.get("Mcp-Session-Id") or sid
            return json.loads(resp.read().decode()), new_sid

    _, sid = call(
        "initialize",
        {"protocolVersion": "2025-03-26", "capabilities": {}, "clientInfo": {"name": "capture-verify", "version": "1.0"}},
        1,
    )
    res, _ = call("tools/call", {"name": "check_session", "arguments": {}}, 2, sid)
    text = res["result"]["content"][0]["text"]
    print(f"MCP check_session 결과: {text}")


def main() -> int:
    parser = argparse.ArgumentParser(description="Semi-automatic CatchTable cookie capture")
    parser.add_argument(
        "--url",
        default="https://app.catchtable.co.kr",
        help="Initial URL to open in Chrome (default: https://app.catchtable.co.kr)",
    )
    parser.add_argument(
        "--save-trace",
        action="store_true",
        help="Save non-secret XHR/fetch endpoint metadata (method, url, header names) to scripts/.last_capture.json",
    )
    parser.add_argument(
        "--no-apply",
        action="store_true",
        help="Do not automatically restart catchtable-sniper or call check_session after saving .env",
    )
    args = parser.parse_args()

    captured_requests: list[dict[str, object]] = []
    captured_auth: dict[str, str] = {"authorization": "", "x-device-id": ""}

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

        page = context.pages[0] if context.pages else context.new_page()

        def on_request(req) -> None:
            if req.resource_type not in ("xhr", "fetch"):
                return
            parsed = urlparse(req.url)
            if "catchtable" not in (parsed.netloc or ""):
                return

            lower_headers = {k.lower(): v for k, v in req.headers.items()}
            if lower_headers.get("authorization"):
                captured_auth["authorization"] = lower_headers["authorization"]
            if lower_headers.get("x-device-id"):
                captured_auth["x-device-id"] = lower_headers["x-device-id"]

            if args.save_trace:
                entry: dict[str, object] = {
                    "method": req.method,
                    "url": req.url,
                    "header_order": [k.lower() for k in req.headers.keys() if k.lower() not in ("cookie", "authorization")],
                }
                if req.post_data:
                    try:
                        body_obj = json.loads(req.post_data)
                        if isinstance(body_obj, dict):
                            entry["post_json_keys"] = list(body_obj.keys())
                            if any(p in req.url for p in ("dining/form", "dinings/create", "dining/holdings")):
                                entry["post_json_sanitized"] = sanitize_json(body_obj)
                    except Exception:
                        entry["has_post_data"] = True
                captured_requests.append(entry)

        def on_response(resp) -> None:
            if not args.save_trace or resp.request.resource_type not in ("xhr", "fetch"):
                return
            if not any(p in resp.url for p in ("dining/form", "dinings/create")):
                return
            try:
                captured_requests.append({
                    "type": "response",
                    "status": resp.status,
                    "url": resp.url,
                    "json_sanitized": sanitize_json(resp.json()),
                })
            except Exception:
                pass

        page.on("request", on_request)
        page.on("response", on_response)

        print(f"브라우저를 열었습니다: {args.url}", file=sys.stderr)
        print("1) 열린 Chrome 창에서 직접 로그인해 주세요.", file=sys.stderr)
        print("2) (--save-trace 사용 시) 매장 검색/예약 선택 화면까지 이동해 API를 기록하세요.", file=sys.stderr)
        page.goto(args.url, wait_until="domcontentloaded")

        input("\n로그인 완료 후 터미널에서 [Enter] 키를 누르면 쿠키를 .env에 저장합니다... ")

        all_cookies = context.cookies()
        cookies = [c for c in all_cookies if "catchtable.co.kr" in c.get("domain", "")]
        if not cookies:
            cookies = all_cookies

        # Deduplicate by cookie name (prefer ct-api / root domain cookies)
        by_name: dict[str, str] = {}
        for c in cookies:
            name, val = c.get("name"), c.get("value")
            if name and val:
                by_name[name] = val
        cookie_pairs = [f"{k}={v}" for k, v in by_name.items()]
        cookie_header = "; ".join(cookie_pairs)

        context.close()

    if not cookie_header:
        print("추출된 쿠키가 없습니다. 로그인 완료 여부를 확인한 뒤 다시 시도해 주세요.", file=sys.stderr)
        return 1

    upsert_env_var(ENV_PATH, "CATCHTABLE_COOKIE", cookie_header)
    if captured_auth["authorization"]:
        upsert_env_var(ENV_PATH, "CATCHTABLE_AUTHORIZATION", captured_auth["authorization"])
    if captured_auth["x-device-id"]:
        upsert_env_var(ENV_PATH, "CATCHTABLE_DEVICE_ID", captured_auth["x-device-id"])
    os.chmod(ENV_PATH, 0o600)

    print(f".env 업데이트 완료: CATCHTABLE_COOKIE={mask_secret(cookie_header)} (쿠키 {len(cookie_pairs)}개)")
    if captured_auth["authorization"]:
        print(f".env 업데이트 완료: CATCHTABLE_AUTHORIZATION={mask_secret(captured_auth['authorization'])}")
    if captured_auth["x-device-id"]:
        print(f".env 업데이트 완료: CATCHTABLE_DEVICE_ID={mask_secret(captured_auth['x-device-id'])}")

    if args.save_trace:
        CAPTURE_OUT_PATH.write_text(
            json.dumps(captured_requests, indent=2, ensure_ascii=False) + "\n",
            encoding="utf-8",
        )
        print(f"API 메타데이터 저장 완료: {CAPTURE_OUT_PATH} ({len(captured_requests)}건)")

    if not args.no_apply:
        print("Docker 컨테이너(catchtable-mcp)에 새 쿠키를 반영 중입니다...", file=sys.stderr)
        subprocess.run(
            ["docker", "compose", "up", "-d", "--wait", "catchtable-mcp"],
            cwd=str(ROOT_DIR),
            check=True,
        )
        try:
            verify_mcp_session(ENV_PATH)
        except Exception as exc:
            print(f"check_session 자동 확인 실패: {exc}", file=sys.stderr)

    return 0


if __name__ == "__main__":
    raise SystemExit(main())
