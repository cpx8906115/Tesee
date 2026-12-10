"""123 云盘客户端：扫码/密码/token 登录、分享转存（copy/async + 秒传兜底）。

接口依据：research-115-123.md Part B。

要点：
- 主 API https://www.123pan.com/b/api，登录主机 login.123pan.com；
  JWT Bearer，无 refresh 端点，401 时密码重登一次（无密码则提示扫码）。
- 每请求带 AList 风格 CRC32 查询签名（见 :func:`sign_query`）与
  platform: web / app-version: 3 头；签名是否强制未知，带上无害。
- 转存：share/get 递归枚举 -> 目标目录建镜像文件夹 -> POST file/copy/async
  （snake_case file_list，每条 parent_file_id 为目标文件夹）-> 列目标目录
  按名称+大小验证；copy 失败时逐文件秒传（upload_request etag）兜底。
- 陌生设备风控（短信/微信验证）-> manual，不自动重试撞风控。
- token/密码只经 SettingsStore 加密存取，永不打印、永不进错误消息。
"""

from __future__ import annotations

import asyncio
import base64
import json
import random as _random
import re
import time
import uuid
import zlib
from datetime import datetime, timedelta, timezone
from typing import Any
from urllib.parse import urlsplit

import httpx

try:
    from ..errors import ClientError
except Exception:  # pragma: no cover
    try:
        from app.errors import ClientError  # type: ignore
    except Exception:

        class ClientError(Exception):  # type: ignore[no-redef]
            def __init__(self, message: str, kind: str = "unknown", retryable: bool | None = None,
                         status_code: int | None = None, provider_code: Any = None,
                         provider: str = "") -> None:
                self.kind = kind
                self.message = message or kind
                self.retryable = (kind in ("network", "throttle")) if retryable is None else bool(retryable)
                self.status_code = status_code
                self.provider_code = provider_code
                self.provider = provider
                super().__init__(self.message)


try:
    from .common import AccountStatus, FileEntry, QRSession, RateLimiter, TransferResult  # type: ignore
except Exception:  # pragma: no cover
    from dataclasses import dataclass, field

    @dataclass
    class FileEntry:  # type: ignore[no-redef]
        id: str
        name: str
        size: int = 0
        is_dir: bool = False
        parent_id: str = ""
        raw: dict = field(default_factory=dict)

    @dataclass
    class TransferResult:  # type: ignore[no-redef]
        ok: bool
        status: str
        detail: str = ""
        error: str = ""
        target_dir: str = ""
        landed_names: list = field(default_factory=list)

    @dataclass
    class QRSession:  # type: ignore[no-redef]
        session_id: str
        qr_content: str
        status: str = "waiting"
        message: str = ""
        expires_at: float = 0.0
        extra: dict = field(default_factory=dict)

    @dataclass
    class AccountStatus:  # type: ignore[no-redef]
        ok: bool
        configured: bool
        message: str = ""
        needs_login: bool = False
        needs_manual: bool = False

    class RateLimiter:  # type: ignore[no-redef]
        def __init__(self, min_interval: float = 3.0) -> None:
            self.min_interval = max(0.0, float(min_interval))
            self._last = 0.0
            self._lock: asyncio.Lock | None = None

        async def acquire(self) -> None:
            if self.min_interval <= 0:
                return
            if self._lock is None:
                self._lock = asyncio.Lock()
            async with self._lock:
                now = time.monotonic()
                wait = self._last + self.min_interval - now
                if wait > 0:
                    await asyncio.sleep(wait)
                self._last = time.monotonic()


try:
    from ..engine.links import ShareLink, parse_share_links  # type: ignore
except Exception:  # pragma: no cover
    ShareLink = None  # type: ignore
    parse_share_links = None  # type: ignore


PROVIDER = "p123"
BASE = "https://www.123pan.com/b/api"
LOGIN_HOST = "https://login.123pan.com"
_SIGN_TABLE = "adefghlmyijnopkqrstubcvwsz"
_CST = timezone(timedelta(hours=8))
_UA = ("Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
       "(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36")


def _crc32(text: str) -> int:
    return zlib.crc32(text.encode("utf-8")) & 0xFFFFFFFF


