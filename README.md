# catchtable-mcp

![catchtable-mcp](assets/banner.png)

원하는 날짜와 오픈 시각을 미리 걸어두면, 정각에 맞춰 예약 요청을 보내는 Go MCP 서버입니다.

평소에는 로컬 프로세스로 떠 있으면서 Cursor나 Claude Code 같은 AI 클라이언트에서 자연어로 매장 조회, 세션 확인, 예약 스케줄링을 처리합니다. 실제 오픈 정각 구간(`T ~ T+5s`)에서는 LLM을 거치지 않고 Go 워커가 단독으로 동작합니다. 서버 시간 오차(RTT/2) 계산, `tls-client` 기반 커넥션 사전 예열, GC 일시 중지, 모노토닉 스핀-웨이트를 거쳐 요청을 발사한 뒤 결과만 PostgreSQL에 일괄 저장합니다.

## 구성

- `cmd/mcp-server`: Streamable HTTP(`/mcp`, `/healthz`, `/readyz`)와 `stdio`를 지원하는 메인 서버
- `cmd/mock-server`: 실서버를 치지 않고 로컬에서 정각 오픈·매진 폴백·오차(ms)를 테스트하는 목 서버
- `internal/worker`, `internal/clock`, `internal/transport`: 시간 보정, Keep-Alive 예열, 스핀-웨이트 실행 엔진
- `internal/provider`: `configs/endpoints.yaml` 템플릿을 읽어 요청을 조립하는 어댑터 (`dining`, `waiting` 등 모드별 분리)
- `internal/store`, `migrations/`: PostgreSQL 저장소와 기동 시 자동 실행되는 SQL 마이그레이션
- `chrome-extension/`, `scripts/capture_cookie.py`: 브라우저 로그인 후 세션 쿠키(`HttpOnly` 포함)를 가져오는 보조 도구
- `internal/captcha`, `scripts/solve_turnstile.py`: Cloudflare Turnstile 안티봇 챌린지를 브라우저로 풀어 `cf_clearance`/`__cf_bm` 쿠키를 갱신하는 캡차 솔버

## 실행하기

로컬 Go 프로세스와 로컬 PostgreSQL로 동작합니다. (Docker 불필요)

준비물:
- Go 1.27+
- PostgreSQL 15+ (`initdb`, `pg_ctl`, `psql`, `createdb`, `pg_isready`가 PATH에 있어야 함. macOS: `brew install postgresql@15`)
- Python 3 + Playwright (로그인/캡차 보조 스크립트용: `pip install playwright`)

```bash
cp .env.example .env
cp configs/config.example.yaml configs/config.yaml
cp configs/endpoints.example.yaml configs/endpoints.yaml
```

`.env`에서 `MCP_AUTH_TOKEN`을 임의의 문자열로 바꾼 뒤 서버를 띄웁니다.

```bash
make up
make status
```

`make up`이 하는 일:
1. `bin/mcp-server` 빌드
2. 프로젝트 로컬 DB 초기화/기동 (`.local/pgdata`, `127.0.0.1:5432`)
3. `.run/mcp-server.log`로 로컬 서버 백그라운드 기동 (`.env` 자동 로드)

정상 기동되면 `http://127.0.0.1:8080/healthz`는 `{"status":"ok"}`, `/readyz`는 `{"status":"ready"}`를 응답합니다.

기타 명령:
- `make restart`: 서버만 재시작 (빌드 포함)
- `make down`: 서버와 로컬 PostgreSQL 종료
- `make logs`: 서버 로그 tail

## 쿠키 및 엔드포인트 설정

비공개 API 경로나 개인 쿠키는 코드에 하드코딩하지 않고 `configs/endpoints.yaml`과 `.env`에서 주입받습니다.

세션 쿠키는 브라우저에서 로그인한 뒤 두 가지 방법 중 하나로 가져올 수 있습니다.

