"""HDHaven（积分资源站，hdhaven.com）OPENAPI 客户端。

依据：~/workspace/goals/站点/hidden_files/research-hdhaven-api.md
「OPENAPI 完整规格」（2026-12-07 经 站点 自身客户端实测）。

鉴权：OAuth2 授权码 + PKCE(S256)。每个第三方应用有 APP_ID + App Key，
用户令牌绑定签发应用。API 请求头：
  X-HDHaven-App-Key: {app_key}
  Authorization: Bearer {access_token}
  Accept: application/json
  User-Agent: 自定义
基址：https://hdhaven.com/api/openapi/v1（设置 hdhaven_api_base 可改）。

设置键（app_key/access_token 加密存储）：
- hdhaven_app_id / hdhaven_app_key / hdhaven_access_token
- hdhaven_api_base（默认 https://hdhaven.com/api/openapi/v1）
- hdhaven_daily_max（自设每日调用上限，默认 200）
- hdhaven_scope（默认全部 scope）

端点：
- GET  /me
- GET  /resources?tmdb_id=&type=movie|tv&page=&page_size=50 或 ?q=
- GET  /resources/{slug}
- POST /resources/{slug}/unlock {max_points} → {url, access_code, already_owned}
- GET  /unlocks
- POST /checkin {}（博弈签到 /checkin/gamble 默认不使用：形态未实测、可能扣分）
- GET  /ledger
- GET  /notifications；POST /notifications/{id}/read

节流：全局 ≤1 QPS；解锁间隔 ≥6 秒；每日自设上限；仅传输错误/429 时
退避重试 3 次。凭据永不打印、永不进错误消息。
"""

from __future__ import annotations

import asyncio
import base64
import hashlib
import re
import secrets
import time
from datetime import date
from typing import Any
from urllib.parse import urlencode

import httpx

try:
    from ..errors import ClientError
except Exception:  # pragma: no cover
    from app.errors import ClientError  # type: ignore

try:
    from .common import (AccountStatus, RateLimiter, ResourceCandidate,
                         UnlockResult, parse_size_to_bytes, resolution_rank)
except Exception:  # pragma: no cover
    from dataclasses import dataclass, field

    @dataclass
    class ResourceCandidate:  # type: ignore[no-redef]
        source: str
        slug: str
        title: str
        media_type: str = ""
        tmdb_id: str = ""
        year: str = ""
        episode_range: str = ""
        res: str = ""
        size_bytes: int = 0
        size_text: str = ""
        uploader: str = ""
        pan_type: str = ""
        points: int = 0
        link: str = ""
        access_code: str = ""
        resource_id: str = ""
        ticket: str = ""
        needs_unlock: bool = False
        raw: dict = field(default_factory=dict)

    @dataclass
    class UnlockResult:  # type: ignore[no-redef]
        link: str
        pan_type: str
        points_before: int | None = None
        points_after: int | None = None
        status: str = "ok"

    @dataclass
    class AccountStatus:  # type: ignore[no-redef]
        ok: bool
        configured: bool
        message: str = ""
        needs_login: bool = False
        needs_manual: bool = False

    class RateLimiter:  # type: ignore[no-redef]
        def __init__(self, min_interval: float = 0.0) -> None:
            self.min_interval = min_interval
            self._last = 0.0
            self._lock = asyncio.Lock()

        async def acquire(self) -> None:
            async with self._lock:
                wait = self.min_interval - (time.monotonic() - self._last)
                if wait > 0:
                    await asyncio.sleep(wait)
                self._last = time.monotonic()

    def parse_size_to_bytes(text: Any) -> int:  # type: ignore[no-redef]
        m = re.search(r"(\d+(?:\.\d+)?)\s*(TB|GB|G|MB|M|KB|K)?", str(text or ""), re.I)
        if not m:
            return 0
        mult = {"TB": 1024 ** 4, "GB": 1024 ** 3, "G": 1024 ** 3,
                "MB": 1024 ** 2, "M": 1024 ** 2, "KB": 1024, "K": 1024}
        return int(float(m.group(1)) * mult.get((m.group(2) or "").upper(), 1))

    def resolution_rank(text: Any) -> int:  # type: ignore[no-redef]
        t = str(text or "").lower()
        for rank, pat in ((5, "2160"), (4, "1080"), (3, "720"), (2, "480")):
            if pat in t:
                return rank
        return 5 if "4k" in t else 0


