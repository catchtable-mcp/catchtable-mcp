async function loadCatchTableCookies() {
  const cookies = await chrome.cookies.getAll({ domain: "catchtable.co.kr" });
  const byName = new Map();
  for (const c of cookies) {
    if (c.name && c.value) {
      byName.set(c.name, c.value);
    }
  }
  const pairs = [];
  for (const [name, value] of byName.entries()) {
    pairs.push(`${name}=${value}`);
  }
  return {
    count: pairs.length,
    hasAuthCookie: byName.has("x-ct-a"),
    header: pairs.join("; "),
  };
}

function setMsg(text) {
  document.getElementById("msg").textContent = text;
}

document.addEventListener("DOMContentLoaded", async () => {
  const statusEl = document.getElementById("status");
  const copyEnvBtn = document.getElementById("copyEnvBtn");
  const copyRawBtn = document.getElementById("copyRawBtn");

  try {
    const { count, hasAuthCookie, header } = await loadCatchTableCookies();
    if (count === 0) {
      statusEl.innerHTML = '<span class="warn">catchtable.co.kr 쿠키가 없습니다.</span><br/>먼저 캐치테이블에 로그인하세요.';
      return;
    }

    const authBadge = hasAuthCookie
      ? '<span class="ok">인증 쿠키(x-ct-a) 감지됨</span>'
      : '<span class="warn">인증 쿠키(x-ct-a) 미감지 — 로그인 상태를 확인하세요</span>';

    statusEl.innerHTML = `총 <strong>${count}개</strong> 쿠키 확인<br/>${authBadge}`;
    copyEnvBtn.disabled = false;
    copyRawBtn.disabled = false;

    copyEnvBtn.addEventListener("click", async () => {
      await navigator.clipboard.writeText(`CATCHTABLE_COOKIE=${header}`);
      setMsg("클립보드에 CATCHTABLE_COOKIE=... 복사 완료");
    });

    copyRawBtn.addEventListener("click", async () => {
      await navigator.clipboard.writeText(header);
      setMsg("클립보드에 쿠키 문자열 복사 완료");
    });
  } catch (err) {
    statusEl.innerHTML = `<span class="warn">오류: ${err.message}</span>`;
  }
});
