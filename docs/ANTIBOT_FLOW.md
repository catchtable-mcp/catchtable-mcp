# 캐치테이블 안티봇 및 검증 흐름 분석

이 문서는 `catchtable-mcp` 연동·테스트 과정에서 실제 네트워크 캡처와 서버 응답을 통해 **직접 관측된** 캐치테이블의 방어 및 검증 메커니즘을 정리합니다. (우회 방법을 다루지 않으며, 관측된 사실만 기록합니다.)

---

## 1. 계층별 방어 및 검증 구조

```mermaid
sequenceDiagram
    participant C as Client (Browser / Go)
    participant CF as Edge / Cloudflare
    participant API as ct-api.catchtable.co.kr

    Note over C,CF: 1단계: TLS 핑거프린트 & 봇 쿠키 검사
    C->>CF: TLS Handshake + HTTP/2 Header Order
    CF-->>C: __cf_bm 쿠키 발급 (비표준 TLS 차단)

    Note over C,API: 2단계: 세션 & 타임슬롯 토큰 검증
    C->>API: POST /api/reservation/v2/dining/slot-session-keys (encryptedSessionKey, c1~c4)
    C->>API: POST /api/reservation/v2/dining/time-slots (keyToken, encryptedParamString, c1~c4)

    Note over C,API: 3단계: 좌석 임시 선점 (Hold)
    C->>API: POST /api/reservation/v2/dining/holdings (x-ct-a 쿠키 + x-device-id)
    API-->>C: 200 OK (holdingSeq, tableSeqList, expireDate)

    Note over C,API: 4단계: 확정 폼 & 클라이언트 검증 토큰 (resp2)
    C->>API: POST /api/reservation/v1/dining/form (shopRef, holdingSeq, tableSeqs, resp2)
    alt resp2 누락 시
        API-->>C: 400 Bad Request
    else resp2 유효 시
        API-->>C: 200 OK (일회성 token, precaution 목록)
        C->>API: POST /api/reservation/v2/dinings/create (token, rccParam+resp2, precautionAnswerList, payment)
        API-->>C: 200 OK (reservationRef 확정)
    end
```

---

## 2. 단계별 상세 관측 내용

### 1) 전송 계층: TLS 핑거프린트 및 Cloudflare (`__cf_bm`)
- **관측 사실**: 표준 `curl` 요청은 `ct-api.catchtable.co.kr`에서 빈 응답/차단 처리되었으나, 브라우저 TLS 프로필(`chrome_131`)과 HTTP/2 헤더 순서를 재현한 `tls-client` + `fhttp` 요청은 `200 OK`를 수신했습니다.
- **세션 쿠키**: 캡처된 쿠키 목록에 Cloudflare 봇 관리 쿠키(`__cf_bm`)가 포함되어 있으며, 로그인 인증 쿠키(`x-ct-a`)와 함께 전송됩니다.

### 2) 조회 단계: 세션 키 및 암호화 파라미터 (`c1`~`c4`)
- **관측 엔드포인트**:
  - `POST /api/reservation/v2/dining/slot-session-keys`: `encryptedSessionKey`, `c1`, `c2`, `c3`, `c4`
  - `POST /api/reservation/v2/dining/time-slots`: `keyToken`, `encryptedParamString`, `tableSeqs`, `c1`, `c2`, `c3`, `c4`
- **역할**: 시간 슬롯 조회 단계부터 단순 평문 파라미터가 아닌 프론트엔드 세션 키와 암호화된 파라미터(`c1`~`c4`)를 요구해 무작위 스크래핑을 어렵게 만듭니다.

### 3) 좌석 선점 단계 (`holdings`): 엄격한 스키마 및 세션 검증
- **관측 엔드포인트**: `POST /api/reservation/v2/dining/holdings`
- **특징**:
  - `x-ct-a` 인증 쿠키와 `x-device-id`가 유효하면 별도 `resp2` 없이도 `200 OK`로 `holdingSeq`(약 7분 점유)와 `tableSeqList`를 반환합니다.
  - 반면 `tableSeqs` 타입 불일치(`[]` vs `null`), `visitHhmi` 형식 불일치(`19:00` vs `1900`), 내부 `shopRef` 대신 슬러그 전달 시에는 `HTTP 500` (`CT_INTERNAL_ERR`)을 반환합니다.

### 4) 최종 확정 단계 (`dining/form` → `dinings/create`): `resp2` 및 일회성 `token`
- **이중 검증 구조**:
  1. `POST /api/reservation/v1/dining/form`은 선점된 `holdingSeq`와 `tableSeqList`뿐만 아니라 프론트엔드가 생성하는 검증 값 **`resp2`**를 함께 요구합니다. 실제 테스트에서 `resp2` 없이 요청했을 때 서버가 **`HTTP 400`**을 반환했습니다.
  2. `dining/form`을 통과하면 서버가 일회성 `token`(`H4sI...` 형태)과 매장별 유의사항(`precaution`)을 발급합니다.
  3. `POST /api/reservation/v2/dinings/create`는 이 일회성 `token`, `rccParam`(내부에 `resp2` 포함), 유의사항 체크 응답(`precautionAnswerList`), 결제 정보(`payment`)를 모두 검증한 뒤에야 최종 `reservationRef`를 생성합니다.

### 5) 원격 웨이팅(`waiting`)과의 차이
- 원격 웨이팅(`POST /api/v4/waiting/waitings`)은 `dining`의 `dining/form` → `dinings/create` 2단계 없이 단일 요청으로 `waitingRef`와 대기 번호(`waitingNumber`)를 발급받는 구조로 관측되었습니다.

---

## 3. `catchtable-mcp`의 대응 원칙

1. **전송 계층 정합성**: `tls-client` + `fhttp`의 `HeaderOrderKey`를 사용해 정상 클라이언트와 동일한 TLS/HTTP2 프로파일을 유지합니다.
2. **과도한 요청 차단 (서킷 브레이커)**: `HTTP 429 Too Many Requests` 또는 `HTTP 403 Forbidden` 수신 시 즉시 재시도를 중단(`BLOCKED`)합니다.
3. **Turnstile 챌린지 해결**: Cloudflare가 `cf-mitigated: challenge`를 반환하면 `scripts/solve_turnstile.py`(Playwright)가 invisible Turnstile 위젯을 풀고 `cf_clearance`/`__cf_bm` 쿠키를 갱신한 뒤 provider가 1회 재시도합니다. (`solve_captcha` MCP 툴 / `make solve-captcha`)
4. **`resp2` 전달**: `/dining/time-slots` 응답의 `resp2`는 `HoldSlotEndpoint.resp2_json_field` 또는 `ConfirmRequest.Extra["resp2"]`로 `dining/form`과 `dinings/create`에 전달합니다.