PROVIDER = "hdhaven"
DEFAULT_BASE = "https://hdhaven.com/api/openapi/v1"
SITE_BASE = "https://hdhaven.com"
DEFAULT_SCOPE = ("account:read checkin:write resources:read resources:unlock "
                 "notifications:read notifications:write")
_UA = "MyHaven/0.1 (personal NAS client)"

_AUTH_CODES = {
    "INVALID_ACCESS_TOKEN": "积分资源站令牌已失效，请重新绑定积分资源站",
    "TOKEN_APPLICATION_MISMATCH": "积分资源站令牌与当前应用不匹配，请重新绑定积分资源站",
    "INSUFFICIENT_SCOPE": "积分资源站令牌权限不足，请重新绑定并授予全部权限",
    "APP_REQUIRED": "积分资源站应用未配置（缺少 App Key）",
    "INVALID_APP_CREDENTIAL": "积分资源站应用凭证无效，请检查 App ID / App Key",
    "APP_UNAVAILABLE": "积分资源站应用不可用，请检查应用状态或重新绑定",
    "INVALID_GRANT": "积分资源站授权已失效，请重新绑定积分资源站",
}
_MANUAL_CODES = {
    "ACTION_BLOCKED": "积分资源站已阻断该操作，已停止并通知，请稍后在站点确认账号状态",
    "APP_USER_DENIED": "积分资源站应用已被站点拒绝，请在站点检查应用授权",
    "APP_IP_DENIED": "积分资源站拒绝了当前 IP 的应用请求",
    "ACCOUNT_UNAVAILABLE": "积分资源站账号当前不可用",
    "SCRAPE_CHALLENGE_REQUIRED": "站点要求安全验证，已停止自动请求",
    "SESSION_VERIFY_REQUIRED": "站点要求会话验证，已停止自动请求",
}
_THROTTLE_CODES = {"RATE_LIMITED", "ACTION_RATE_LIMITED", "DAILY_QUOTA_EXCEEDED"}
_INVALID_CODES = {
    "INSUFFICIENT_POINTS": "积分不足",
    "PRICE_EXCEEDS_LIMIT": "资源价格超过预算上限，未扣分",
    "RESOURCE_NOT_FOUND": "资源不存在或已下架",
    "SUBMISSION_NOT_FOUND": "提交记录不存在",
    "NOTIFICATION_NOT_FOUND": "通知不存在",
    "SUBMISSION_LIMIT": "已达提交上限",
    "INVALID_PARAMETER": "请求参数无效",
}

_PAN_ALIASES = {
    "115": "115", "p115": "115", "115pan": "115",
    "guangya": "guangya", "guangyapan": "guangya", "光鸭": "guangya",
    "123": "123", "123pan": "123", "p123": "123",
    "ed2k": "ed2k", "magnet": "magnet",
}


def _sget(settings: Any, key: str, default: str = "", secret: bool = False) -> str:
    if settings is None:
        return default
    if isinstance(settings, dict):
        val = settings.get(key, default)
        return default if val is None else str(val)
    fn = getattr(settings, "get_secret", None) if secret else getattr(settings, "get", None)
    if fn is None:
        fn = getattr(settings, "get", None)
    if fn is None:
        return default
    try:
        val = fn(key, default)
    except TypeError:
        val = fn(key)
    return default if val is None else str(val)


def _sset(settings: Any, key: str, value: str, secret: bool = False) -> None:
    if settings is None:
        return
    if isinstance(settings, dict):
        settings[key] = value
        return
    fn = getattr(settings, "set_secret", None) if secret else getattr(settings, "set", None)
    if fn is None:
        fn = getattr(settings, "set", None)
    if fn is None:
        return
    try:
        fn(key, value)
    except TypeError:
        fn(key, value, sensitive=secret)  # type: ignore[call-arg]


def _first(d: dict, *keys: str, default: Any = "") -> Any:
    for k in keys:
        v = d.get(k)
        if v is not None and v != "":
            return v
    return default


def _to_int(v: Any, default: int = 0) -> int:
    try:
        return int(float(str(v).strip()))
    except Exception:
        return default


def normalize_pan(value: Any, link: str = "") -> str:
    raw = str(value or "").strip().lower()
    if raw in _PAN_ALIASES:
        return _PAN_ALIASES[raw]
    text = f"{raw} {link}".lower()
    if "115.com" in text or "115cdn" in text or "anxia.com" in text:
        return "115"
    if "guangyapan" in text:
        return "guangya"
    if any(d in text for d in ("123pan", "123684", "123865", "123912")):
        return "123"
    if "magnet:" in text:
        return "magnet"
    if "ed2k://" in text:
        return "ed2k"
    return ""