1. **Chrome 확장 프로그램 (`chrome-extension/`)**: `chrome://extensions`에서 개발자 모드를 켜고 `chrome-extension/` 폴더를 로드한 뒤, 로그인 상태에서 아이콘을 눌러 `.env` 형식으로 복사합니다.
2. **터미널 스크립트 (`make login`)**: 영구 Chrome 프로필(`scripts/.chrome-profile`)을 띄워 로그인한 뒤 터미널에서 Enter를 누르면 `.env` 반영, 로컬 서버 재시작, `check_session` 확인까지 한 번에 진행합니다.

### 안티봇(Turnstile) 챌린지 해결

확정/선점 요청이 `cf-mitigated: challenge`로 막히면 캡차 솔버가 자동으로 1회 재시도합니다. 수동으로 쿠키를 갱신하려면:

```bash
make solve-captcha
# 또는 JSON 결과만 확인
python3 scripts/solve_turnstile.py --json
```

- `solve_captcha` MCP 툴로도 실행할 수 있습니다.
- `make solve-captcha`가 로컬 Chrome으로 Turnstile을 풀어 `.env`를 갱신하고 로컬 서버를 재시작합니다.
- `CAPTCHA_SOLVER_ENABLED=false`로 자동 재시도를 끌 수 있습니다.

## 로컬 목 서버로 타이밍 테스트

외부 요청 없이 정각 오차(`arrival_delta_ms`)와 매진 폴백을 확인하려면 목 서버를 띄우고 `configs/endpoints.yaml`의 `base_url`을 `http://127.0.0.1:18080`으로 맞춥니다.

```bash
go run ./cmd/mock-server -addr :18080 -open-in-sec 15 -sold-out 18:00
```

## AI 클라이언트 연결

Streamable HTTP 모드에서는 `Authorization: Bearer <MCP_AUTH_TOKEN>` 헤더가 필요합니다.

### Cursor (`.cursor/mcp.json`)

```json
{
  "mcpServers": {
    "catchtable-mcp": {
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer <YOUR_MCP_AUTH_TOKEN>"
      }
    }
  }
}
```

### Claude Code

```bash
claude mcp add --transport http catchtable-mcp http://127.0.0.1:8080/mcp \
  --header "Authorization: Bearer <YOUR_MCP_AUTH_TOKEN>"
```

### OpenCode (`opencode.json`)

```json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "catchtable-mcp": {
      "type": "remote",
      "url": "http://127.0.0.1:8080/mcp",
      "headers": {
        "Authorization": "Bearer <YOUR_MCP_AUTH_TOKEN>"
      },
      "enabled": true
    }
  }
}
```

로컬 바이너리를 `stdio`로 직접 붙일 때는 `MCP_TRANSPORT=stdio`를 주면 됩니다. 이 모드에서는 모든 로그(`log/slog` JSON)가 `stderr`로만 나가며 `stdout`은 JSON-RPC 통신에만 쓰입니다.

## MCP 툴 목록

- `search_restaurant`: 매장명 검색
- `check_session`: 현재 쿠키로 로그인 유지 여부 확인
- `solve_captcha`: Cloudflare Turnstile 안티봇 챌린지를 풀고 세션 쿠키 갱신
- `calibrate_clock`: 대상 호스트와의 RTT 및 서버 시간 오차(ms) 측정
- `schedule_reservation`: 예약 작업 등록 (`mode`, `table_type`, `preferred_times`, `open_at_iso` 지원)
- `list_jobs`: 등록된 작업 목록 조회
- `get_job_result`: 실행 결과와 시도별 `arrival_delta_ms`, `latency_ms` 조회
- `cancel_job`: 대기 중인 작업 취소

## 참고

- `make test`로 `go vet ./...`과 `go test -race ./...`를 실행할 수 있습니다. PostgreSQL 통합 테스트까지 돌리려면 `TEST_DATABASE_URL`을 함께 넘기면 됩니다.
- 라이선스: [MIT](LICENSE)
