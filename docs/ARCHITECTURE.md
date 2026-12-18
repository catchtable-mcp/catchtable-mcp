# catchtable-mcp 작동 방식 및 안티봇 제한 사항

이 문서는 `catchtable-mcp`의 전체 실행 흐름과, 실제 연동 과정에서 확인된 안티봇·검증 제약 사항을 정리합니다.

---

## 1. 전체 작동 방식

시스템은 **제어 평면(MCP 서버)**, **실행 평면(스나이퍼 워커)**, **영속성 계층(PostgreSQL 16)**으로 분리되어 있습니다.

### 제어 평면 (`internal/mcpserver`, `internal/scheduler`)
- Streamable HTTP(`/mcp`, Bearer 토큰 상수 시간 검증) 또는 `stdio`로 8개 MCP 툴을 제공합니다.
- 예약 요청(`schedule_reservation`)을 받으면 PostgreSQL `reservation_jobs` 테이블에 `SCHEDULED` 상태로 저장하고, 백그라운드 워커 고루틴을 등록합니다.
- 서버가 재시작되면 기동 시 `RecoverJobs`가 미실행 작업을 조회해, 오픈 시각이 남아 있는 작업(`open_at > NOW()`)은 스케줄러에 자동 재등록하고 이미 지난 작업은 `FAILED`(`MISSED_WINDOW_ON_RESTART`)로 정리합니다.

### 실행 평면 (`internal/worker`, `internal/clock`, `internal/transport`, `internal/provider`)
오픈 시각(`T`) 기준으로 워커 고루틴은 아래 순서대로 동작합니다.

1. **`T - 30m` (사전 세션 점검)**: 오픈까지 30분 이상 남았을 때 `CheckSession`을 1회 실행합니다. 세션이 만료되어 있으면 Discord/Telegram 웹훅으로 사전 경보를 보냅니다.
2. **`T - 30s` (준비)**: DB 상태를 `PREPARING`으로 바꾸고, 최종 세션 확인 후 대상 호스트에 5회 프로브를 보내 중앙값 `RTT/2` 및 서버 시간 오차(`clock_offset_ms`)를 계산합니다. 요청 본문과 텔레메트리 슬라이스는 이 단계에서 미리 할당합니다.
3. **`T - 2.5s` (커넥션 예열)**: `Prewarm`으로 경량 요청을 보내 TCP/TLS 핸드셰이크를 끝내고, 응답 바디를 비워(`io.Copy(io.Discard, resp.Body)`) Keep-Alive 소켓을 풀에 반환합니다.
4. **`T - 1.5s` (GC 일시 중지)**: 참조 카운터 기반 전역 `GCGuard`로 `runtime.GC()` 1회 실행 후 `debug.SetGCPercent(-1)`을 적용합니다. 실행 종료 시(`defer`) 마지막 워커가 원래 GC 비율을 복구합니다.
5. **`T - 20ms ~ T` (모노토닉 스핀-웨이트)**: 벽시계 점프 영향을 받지 않도록 `time.Now().Add(...)`로 계산한 발사 시각까지 스핀-웨이트로 대기합니다.
6. **`T ~ T + 5s` (핫패스 실행)**: 이 구간에서는 PostgreSQL 쿼리를 전혀 실행하지 않습니다.
   - `NOT_OPEN_YET`: `early_retry_limit` 한도 내에서 짧은 간격(`20ms` 기본)으로 재시도합니다.
   - `SOLD_OUT`: 즉시 다음 우선순위 시간대(`preferred_times`)로 폴백합니다.
   - `HTTP 429` / `403`: 서킷 브레이커가 즉시 루프를 중단하고 `BLOCKED`로 종료합니다.
7. **종료 직후 (알림 & 일괄 저장)**: `HELD` 성공 시 웹훅 알림을 먼저 보낸 뒤, 메모리에 쌓아둔 시도 이력(`job_attempts`)과 최종 상태(`reservation_jobs`)를 단일 PostgreSQL 트랜잭션으로 저장합니다.

---

## 2. 예약 모드별 동작 범위

- **`dining` (시간 지정 예약, 기본값)**: `POST /api/reservation/v2/dining/holdings`를 통해 좌석 임시 선점(`holdingSeq`, 약 7분 유효)을 확보합니다.
- **`waiting` (원격 웨이팅)**: `POST /api/v4/waiting/waitings`를 통해 웨이팅 대기열 등록(`waitingRef`)을 수행합니다.

모든 엔드포인트 URL, 메서드, 헤더 순서(`fhttp.HeaderOrderKey`), 본문 템플릿은 코드에 하드코딩하지 않고 `configs/endpoints.yaml`에서 주입받습니다.

---

## 3. 확인된 안티봇 및 검증 제한 사항

실제 `ct-api.catchtable.co.kr` 연동 과정에서 아래 두 가지 보호 장치가 확인되었습니다.

### 1) TLS 핑거프린트 및 Cloudflare (`__cf_bm`)
- 표준 `curl`이나 일반 HTTP 클라이언트는 TLS 핑거프린트 검사에서 차단될 수 있습니다.
- 실행 경로(`internal/transport`)는 `bogdanfinn/tls-client`와 `fhttp`를 사용해 설정된 브라우저/모바일 TLS 프로필과 헤더 순서를 재현합니다.

### 2) 최종 확정 단계의 클라이언트 검증 토큰 (`resp2`)
- `dining` 모드에서 1단계 좌석 선점(`holdings`)은 세션 쿠키(`x-ct-a`)와 올바른 요청 스펙만으로 정상 동작(`HELD`, `holdingSeq` 발급)합니다.
- 그러나 선점 이후 최종 예약 확정 단계(`POST /api/reservation/v1/dining/form` → `POST /api/reservation/v2/dinings/create`)는 프론트엔드가 생성하는 검증 값 **`resp2`**를 요구하며, 이 값이 빠지면 `dining/form`이 **`HTTP 400`**을 반환합니다.
- `internal/captcha`와 `scripts/solve_turnstile.py`가 Cloudflare Turnstile preclearance를 실제 브라우저(Playwright)로 풀어 `cf_clearance`/`__cf_bm` 쿠키를 갱신합니다. 요청이 `cf-mitigated: challenge`를 반환하면 provider가 솔버를 호출해 쿠키를 병합하고 1회 재시도합니다.
- `resp2`는 `/dining/time-slots` 응답에서 내려오는 슬롯 검증 값이며, `resp2_json_field` 또는 `ConfirmRequest.Extra["resp2"]`로 전달할 수 있습니다. 값이 없으면 최종 확정은 사용자가 앱/웹에서 완료합니다.