def sign_query(path: str, params: dict | None = None, *, timestamp: int | None = None,
               random_value: int | None = None, now: datetime | None = None) -> dict:
    """AList 风格 CRC32 查询签名，返回带签名参数的新 params dict。

    算法：CST 时间 ``YYYYMMDDHHmm`` 每位数字映射到签名表 -> timeSign=crc32；
    data="{ts}|{random}|{path}|web|3|{timeSign}" -> dataSign=crc32；
    追加参数 ``{timeSign: "{ts}-{random}-{dataSign}"}``。
    ``path`` 为 URL pathname（如 /b/api/file/list/new）。
    timestamp/random_value/now 可注入以便确定性测试。
    """
    ts = int(timestamp) if timestamp is not None else int(time.time())
    if now is not None:
        moment = now.astimezone(_CST) if now.tzinfo else now.replace(tzinfo=_CST)
    else:
        moment = datetime.fromtimestamp(ts, tz=_CST)
    now_str = moment.strftime("%Y%m%d%H%M")
    mapped = "".join(_SIGN_TABLE[int(digit)] for digit in now_str)
    time_sign = str(_crc32(mapped))
    rand = int(random_value) if random_value is not None else int(round(1e7 * _random.random()))
    data = f"{ts}|{rand}|{path}|web|3|{time_sign}"
    data_sign = str(_crc32(data))
    out = dict(params or {})
    out[time_sign] = f"{ts}-{rand}-{data_sign}"
    return out


def _err(kind: str, message: str, **kw: Any) -> ClientError:
    return ClientError(message, kind=kind, provider=PROVIDER, **kw)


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


def _sset(settings: Any, key: str, value: Any, secret: bool = False) -> None:
    if settings is None:
        return
    if isinstance(settings, dict):
        settings[key] = value
        return
    fn = getattr(settings, "set_secret", None) if secret else getattr(settings, "set", None)
    if fn is None:
        fn = getattr(settings, "set", None)
    if fn is not None:
        fn(key, value)


def _sget_float(settings: Any, key: str, default: float) -> float:
    raw = _sget(settings, key, "")
    try:
        return float(raw) if raw != "" else default
    except (TypeError, ValueError):
        return default


def _first(d: Any, *keys: str, default: Any = None) -> Any:
    if not isinstance(d, dict):
        return default
    for key in keys:
        if key in d and d[key] is not None:
            return d[key]
    return default


def _first_obj(obj: Any, *names: str) -> Any:
    if isinstance(obj, dict):
        for name in names:
            if obj.get(name) not in (None, ""):
                return obj.get(name)
        return None
    for name in names:
        val = getattr(obj, name, None)
        if val not in (None, ""):
            return val
    return None


def _as_int(value: Any, default: int = 0) -> int:
    try:
        return int(float(value))
    except (TypeError, ValueError):
        return default


def parse_123_link(link: Any) -> tuple[str, str]:
    """从 ShareLink/str 解析 (share_key, code)。提取码大小写不敏感但原样保留。"""
    if link is not None and not isinstance(link, str):
        key = str(_first_obj(link, "key", "share_key", "shareKey", "id") or "")
        code = str(_first_obj(link, "code", "password", "pwd", "share_pwd") or "")
        url = str(_first_obj(link, "url", "link", "raw") or "")
        if key:
            return key, code
        if url:
            return parse_123_link(url)
        raise _err("invalid", "无法从链接对象解析 123 分享码")
    text = str(link or "").strip()
    if not text:
        raise _err("invalid", "123 链接为空")
    if parse_share_links is not None:
        try:
            for item in parse_share_links(text):
                if getattr(item, "pan", "") == "123" and getattr(item, "key", ""):
                    return str(item.key), str(getattr(item, "code", "") or "")
        except Exception:
            pass
    share_key = ""
    code = ""
    match = re.search(r"/s/([A-Za-z0-9][A-Za-z0-9_-]*)", text)
    if match:
        share_key = match.group(1)
    try:
        from urllib.parse import parse_qsl
        query = urlsplit(text if "://" in text else f"https://{text}").query
        for name, value in parse_qsl(query, keep_blank_values=True):
            if name.lower() in ("pwd", "code", "passcode", "accesscode", "share_pwd") and value:
                code = value
    except ValueError:
        pass
    if not code:
        match = re.search(r"(?:提取码|访问码|密码)\s*[:：]\s*([A-Za-z0-9]{4,8})", text)
        if match:
            code = match.group(1)
    if not share_key:
        raise _err("invalid", "无法解析 123 分享链接")
    return share_key, code