def fold_access_code(url: str, code: str, pan: str) -> str:
    if not url or not code:
        return url
    param = {"115": "password=", "guangya": "code=", "123": "pwd="}.get(pan)
    if not param:
        return url
    sep = "&" if "?" in url else "?"
    return f"{url}{sep}{param}{code}"


def _format_size(n: int) -> str:
    if n <= 0:
        return ""
    for unit, div in (("TB", 1024 ** 4), ("GB", 1024 ** 3), ("MB", 1024 ** 2), ("KB", 1024)):
        if n >= div:
            return f"{n / div:.2f}{unit}"
    return f"{n}B"


class HDHavenClient:
    """HDHaven OPENAPI 客户端（OAuth2 + PKCE，令牌绑定应用）。"""

    def __init__(self, settings: Any, client: httpx.AsyncClient | None = None,
                 transport: httpx.AsyncBaseTransport | None = None, timeout: float = 15.0) -> None:
        self.settings = settings
        self._own_client = client is None
        self.client = client or httpx.AsyncClient(
            timeout=httpx.Timeout(timeout), transport=transport, follow_redirects=True,
            trust_env=False)
        self._limiter = RateLimiter(1.0)
        self._unlock_limiter = RateLimiter(6.0)
        self._call_day = ""
        self._call_count = 0
        self._profile_cache: tuple[float, dict] | None = None

    async def aclose(self) -> None:
        if self._own_client:
            await self.client.aclose()

    async def __aenter__(self) -> "HDHavenClient":
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    # -- 配置 -------------------------------------------------------------
    @property
    def base_url(self) -> str:
        return (_sget(self.settings, "hdhaven_api_base", "") or DEFAULT_BASE).rstrip("/")

    @property
    def _app_id(self) -> str:
        return _sget(self.settings, "hdhaven_app_id", "").strip()

    @property
    def _app_key(self) -> str:
        return _sget(self.settings, "hdhaven_app_key", "", secret=True).strip()

    @property
    def _token(self) -> str:
        tok = _sget(self.settings, "hdhaven_access_token", "", secret=True).strip()
        return tok or _sget(self.settings, "hdhaven_token", "", secret=True).strip()

    def _configured(self) -> bool:
        return bool(self._app_key and self._token)

    def _headers(self, *, auth: bool = True) -> dict[str, str]:
        headers = {"Accept": "application/json", "User-Agent": _UA}
        if self._app_key:
            headers["X-HDHaven-App-Key"] = self._app_key
        if auth and self._token:
            headers["Authorization"] = f"Bearer {self._token}"
        return headers

    def _daily_max(self) -> int:
        return _to_int(_sget(self.settings, "hdhaven_daily_max", "200"), 200) or 200

    def _count_call(self) -> None:
        today = date.today().isoformat()
        if today != self._call_day:
            self._call_day, self._call_count = today, 0
        self._call_count += 1
        if self._call_count > self._daily_max():
            raise ClientError("HDHaven 今日调用已达自设上限，已停止", kind="throttle",
                              retryable=False, provider=PROVIDER)

    # -- OAuth --------------------------------------------------------------
    def start_oauth(self, redirect_uri: str) -> str:
        """生成 PKCE 授权 URL；state/verifier 暂存设置（verifier 加密）。"""
        if not self._app_id:
            raise ClientError("未配置积分资源站 App ID，请先在站点 /me#openapi 注册应用并填入设置",
                              kind="not_configured", retryable=False, provider=PROVIDER)
        verifier = secrets.token_urlsafe(64)[:128]
        challenge = base64.urlsafe_b64encode(
            hashlib.sha256(verifier.encode()).digest()).rstrip(b"=").decode()
        state = secrets.token_urlsafe(24)
        _sset(self.settings, "hdhaven_oauth_state", state)
        _sset(self.settings, "hdhaven_oauth_verifier", verifier, secret=True)
        _sset(self.settings, "hdhaven_oauth_redirect", redirect_uri)
        scope = _sget(self.settings, "hdhaven_scope", "") or DEFAULT_SCOPE
        params = {
            "response_type": "code", "client_id": self._app_id,
            "redirect_uri": redirect_uri, "scope": scope, "state": state,
            "code_challenge": challenge, "code_challenge_method": "S256",
        }
        return f"{SITE_BASE}/oauth/authorize?{urlencode(params)}"

    async def complete_oauth(self, code: str, state: str, redirect_uri: str = "") -> dict:
        expected_state = _sget(self.settings, "hdhaven_oauth_state", "")
        verifier = _sget(self.settings, "hdhaven_oauth_verifier", "", secret=True)
        redirect_uri = redirect_uri or _sget(self.settings, "hdhaven_oauth_redirect", "")
        if not expected_state or not secrets.compare_digest(expected_state, state or ""):
            raise ClientError("积分资源站绑定状态校验失败（state 不匹配），请重新绑定",
                              kind="invalid", retryable=False, provider=PROVIDER)
        if not verifier:
            raise ClientError("积分资源站绑定会话已过期，请重新绑定", kind="invalid",
                              retryable=False, provider=PROVIDER)
        payload = await self._raw_request(
            "POST", f"{SITE_BASE}/api/openapi/oauth/token",
            json_body={"grant_type": "authorization_code", "code": code,
                       "redirect_uri": redirect_uri, "code_verifier": verifier},
            auth=False, count=False)
        data = payload.get("data") if isinstance(payload, dict) and isinstance(payload.get("data"), dict) else payload
        data = data if isinstance(data, dict) else {}
        token = str(_first(data, "access_token", "token"))
        if not token:
            raise ClientError("积分资源站换令牌响应未返回 access_token", kind="invalid",
                              retryable=False, provider=PROVIDER)
        _sset(self.settings, "hdhaven_access_token", token, secret=True)
        refresh = str(_first(data, "refresh_token"))
        if refresh:
            _sset(self.settings, "hdhaven_refresh_token", refresh, secret=True)
        _sset(self.settings, "hdhaven_bound_scope", str(_first(data, "scope")))
        _sset(self.settings, "hdhaven_bound_at", str(int(time.time())))
        _sset(self.settings, "hdhaven_oauth_state", "")
        _sset(self.settings, "hdhaven_oauth_verifier", "", secret=True)
        self._profile_cache = None
        prof = await self.profile()
        _sset(self.settings, "hdhaven_bound_user", str(prof.get("nickname") or prof.get("id") or ""))
        return prof

    # -- HTTP 基础 ------------------------------------------------------------
    def _raise_for_payload(self, status_code: int, payload: Any) -> None:
        code = ""
        message = ""
        if isinstance(payload, dict):
            code = str(payload.get("code") or "")
            message = str(payload.get("message") or payload.get("msg") or "")
        if code in _MANUAL_CODES:
            raise ClientError(_MANUAL_CODES[code], kind="manual", retryable=False,
                              status_code=status_code, provider_code=code, provider=PROVIDER)
        if code in _AUTH_CODES:
            raise ClientError(_AUTH_CODES[code], kind="auth", retryable=False,
                              status_code=status_code, provider_code=code, provider=PROVIDER)
        if code in _THROTTLE_CODES:
            raise ClientError(message or "积分资源站限流，已暂停请求", kind="throttle",
                              retryable=True, status_code=status_code,
                              provider_code=code, provider=PROVIDER)
        if code in _INVALID_CODES:
            raise ClientError(_INVALID_CODES[code], kind="invalid", retryable=False,
                              status_code=status_code, provider_code=code, provider=PROVIDER)
        if status_code == 401 or "请先登录" in message:
            raise ClientError("积分资源站令牌已失效，请重新绑定积分资源站", kind="auth", retryable=False,
                              status_code=status_code, provider_code=code or "401", provider=PROVIDER)
        if status_code == 429:
            raise ClientError(message or "积分资源站请求过于频繁", kind="throttle", retryable=True,
                              status_code=status_code, provider_code=code, provider=PROVIDER)
        if status_code >= 400:
            kind = "invalid" if status_code in (400, 404, 422) else "network"
            raise ClientError(message or f"积分资源站请求失败（HTTP {status_code}）", kind=kind,
                              retryable=status_code >= 500, status_code=status_code,
                              provider_code=code, provider=PROVIDER)
        if code and code not in ("0", "200", "OK", "SUCCESS"):
            raise ClientError(message or f"积分资源站返回错误（{code}）", kind="invalid",
                              retryable=False, status_code=status_code,
                              provider_code=code, provider=PROVIDER)

    async def _raw_request(self, method: str, url: str, *, params: dict | None = None,
                           json_body: dict | None = None, auth: bool = True,
                           count: bool = True, unlock: bool = False) -> Any:
        if auth and not self._configured():
            raise ClientError("积分资源站未绑定（缺少 App Key 或访问令牌），请在设置页绑定积分资源站",
                              kind="not_configured", retryable=False, provider=PROVIDER)
        if count:
            self._count_call()
        await (self._unlock_limiter.acquire() if unlock else self._limiter.acquire())
        last_exc: Exception | None = None
        for attempt in range(3):
            try:
                resp = await self.client.request(method, url, params=params, json=json_body,
                                                 headers=self._headers(auth=auth))
            except (httpx.TimeoutException, httpx.TransportError) as exc:
                last_exc = exc
                if attempt < 2:
                    await asyncio.sleep(1.0 * (attempt + 1))
                    continue
                raise ClientError(f"积分资源站网络错误：{type(exc).__name__}", kind="network",
                                  retryable=True, provider=PROVIDER)
            try:
                payload = resp.json()
            except Exception:
                payload = {}
            if resp.status_code == 429 and attempt < 2:
                retry_after = resp.headers.get("retry-after", "")
                await asyncio.sleep(min(30.0, _to_int(retry_after, 2) or 2))
                continue
            self._raise_for_payload(resp.status_code, payload)
            return payload
        raise ClientError(f"积分资源站网络错误：{type(last_exc).__name__ if last_exc else 'unknown'}",
                          kind="network", retryable=True, provider=PROVIDER)

    async def _request(self, method: str, path: str, *, params: dict | None = None,
                       json_body: dict | None = None, unlock: bool = False) -> Any:
        payload = await self._raw_request(method, self.base_url + path, params=params,
                                          json_body=json_body, unlock=unlock)
        if isinstance(payload, dict) and "data" in payload:
            data = payload.get("data")
            # OPENAPI 列表接口：data 为数组，分页信息在 meta 里，统一成 items 字典。
            if isinstance(data, list):
                meta = payload.get("meta") if isinstance(payload.get("meta"), dict) else {}
                return {
                    "items": data,
                    "total": _to_int(meta.get("total"), len(data)),
                    "pages": _to_int(meta.get("total_pages") or meta.get("pages"), 1),
                    "page": _to_int(meta.get("page"), 1),
                    "page_size": _to_int(meta.get("page_size"), len(data)),
                }
            return data
        return payload

    # -- 账号 -------------------------------------------------------------------
    async def profile(self, *, fresh: bool = False) -> dict:
        if not fresh and self._profile_cache and time.monotonic() - self._profile_cache[0] < 600:
            return self._profile_cache[1]
        data = await self._request("GET", "/me")
        data = data if isinstance(data, dict) else {}
        level = data.get("level") if isinstance(data.get("level"), dict) else {}
        prof = {
            "id": str(_first(data, "id", "user_id")),
            "user_number": str(_first(data, "user_number")),
            "nickname": str(_first(data, "nickname", "username", "name")),
            "points": _to_int(_first(data, "points", "balance", default=0)),
            "level": level,
            "is_member": bool(data.get("is_member")),
            "membership_type": str(_first(data, "membership_type")),
            "api_daily_limit": _to_int(_first(data, "api_daily_limit",
                                              default=level.get("api_daily_limit", 0))),
            "checkin_today": bool(data.get("checkin_today")),
            "last_checkin": str(_first(data, "last_checkin")),
            "raw": data,
        }
        self._profile_cache = (time.monotonic(), prof)
        return prof

    async def ledger(self, page: int = 1, page_size: int = 50) -> dict:
        data = await self._request("GET", "/ledger", params={"page": page, "page_size": page_size})
        return data if isinstance(data, dict) else {}

    async def notifications(self, page: int = 1, page_size: int = 50) -> dict:
        data = await self._request("GET", "/notifications", params={"page": page, "page_size": page_size})
        return data if isinstance(data, dict) else {}

    async def mark_notification_read(self, notif_id: Any) -> dict:
        data = await self._request("POST", f"/notifications/{notif_id}/read", json_body={})
        return data if isinstance(data, dict) else {}

    # 兼容旧接口名
    async def unread(self) -> dict:
        data = await self.notifications()
        items = data.get("items") or []
        return {"count": sum(1 for i in items if isinstance(i, dict) and not i.get("read")),
                "items": items}

    async def mark_read(self, notif_id: Any = "all") -> dict:
        if str(notif_id) == "all":
            data = await self.notifications()
            for item in data.get("items") or []:
                if isinstance(item, dict) and not item.get("read"):
                    await self.mark_notification_read(item.get("id"))
            return {"ok": True}
        return await self.mark_notification_read(notif_id)

    # -- 资源 ---------------------------------------------------------------------
    async def resources(self, *, tmdb_id: str = "", media_type: str = "", query: str = "",
                        page: int = 1, page_size: int = 50) -> dict:
        params: dict[str, Any] = {"page": page, "page_size": page_size}
        if tmdb_id:
            params["tmdb_id"] = tmdb_id
            if media_type:
                params["type"] = media_type
        elif query:
            params["q"] = query
        data = await self._request("GET", "/resources", params=params)
        return data if isinstance(data, dict) else {}

    async def resource_detail(self, slug: str) -> dict:
        data = await self._request("GET", f"/resources/{slug}")
        return data if isinstance(data, dict) else {}

    async def unlocks(self, page: int = 1, page_size: int = 50) -> dict:
        data = await self._request("GET", "/unlocks", params={"page": page, "page_size": page_size})
        return data if isinstance(data, dict) else {}

    def _candidate_from_item(self, item: dict, *, media_type: str = "", tmdb_id: str = "") -> ResourceCandidate | None:
        if not isinstance(item, dict):
            return None
        slug = str(_first(item, "slug", "id"))
        title = str(_first(item, "title", "media_title", "name"))
        if not slug:
            return None
        resolutions = item.get("video_resolution") or []
        if isinstance(resolutions, str):
            resolutions = [resolutions]
        res = ""
        best = -1
        for r in resolutions:
            rank = resolution_rank(str(r))
            if rank > best:
                best, res = rank, str(r)
        if not res:
            m = re.search(r"(2160|1080|720|480)\s*[Pp]|4K", title, re.I)
            res = m.group(0).upper().replace(" ", "") if m else ""
        size_raw = _first(item, "share_size", "size", "file_size")
        size_bytes = _to_int(size_raw, 0) if str(size_raw).strip().isdigit() else parse_size_to_bytes(size_raw)
        user = item.get("user") if isinstance(item.get("user"), dict) else {}
        is_unlocked = bool(item.get("is_unlocked"))
        return ResourceCandidate(
            source="hdhaven",
            slug=slug,
            title=title,
            media_type=str(_first(item, "media_type", "type", default=media_type)),
            tmdb_id=str(_first(item, "tmdb_id", default=tmdb_id)),
            year=str(_first(item, "year", "media_year")),
            episode_range=str(_first(item, "episode_range", "episodeRange")),
            res=res,
            size_bytes=size_bytes,
            size_text=_format_size(size_bytes) if size_bytes else str(size_raw or ""),
            uploader=str(_first(user, "nickname", "username")),
            pan_type=normalize_pan(_first(item, "pan_type", "pan")),
            points=_to_int(_first(item, "unlock_points", "unlockPoints", "points", default=0)),
            link="",
            access_code="",
            resource_id=slug,
            needs_unlock=not is_unlocked,
            raw=item,
        )

    async def search(self, sub_or_keyword: Any, media_type: str = "",
                     include_unlocked: bool = False) -> list[ResourceCandidate]:
        tmdb_id = ""
        title = ""
        if isinstance(sub_or_keyword, str):
            title = sub_or_keyword
        elif isinstance(sub_or_keyword, dict):
            tmdb_id = str(sub_or_keyword.get("tmdb_id") or "")
            title = str(sub_or_keyword.get("title") or "")
            media_type = media_type or str(sub_or_keyword.get("media_type") or "")
        else:
            tmdb_id = str(getattr(sub_or_keyword, "tmdb_id", "") or "")
            title = str(getattr(sub_or_keyword, "title", "") or "")
            media_type = media_type or str(getattr(sub_or_keyword, "media_type", "") or "")
        if not tmdb_id and not title:
            return []
        candidates: list[ResourceCandidate] = []
        page = 1
        while page <= 3:
            data = await self.resources(tmdb_id=tmdb_id, media_type=media_type,
                                        query=title, page=page, page_size=50)
            items = data.get("items") or []
            for item in items:
                if isinstance(item, dict) and item.get("is_unlocked") and not include_unlocked:
                    continue  # 已拥有资源跳过（不重复解锁/转存）
                cand = self._candidate_from_item(item, media_type=media_type, tmdb_id=tmdb_id)
                if cand is not None:
                    candidates.append(cand)
            pages = _to_int(data.get("pages") or 1, 1)
            if page >= pages or not items:
                break
            page += 1
        return candidates

    async def unlock(self, candidate: Any, max_points: int | None = None) -> UnlockResult:
        slug = str(getattr(candidate, "slug", "") or getattr(candidate, "resource_id", "") or "")
        if not slug:
            raise ClientError("HDHaven 候选缺少 slug，无法解锁", kind="invalid",
                              retryable=False, provider=PROVIDER)
        if max_points is None:
            price = _to_int(getattr(candidate, "points", 0), 0)
            cap = _to_int(_sget(self.settings, "hdhaven_unlock_max_points", "0"), 0)
            max_points = cap if cap > 0 else price
        points_before: int | None = None
        try:
            points_before = (await self.profile()).get("points")
        except ClientError:
            points_before = None
        data = await self._request("POST", f"/resources/{slug}/unlock",
                                   json_body={"max_points": int(max_points)}, unlock=True)
        data = data if isinstance(data, dict) else {}
        url = str(_first(data, "url", "share_url", "link"))
        code = str(_first(data, "access_code", "code"))
        already = bool(data.get("already_owned"))
        if not url:
            raise ClientError("积分资源站解锁响应未返回链接", kind="invalid", retryable=False,
                              provider=PROVIDER)
        lines = [ln.strip() for ln in url.splitlines() if ln.strip()]
        pan = normalize_pan(getattr(candidate, "pan_type", ""), lines[0] if lines else url)
        if len(lines) == 1:
            link = fold_access_code(lines[0], code, pan)
        else:
            # 多行链接（ed2k 列表）：逐行保留，引擎链接解析器逐条转存
            link = "\n".join(fold_access_code(ln, code, normalize_pan("", ln) or pan) for ln in lines)
        points_after: int | None = points_before if already else None
        if not already:
            try:
                points_after = (await self.profile(fresh=True)).get("points")
            except ClientError:
                points_after = None
        return UnlockResult(link=link, pan_type=pan, points_before=points_before,
                            points_after=points_after,
                            status="already_owned" if already else "ok")

    # -- 签到 -----------------------------------------------------------------------
    async def checkin(self) -> dict:
        """每日签到（+5 积分）。博弈签到 /checkin/gamble 默认不使用。"""
        data = await self._request("POST", "/checkin", json_body={})
        data = data if isinstance(data, dict) else {}
        already = bool(data.get("already_checked_in"))
        total = _to_int(_first(data, "points", "balance", "total", default=-1), -1)
        awarded = 0 if already else _to_int(_first(data, "awarded", "reward", default=5), 5)
        if total < 0:
            try:
                total = (await self.profile(fresh=True)).get("points")
            except ClientError:
                total = None
        elif not already and total <= 100:
            # points 字段为本次奖励时，以 profile 校准总积分
            awarded = total
            try:
                total = (await self.profile(fresh=True)).get("points")
            except ClientError:
                total = None
        return {
            "points": awarded,
            "message": "今日已签到" if already else f"签到成功，获得 {awarded} 积分",
            "total": total,
            "already": already,
        }

    # -- 状态 -------------------------------------------------------------------------
    async def status(self) -> AccountStatus:
        if not self._app_key:
            return AccountStatus(ok=False, configured=False,
                                 message="未配置积分资源站 App Key，请先在站点 /me#openapi 注册应用",
                                 needs_login=True, needs_manual=False)
        if not self._token:
            return AccountStatus(ok=False, configured=False,
                                 message="未绑定积分资源站，请点击「绑定积分资源站」完成授权",
                                 needs_login=True, needs_manual=False)
        try:
            prof = await self.profile()
            msg = f"已绑定 {prof.get('nickname') or prof.get('id')}，积分 {prof.get('points')}"
            if prof.get("checkin_today"):
                msg += "，今日已签到"
            return AccountStatus(ok=True, configured=True, message=msg)
        except ClientError as exc:
            return AccountStatus(ok=False, configured=True, message=exc.message,
                                 needs_login=exc.kind == "auth",
                                 needs_manual=exc.kind == "manual")