def _entry_from_raw(raw: dict, parent_id: Any = 0) -> FileEntry:
    return FileEntry(
        id=str(_first(raw, "FileId", "fileId", "id", default="") or ""),
        name=str(_first(raw, "FileName", "fileName", "name", default="") or ""),
        size=_as_int(_first(raw, "Size", "size", default=0), 0),
        is_dir=_as_int(_first(raw, "Type", "type", default=0), 0) == 1,
        parent_id=str(parent_id),
        raw=raw,
    )


class P123Client:
    """123 云盘客户端（异步）。"""

    def __init__(self, settings: Any, client: httpx.AsyncClient | None = None,
                 transport: httpx.AsyncBaseTransport | None = None, timeout: float = 15.0) -> None:
        self.settings = settings
        self._own_client = client is None
        self.client = client or httpx.AsyncClient(timeout=httpx.Timeout(timeout), transport=transport,
                                                  follow_redirects=True, trust_env=False)
        self._limiter = RateLimiter(_sget_float(settings, "p123_min_interval_sec", 0.1))
        self._qr_sessions: dict[str, dict] = {}
        self._sms_sessions: dict[str, dict] = {}
        self._probe_at = 0.0
        # 锁按事件循环惰性创建：客户端被主循环与 Tesee 线程循环共用，
        # asyncio.Lock 跨循环竞争会抛 bound-to-different-loop。
        self._relogin_lock_state: tuple[Any, asyncio.Lock] | None = None

    @property
    def _relogin_lock(self) -> asyncio.Lock:  # type: ignore[override]
        loop = asyncio.get_running_loop()
        if self._relogin_lock_state is None \
                or self._relogin_lock_state[0] is not loop:
            self._relogin_lock_state = (loop, asyncio.Lock())
        return self._relogin_lock_state[1]

    async def aclose(self) -> None:
        if self._own_client:
            await self.client.aclose()

    async def __aenter__(self) -> "P123Client":
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    # -- token ------------------------------------------------------------
    def _token(self) -> str:
        token = _sget(self.settings, "p123_token", "", secret=True).strip()
        if token.lower().startswith("bearer "):
            token = token[7:].strip()
        return token

    def _persist_token(self, token: str) -> None:
        token = str(token or "").strip()
        if token.lower().startswith("bearer "):
            token = token[7:].strip()
        if token:
            _sset(self.settings, "p123_token", token, secret=True)
            self._probe_at = 0.0

    @staticmethod
    def _jwt_exp(token: str) -> float:
        parts = token.split(".")
        if len(parts) != 3:
            return 0.0
        try:
            payload = parts[1] + "=" * (-len(parts[1]) % 4)
            data = json.loads(base64.urlsafe_b64decode(payload.encode("ascii")))
            return float(data.get("exp") or 0)
        except Exception:
            return 0.0

    def _headers(self, auth: bool = True, json_body: bool = False) -> dict[str, str]:
        headers = {
            "User-Agent": _UA,
            "platform": "web",
            "app-version": "3",
            "origin": "https://www.123pan.com",
            "referer": "https://www.123pan.com/",
            "Accept": "application/json, text/plain, */*",
        }
        if json_body:
            headers["content-type"] = "application/json"
        if auth:
            token = self._token()
            if token:
                headers["authorization"] = f"Bearer {token}"
        return headers

    # -- HTTP 基础 --------------------------------------------------------
    async def _request(self, method: str, path: str, *, params: dict | None = None,
                       json_body: dict | None = None, auth: bool = True, sign: bool = True,
                       retry_auth: bool = True) -> dict:
        await self._limiter.acquire()
        url = f"{BASE}{path}"
        pathname = urlsplit(url).path
        final_params = sign_query(pathname, params) if sign else dict(params or {})
        try:
            response = await self.client.request(
                method, url, params=final_params, json=json_body,
                headers=self._headers(auth=auth, json_body=json_body is not None))
        except httpx.TimeoutException:
            raise _err("network", "123 请求超时")
        except httpx.HTTPError:
            raise _err("network", "123 网络请求失败")
        if response.status_code == 429:
            raise _err("throttle", "123 请求过于频繁（429）", status_code=429)
        if response.status_code >= 500:
            raise _err("network", f"123 服务异常（HTTP {response.status_code}）",
                       status_code=response.status_code)
        try:
            body = response.json()
        except ValueError:
            raise _err("invalid", "123 返回了非 JSON 响应", status_code=response.status_code)
        if not isinstance(body, dict):
            body = {"data": body}
        code = _as_int(body.get("code"), -999) if body.get("code") is not None else 0
        message = str(_first(body, "message", "msg", default="") or "")
        if code in (0, 200) and response.status_code < 400:
            return body
        if any(h in message for h in ("安全风险", "短信验证码", "微信进行登录", "人机验证", "验证码")):
            raise _err("manual", "123 账号触发安全验证，请先在 123 网页登录一次或用扫码登录",
                       provider_code=code, status_code=response.status_code)
        if code == 401 or response.status_code == 401:
            if auth and retry_auth:
                await self._relogin_once()
                return await self._request(method, path, params=params, json_body=json_body,
                                           auth=auth, sign=sign, retry_auth=False)
            raise _err("auth", "123 登录已失效，请重新扫码或粘贴 token",
                       provider_code=code, status_code=response.status_code)
        if code == 429:
            raise _err("throttle", "123 请求过于频繁", provider_code=code)
        if code == 5112:
            raise _err("auth", "123 需要登录后操作", provider_code=code)
        if code == 5113:
            raise _err("manual", "123 流量或配额已超限", provider_code=code)
        raise _err("invalid", f"123 接口错误：{message or code}",
                   provider_code=code, status_code=response.status_code)

    async def _login_request(self, method: str, path: str, *, params: dict | None = None,
                             json_body: dict | None = None, raw: bool = False) -> dict:
        await self._limiter.acquire()
        try:
            response = await self.client.request(
                method, f"{LOGIN_HOST}{path}", params=params, json=json_body,
                headers=self._headers(auth=False, json_body=json_body is not None))
        except httpx.TimeoutException:
            raise _err("network", "123 登录请求超时")
        except httpx.HTTPError:
            raise _err("network", "123 登录网络请求失败")
        if response.status_code == 429:
            raise _err("throttle", "123 登录请求过于频繁（429）", status_code=429)
        try:
            body = response.json()
        except ValueError:
            raise _err("invalid", "123 登录返回了非 JSON 响应", status_code=response.status_code)
        if not isinstance(body, dict):
            body = {"data": body}
        message = str(_first(body, "message", "msg", default="") or "")
        if not raw and any(h in message for h in ("安全风险", "短信验证码", "微信进行登录", "验证码", "人机验证")):
            raise _err("manual", "123 登录触发安全验证，请改用扫码登录或先在网页登录一次",
                       provider_code=body.get("code"), status_code=response.status_code)
        return body

    # -- 登录 -------------------------------------------------------------
    async def login_password(self, username: str | None = None, password: str | None = None) -> str:
        """账号密码登录（@ 走邮箱表单，否则 passport 表单），成功返回 token。"""
        user = username if username is not None else _sget(self.settings, "p123_username", "")
        pwd = password if password is not None else _sget(self.settings, "p123_password", "", secret=True)
        if not user or not pwd:
            raise _err("not_configured", "123 账号密码尚未配置")
        if "@" in user:
            payload = {"mail": user, "password": pwd, "type": 2}
        else:
            payload = {"passport": user, "password": pwd, "remember": True}
        body = await self._login_request("POST", "/api/user/sign_in", json_body=payload)
        code = _as_int(body.get("code"), -999)
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        token = str(_first(data, "token", "accessToken", default="") or "")
        if code != 200 or not token:
            message = str(_first(body, "message", "msg", default="") or "")
            raise _err("auth", f"123 登录失败：{message or '账号或密码错误'}", provider_code=code)
        self._persist_token(token)
        if username is not None:
            _sset(self.settings, "p123_username", user)
        if password is not None:
            _sset(self.settings, "p123_password", pwd, secret=True)
        return token

    # -- 短信登录 ---------------------------------------------------------
    @staticmethod
    def _normalize_phone(phone: str) -> str:
        digits = "".join(ch for ch in str(phone or "") if ch.isdigit())
        if digits.startswith("86") and len(digits) == 13:
            digits = digits[2:]
        if len(digits) != 11 or not digits.startswith("1"):
            raise _err("invalid", "请输入正确的 11 位手机号")
        return digits

    async def send_sms_code(self, phone: str) -> dict:
        """发送登录短信验证码（operation=2 登录验证码）。

        先走 get_vCodeV2；服务端要求人机验证（11003）时明确提示；
        V2 非人机失败再试旧版 get_vCode。
        """
        phone = self._normalize_phone(phone)
        body = await self._login_request(
            "POST", "/api/user/get_vCodeV2", raw=True,
            json_body={"operation": 2, "passport": phone, "platformAttr": "web"})
        code = _as_int(body.get("code"), -999)
        if code == 11003:
            raise _err("manual", "123 发码需要人机验证，请先在 123 网页登录一次后重试，"
                                 "或改用账号密码/扫码登录", provider_code=code)
        if code not in (0, 200):
            body = await self._login_request(
                "POST", "/api/user/get_vCode", raw=True,
                json_body={"operation": 2, "passport": phone})
            code = _as_int(body.get("code"), -999)
            if code == 11003:
                raise _err("manual", "123 发码需要人机验证，请先在 123 网页登录一次后重试，"
                                     "或改用账号密码/扫码登录", provider_code=code)
            if code not in (0, 200):
                message = str(_first(body, "message", "msg", default="") or "")
                if "频繁" in message or code == 429:
                    raise _err("throttle", "123 发码过于频繁，请稍后再试", provider_code=code)
                raise _err("auth", f"123 短信发送失败：{message or code}", provider_code=code)
        session_id = f"p123sms-{int(time.time() * 1000)}-{len(self._sms_sessions) + 1}"
        self._sms_sessions[session_id] = {"phone": phone, "expires_at": time.time() + 300}
        return {"session_id": session_id, "phone_masked": f"{phone[:3]}****{phone[-4:]}",
                "expires_in": 300}

    async def login_sms(self, session_id: str, code: str) -> str:
        """用短信验证码登录，成功返回 token 并落盘。"""
        session = self._sms_sessions.get(str(session_id))
        if not session:
            raise _err("invalid", "短信登录会话已失效，请重新发送验证码")
        if time.time() > float(session.get("expires_at") or 0):
            self._sms_sessions.pop(str(session_id), None)
            raise _err("invalid", "验证码已过期，请重新发送")
        code = str(code or "").strip()
        if not code.isdigit() or not (4 <= len(code) <= 6):
            raise _err("invalid", "请输入短信验证码")
        phone = str(session["phone"])
        payloads = [
            {"passport": phone, "vCode": code, "remember": True},
            {"passport": phone, "vCode": code, "type": 3, "remember": True},
            {"passport": phone, "code": code, "remember": True},
        ]
        last_message = ""
        last_code = -999
        for payload in payloads:
            body = await self._login_request("POST", "/api/user/sign_in", raw=True, json_body=payload)
            resp_code = _as_int(body.get("code"), -999)
            data = body.get("data") if isinstance(body.get("data"), dict) else {}
            token = str(_first(data, "token", "access_token", default="") or "")
            if resp_code == 200 and token:
                self._persist_token(token)
                _sset(self.settings, "p123_username", phone)
                self._sms_sessions.pop(str(session_id), None)
                return token
            last_code = resp_code
            last_message = str(_first(body, "message", "msg", default="") or "")
            if any(h in last_message for h in ("验证码错误", "验证码不正确", "验证码失效", "验证码已过期")):
                break
            if "频繁" in last_message or resp_code == 429:
                raise _err("throttle", "123 登录过于频繁，请稍后再试", provider_code=resp_code)
        raise _err("auth", f"123 短信登录失败：{last_message or last_code}", provider_code=last_code)

    async def _relogin_once(self) -> None:
        async with self._relogin_lock:
            # 锁内复查：可能已有其他协程刷新了 token
            exp = self._jwt_exp(self._token())
            if self._token() and exp and exp > time.time() + 60 and self._probe_at:
                return
            username = _sget(self.settings, "p123_username", "")
            password = _sget(self.settings, "p123_password", "", secret=True)
            if username and password:
                await self.login_password()
                return
            raise _err("auth", "123 登录已失效，请重新扫码或粘贴 token")

    async def start_qr_login(self) -> QRSession:
        body = await self._login_request("GET", "/api/user/qr-code/generate")
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        uni_id = str(_first(data, "uniID", "uniId", "uni_id", default="") or "")
        url = str(_first(data, "url", default="") or "")
        if not uni_id or not url:
            raise _err("network", "123 二维码获取失败，请稍后重试")
        session_id = uni_id
        qr_content = f"{url}?env=production&uniID={uni_id}&source=123pan&type=login"
        expires_at = time.time() + 300
        self._qr_sessions[session_id] = {"uni_id": uni_id, "qr_content": qr_content,
                                         "expires_at": expires_at}
        return QRSession(session_id=session_id, qr_content=qr_content, status="waiting",
                         message="请使用 123 云盘 App 扫码登录", expires_at=expires_at)

    async def poll_qr_login(self, session_id: str) -> QRSession:
        session = self._qr_sessions.get(str(session_id), {"uni_id": str(session_id),
                                                          "qr_content": "", "expires_at": 0.0})
        uni_id = str(session.get("uni_id") or session_id)
        qr_content = str(session.get("qr_content") or "")
        expires_at = float(session.get("expires_at") or 0.0)
        body = await self._login_request("GET", "/api/user/qr-code/result", params={"uniID": uni_id})
        code = _as_int(body.get("code"), -999)
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        login_status = _as_int(_first(data, "loginStatus", "status", default=0), 0)
        token = str(_first(data, "token", default="") or "")
        if login_status == 3 or (code == 200 and token):
            if token:
                self._persist_token(token)
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content=qr_content, status="authorized",
                             message="123 登录成功", expires_at=expires_at, extra={"authorized": True})
        if login_status == 4:
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content=qr_content, status="expired",
                             message="二维码已过期，请重新获取", expires_at=expires_at)
        if login_status == 2:
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content=qr_content, status="expired",
                             message="扫码登录已取消，请重新获取", expires_at=expires_at)
        if login_status == 1:
            return QRSession(session_id=str(session_id), qr_content=qr_content, status="scanned",
                             message="已扫码，请在手机上确认", expires_at=expires_at)
        return QRSession(session_id=str(session_id), qr_content=qr_content, status="waiting",
                         message="等待扫码", expires_at=expires_at)

    async def set_token(self, token: str) -> bool:
        """粘贴 token 登录（自动剥 Bearer 前缀）。"""
        cleaned = str(token or "").strip()
        if cleaned.lower().startswith("bearer "):
            cleaned = cleaned[7:].strip()
        if not cleaned:
            raise _err("invalid", "123 token 为空")
        self._persist_token(cleaned)
        return True

    async def _ensure_auth(self, probe: bool = True) -> None:
        token = self._token()
        if not token:
            username = _sget(self.settings, "p123_username", "")
            password = _sget(self.settings, "p123_password", "", secret=True)
            if username and password:
                await self.login_password()
                return
            raise _err("not_configured", "123 尚未登录，请扫码、密码登录或粘贴 token")
        exp = self._jwt_exp(token)
        if exp and exp <= time.time():
            await self._relogin_once()
            return
        if probe and time.time() - self._probe_at > 60:
            await self._request("GET", "/user/info", retry_auth=True)
            self._probe_at = time.time()

    # -- 文件列表 / 目录 ----------------------------------------------------
    async def list_dir(self, parent_id: int | str = 0) -> list[FileEntry]:
        """列目录（分页，Next==-1 停止；文件夹 Type==1）。"""
        await self._ensure_auth()
        parent = _as_int(parent_id, 0)
        entries: list[FileEntry] = []
        page = 1
        while True:
            body = await self._request("GET", "/file/list/new", params={
                "driveId": 0, "limit": 100, "Page": page, "parentFileId": parent,
                "orderBy": "file_id", "orderDirection": "asc", "trashed": "false",
                "SearchData": "", "OnlyLookAbnormalFile": 0, "event": "homeListFile",
                "operateType": 4, "inDirectSpace": "false", "fileCategory": 0,
            })
            data = body.get("data") if isinstance(body.get("data"), dict) else {}
            info_list = data.get("InfoList") if isinstance(data.get("InfoList"), list) else []
            entries.extend(_entry_from_raw(item, parent) for item in info_list if isinstance(item, dict))
            nxt = str(_first(data, "Next", default="-1"))
            if not info_list or nxt == "-1":
                break
            page += 1
            if page > 100:
                break
        return entries

    async def ensure_dir(self, name: str, parent_id: int | str = 0) -> FileEntry:
        """定位或创建目录（upload_request type=1，建后回查 id；支持 a/b 嵌套）。"""
        await self._ensure_auth()
        segments = [seg for seg in str(name or "").split("/") if seg]
        current = _as_int(parent_id, 0)
        current_entry = FileEntry(id=str(current), name="", is_dir=True)
        for segment in segments:
            found: FileEntry | None = None
            for entry in await self.list_dir(current):
                if entry.is_dir and entry.name == segment:
                    found = entry
                    break
            if found is not None:
                current_entry = found
                current = _as_int(found.id, current)
                continue
            body = await self._request("POST", "/file/upload_request", json_body={
                "driveId": 0, "etag": "", "fileName": segment, "parentFileId": current,
                "size": 0, "type": 1, "duplicate": 0,
            })
            data = body.get("data") if isinstance(body.get("data"), dict) else {}
            new_id = _as_int(_first(data, "FileId", "fileId", "DirID", "dirId", "id", default=0), 0)
            if new_id:
                current_entry = FileEntry(id=str(new_id), name=segment, is_dir=True,
                                          parent_id=str(current), raw=data)
                current = new_id
                continue
            for entry in await self.list_dir(current):
                if entry.is_dir and entry.name == segment:
                    found = entry
                    break
            if found is None:
                raise _err("invalid", f"123 目录「{segment}」创建后未能确认")
            current_entry = found
            current = _as_int(found.id, current)
        return current_entry

    # -- 分享 -------------------------------------------------------------
    async def list_share(self, share_key: str, code: str = "",
                         parent_id: int | str = 0) -> list[FileEntry]:
        """列分享内一层文件（公开分享无需登录，带 token 时一并发送）。"""
        parent = _as_int(parent_id, 0)
        entries: list[FileEntry] = []
        page = 1
        while True:
            params: dict[str, Any] = {
                "shareKey": share_key, "limit": 100, "next": 0, "Page": page,
                "parentFileId": parent, "orderBy": "file_name", "orderDirection": "asc",
                "event": "homeListFile",
            }
            if code:
                params["SharePwd"] = code
            body = await self._request("GET", "/share/get", params=params, auth=True, retry_auth=False)
            data = body.get("data") if isinstance(body.get("data"), dict) else {}
            info_list = data.get("InfoList") if isinstance(data.get("InfoList"), list) else []
            entries.extend(_entry_from_raw(item, parent) for item in info_list if isinstance(item, dict))
            nxt = str(_first(data, "Next", default="-1"))
            if not info_list or nxt == "-1":
                break
            page += 1
            if page > 100:
                break
        return entries

    async def _walk_share(self, share_key: str, code: str, parent_id: int = 0,
                          rel_parent: str = "") -> list[tuple[FileEntry, str]]:
        out: list[tuple[FileEntry, str]] = []
        for entry in await self.list_share(share_key, code, parent_id):
            out.append((entry, rel_parent))
            if entry.is_dir:
                child_rel = f"{rel_parent}/{entry.name}" if rel_parent else entry.name
                out.extend(await self._walk_share(share_key, code, _as_int(entry.id, 0), child_rel))
        return out

    async def list_share_recursive(self, share_key: str, code: str = "",
                                   parent_id: int | str = 0) -> list[FileEntry]:
        """递归列分享全部条目（文件夹+文件平铺）。"""
        walked = await self._walk_share(share_key, code, _as_int(parent_id, 0))
        return [entry for entry, _ in walked]

    # -- 转存 -------------------------------------------------------------
    async def _instant_transfer(self, entry: FileEntry, target_id: int) -> bool:
        """秒传兜底：upload_request 以 etag 物化文件。"""
        etag = str(_first(entry.raw, "Etag", "etag", default="") or "")
        if not etag:
            return False
        try:
            body = await self._request("POST", "/file/upload_request", json_body={
                "driveId": 0, "etag": etag, "fileName": entry.name,
                "parentFileId": target_id, "size": entry.size, "type": 0, "duplicate": 0,
            })
        except ClientError:
            return False
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        reuse = str(_first(data, "Reuse", "reuse", default="") or "").lower()
        return reuse == "true" or _as_int(body.get("code"), -999) == 0

    async def transfer_share(self, link: Any, target_dir: str = "来自：分享") -> TransferResult:
        """分享转存：递归枚举 -> 建镜像目录 -> copy/async -> 验证（秒传兜底）。"""
        share_key, code = parse_123_link(link)
        await self._ensure_auth(probe=True)
        walked = await self._walk_share(share_key, code)
        files = [(entry, rel) for entry, rel in walked if not entry.is_dir]
        if not files:
            raise _err("invalid", "123 分享内没有可转存的文件")
        target_text = str(target_dir or "来自：分享")
        if target_text.isdigit():
            target_root_id = _as_int(target_text, 0)
        else:
            target_root_id = _as_int((await self.ensure_dir(target_text)).id, 0)
        # 镜像子文件夹：rel_parent -> 目标文件夹 id
        folder_ids: dict[str, int] = {"": target_root_id}
        for entry, rel in walked:
            if entry.is_dir:
                child_rel = f"{rel}/{entry.name}" if rel else entry.name
                if child_rel not in folder_ids:
                    parent_target = folder_ids.get(rel, target_root_id)
                    created = await self.ensure_dir(entry.name, parent_target)
                    folder_ids[child_rel] = _as_int(created.id, parent_target)
        # 幂等核对：目标文件夹已有同名同大小文件则跳过
        listings: dict[int, list[FileEntry]] = {}

        async def _listing(folder_id: int) -> list[FileEntry]:
            if folder_id not in listings:
                listings[folder_id] = await self.list_dir(folder_id)
            return listings[folder_id]

        pending: list[tuple[FileEntry, int]] = []
        expected: list[tuple[FileEntry, int]] = []
        for entry, rel in files:
            folder_id = folder_ids.get(rel, target_root_id)
            expected.append((entry, folder_id))
            existing = await _listing(folder_id)
            if any(e.name == entry.name and e.size == entry.size for e in existing):
                continue
            pending.append((entry, folder_id))
        expected_names = [entry.name for entry, _ in expected]
        if not pending:
            return TransferResult(ok=True, status="exists", detail="目标目录已有同名文件，跳过转存",
                                  target_dir=target_text, landed_names=expected_names)
        # 按目标文件夹分组 copy/async
        by_folder: dict[int, list[FileEntry]] = {}
        for entry, folder_id in pending:
            by_folder.setdefault(folder_id, []).append(entry)
        failed: list[tuple[FileEntry, int]] = []
        for folder_id, group in by_folder.items():
            for start in range(0, len(group), 50):
                chunk = group[start:start + 50]
                payload: dict[str, Any] = {
                    "share_key": share_key,
                    "current_level": 1,
                    "event": "transfer",
                    "file_list": [
                        {
                            "drive_id": 0,
                            "file_id": _as_int(entry.id, 0),
                            "file_name": entry.name,
                            "etag": str(_first(entry.raw, "Etag", "etag", default="") or ""),
                            "parent_file_id": folder_id,
                        }
                        for entry in chunk
                    ],
                }
                if code:
                    payload["share_pwd"] = code
                try:
                    await self._request("POST", "/file/copy/async", json_body=payload)
                except ClientError as exc:
                    if exc.kind in ("auth", "throttle", "manual", "network"):
                        raise
                    failed.extend((entry, folder_id) for entry in chunk)
        # copy 失败的逐文件秒传兜底
        for entry, folder_id in failed:
            await self._instant_transfer(entry, folder_id)
        # 验证落盘（异步 copy 可能稍滞后，重试 3 次）
        delay = _sget_float(self.settings, "p123_verify_delay_sec", 1.0)
        landed: list[str] = []
        for attempt in range(3):
            listings.clear()
            landed = []
            for entry, folder_id in expected:
                existing = await _listing(folder_id)
                if any(e.name == entry.name and e.size == entry.size for e in existing):
                    landed.append(entry.name)
            if len(landed) == len(expected):
                return TransferResult(ok=True, status="ok", detail="转存成功",
                                      target_dir=target_text, landed_names=landed)
            if attempt < 2:
                await asyncio.sleep(max(0.0, delay))
        if landed:
            return TransferResult(ok=False, status="failed",
                                  detail=f"部分文件已落盘（{len(landed)}/{len(expected)}）",
                                  error="转存未完全落盘", target_dir=target_text,
                                  landed_names=landed)
        raise _err("invalid", "123 转存后未在目标目录确认到文件")

    # -- 状态 -------------------------------------------------------------
    async def status(self) -> AccountStatus:
        has_token = bool(self._token())
        has_password = bool(_sget(self.settings, "p123_username", "")
                            and _sget(self.settings, "p123_password", "", secret=True))
        if not has_token and not has_password:
            return AccountStatus(ok=False, configured=False, message="123 未登录", needs_login=True)
        try:
            body = await self._request("GET", "/user/info")
            self._probe_at = time.time()
            data = body.get("data") if isinstance(body.get("data"), dict) else {}
            nickname = str(_first(data, "Nickname", "nickname", "NickName", "username", default="") or "")
            message = "123 已登录" + (f"（{nickname}）" if nickname else "")
            return AccountStatus(ok=True, configured=True, message=message)
        except ClientError as exc:
            return AccountStatus(ok=False, configured=True, message=f"123 状态异常：{exc.message}",
                                 needs_login=exc.kind == "auth", needs_manual=exc.kind == "manual")


Pan123Client = P123Client
