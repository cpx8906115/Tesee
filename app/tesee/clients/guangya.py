"""光鸭云盘客户端：设备码扫码登录、令牌刷新、分享转存、云添加。

接口依据：research-guangya.md（wangpan-manager / AList / urldb 三家源码事实）。

要点：
- 账号主机 account.guangyapan.com（Authing 风格头），文件主机 api.guangyapan.com
  （did/dt/traceparent/smid 头）；device_id 与 smid 本地生成后持久化复用。
- access_token 2 小时；refresh_token 轮换，刷新单飞（asyncio.Lock），
  响应带新 refresh_token 时必须覆盖保存；invalid_grant -> 提示重新扫码。
- 转存四步：get_share_summary（可省）-> get_share_access_token ->
  get_share_page_files_list -> restore_share；restore_share 不返回新 fid，
  靠「转存前快照 -> 转存 -> diff」确认落盘。
- 全部请求全局串行 + 0.35 秒间隔；仅连接错误（ConnectError）指数退避重试，
  429 立即抛 throttle 并携带 Retry-After 信息；401/403 刷新后重试一次。
- 凭据只经 SettingsStore 加密存取，永不打印、永不进错误消息。
"""

from __future__ import annotations

import asyncio
import base64
import json
import platform
import re
import time
import uuid
from typing import Any
from urllib.parse import parse_qsl, urlsplit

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
    from .common import (  # type: ignore
        PRIORITY_BATCH,
        PRIORITY_PLAYBACK,
        AccountStatus,
        FileEntry,
        PrioritySerialGate,
        QRSession,
        RateLimiter,
        TransferResult,
    )
except Exception:  # pragma: no cover - 核心层未就绪时的兜底（字段与契约一致）
    from dataclasses import dataclass, field

    PRIORITY_PLAYBACK = 0
    PRIORITY_BATCH = 1

    class PrioritySerialGate:  # type: ignore[no-redef]
        """兜底实现：退化为串行锁 + 间隔（无优先级）。"""

        def __init__(self, batch_interval: float = 0.35,
                     playback_interval: float = 0.1, **_kw: Any) -> None:
            self.batch_interval = max(0.0, float(batch_interval))
            self._last = 0.0
            self._lock: asyncio.Lock | None = None
            self._lock_loop: Any = None

        async def acquire(self, priority: int = PRIORITY_BATCH) -> None:
            loop = asyncio.get_running_loop()
            if self._lock is None or self._lock_loop is not loop:
                self._lock = asyncio.Lock()
                self._lock_loop = loop
            await self._lock.acquire()
            wait = self._last + self.batch_interval - time.monotonic()
            if wait > 0:
                await asyncio.sleep(wait)
            self._last = time.monotonic()

        async def release(self) -> None:
            if self._lock is not None and self._lock.locked():
                self._lock.release()

        async def run(self, coro_factory, priority: int = PRIORITY_BATCH):
            await self.acquire(priority)
            try:
                return await coro_factory()
            finally:
                await self.release()

    @dataclass
    class FileEntry:  # type: ignore[no-redef]
        id: str
        name: str
        size: int = 0
        is_dir: bool = False
        parent_id: str = ""
        modified: float = 0.0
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
            self._lock_loop: Any = None

        async def acquire(self) -> None:
            if self.min_interval <= 0:
                return
            loop = asyncio.get_running_loop()
            if self._lock is None or self._lock_loop is not loop:
                self._lock = asyncio.Lock()
                self._lock_loop = loop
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


PROVIDER = "guangya"
ACCOUNT_HOST = "https://account.guangyapan.com"
API_HOST = "https://api.guangyapan.com"
CLIENT_ID = "aMe-8VSlkrbQXpUR"
_DEVICE_CODE_GRANT = "urn:ietf:params:oauth:grant-type:device_code"
_OK_CODES = {0, 147, 156, 200}
_CHROME_UA = (
    "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/147.0.0.0 Safari/537.36"
)
_CLOUD_STATUS_TEXT = {0: "等待中", 1: "下载中", 2: "已完成", 3: "失败", 4: "暂停", 5: "已删除"}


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


def _as_int(value: Any, default: int = 0) -> int:
    try:
        return int(float(value))
    except (TypeError, ValueError):
        return default


def _truthy(value: Any) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return value != 0
    return str(value or "").strip().lower() in ("1", "true", "yes", "y")


def _biz_message(body: Any) -> str:
    if isinstance(body, dict):
        msg = _first(body, "msg", "message", "errorMessage", "error_message", "detail", "error_description", default="")
        if msg:
            return str(msg)
        data = body.get("data")
        if isinstance(data, dict):
            return str(_first(data, "msg", "message", "errorMessage", "error_message", "detail", default="") or "")
    return ""


def _biz_ok(body: Any) -> bool:
    if not isinstance(body, dict):
        return False
    msg = str(body.get("msg") or "")
    if msg == "success":
        return True
    code = body.get("code")
    if code is None:
        return bool(body.get("data")) and not _biz_message(body)
    return _as_int(code, -999) in _OK_CODES


def _extract_list(body: Any) -> list[dict]:
    data = body.get("data") if isinstance(body, dict) else None
    if isinstance(data, list):
        return [x for x in data if isinstance(x, dict)]
    if isinstance(data, dict):
        for key in ("list", "items", "records", "rows", "fileList", "files"):
            val = data.get(key)
            if isinstance(val, list):
                return [x for x in val if isinstance(x, dict)]
    if isinstance(body, dict):
        for key in ("list", "items", "records", "rows", "fileList", "files"):
            val = body.get(key)
            if isinstance(val, list):
                return [x for x in val if isinstance(x, dict)]
    return []


def _entry_from_share(raw: dict, parent_id: str = "") -> FileEntry:
    fid = str(_first(raw, "fid", "fileId", "id", "resId", default="") or "")
    name = str(_first(raw, "file_name", "fileName", "name", "title", default="") or "")
    # resType: 1=文件 2=文件夹；fileType 是文件类别（2=视频），不能判目录
    # （2026-12-10 实测 mkv 条目 resType=1/fileType=2，曾被误判为目录）。
    is_dir = (_truthy(_first(raw, "dir", "isDir", "isFolder", "folder", default=False))
              or _as_int(raw.get("resType"), 0) == 2)
    size = _as_int(_first(raw, "fileSize", "size", "file_size", default=0), 0)
    return FileEntry(id=fid, name=name, size=size, is_dir=is_dir, parent_id=parent_id, raw=raw)


def _parse_modified(raw: dict) -> float:
    """从条目原始字段提取修改时间（秒级 epoch；毫秒自动折算；无则 0）。"""
    value = _first(raw, "updateTime", "modifyTime", "lastModifyTime",
                   "modifiedTime", "mtime", "update_time", default=None)
    if value is None:
        return 0.0
    try:
        number = float(value)
    except (TypeError, ValueError):
        return 0.0
    if number > 1e12:  # 毫秒
        number /= 1000.0
    return number if number > 0 else 0.0


def _entry_from_own(raw: dict, parent_id: str = "") -> FileEntry:
    fid = str(_first(raw, "fileId", "fid", "id", "resId", default="") or "")
    name = str(_first(raw, "fileName", "file_name", "name", "title", default="") or "")
    # resType: 1=文件 2=文件夹；fileType 是文件类别（2=视频），不能判目录。
    is_dir = _as_int(raw.get("resType"), 0) == 2
    size = _as_int(_first(raw, "fileSize", "size", "file_size", default=0), 0)
    return FileEntry(id=fid, name=name, size=size, is_dir=is_dir,
                     parent_id=str(_first(raw, "parentId", default=parent_id) or parent_id),
                     modified=_parse_modified(raw), raw=raw)


def parse_guangya_link(link: Any) -> tuple[str, str]:
    """从 ShareLink/str 解析 (shareId, code)。shareId 大小写敏感，不做整体小写。"""
    if link is not None and not isinstance(link, str):
        key = str(_first_obj(link, "key", "share_id", "shareId", "id") or "")
        code = str(_first_obj(link, "code", "password", "extract_code", "pwd") or "")
        url = str(_first_obj(link, "url", "link", "raw") or "")
        if key:
            return key, code
        if url:
            return parse_guangya_link(url)
        raise _err("invalid", "无法从链接对象解析光鸭 shareId")
    text = str(link or "").strip()
    if not text:
        raise _err("invalid", "光鸭链接为空")
    if parse_share_links is not None:
        try:
            links = parse_share_links(text)
            for item in links:
                if getattr(item, "pan", "") == "guangya" and getattr(item, "key", ""):
                    return str(item.key), str(getattr(item, "code", "") or "")
        except Exception:
            pass
    share_id = ""
    code = ""
    match = re.search(r"guangyapan\.com/s/([A-Za-z0-9][A-Za-z0-9_-]*)", text)
    if match:
        share_id = match.group(1)
    else:
        match = re.search(r"/(?:s|share|link|download)/([A-Za-z0-9][A-Za-z0-9_-]*)", text)
        if match:
            share_id = match.group(1)
    try:
        query = urlsplit(text if "://" in text else f"https://{text}").query
        for name, value in parse_qsl(query, keep_blank_values=True):
            lname = name.lower()
            if lname in ("shareid", "share_id", "id", "sid") and value and not share_id:
                share_id = value
            if lname in ("pwd", "code", "passcode", "accesscode", "access_code") and value:
                code = value
    except ValueError:
        pass
    if not code:
        match = re.search(r"(?:提取码|访问码|密码)\s*[:：]\s*([A-Za-z0-9]{4,8})", text)
        if match:
            code = match.group(1)
    if not share_id:
        # 裸 shareId 形态
        if re.fullmatch(r"[A-Za-z0-9][A-Za-z0-9_-]{5,}", text):
            share_id = text
        else:
            raise _err("invalid", "无法解析光鸭分享链接")
    return share_id, code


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


class GuangyaClient:
    """光鸭云盘客户端（异步）。"""

    def __init__(self, settings: Any, client: httpx.AsyncClient | None = None,
                 transport: httpx.AsyncBaseTransport | None = None, timeout: float = 15.0) -> None:
        self.settings = settings
        self._own_client = client is None
        self.client = client or httpx.AsyncClient(timeout=httpx.Timeout(timeout), transport=transport,
                                                  follow_redirects=True, trust_env=False)
        # 锁按事件循环惰性创建：同一客户端会被主应用循环（播放/归档）
        # 与 Tesee 专属线程循环（转存/订阅）共用，asyncio.Lock 跨循环
        # 竞争会抛 "bound to a different event loop"。
        self._locks: dict[str, tuple[Any, asyncio.Lock]] = {}
        # 请求门：串行 + 双通道优先级。播放直链解析插队于扫描列举
        # 之前；批处理防饿死与总量封顶见 PrioritySerialGate。
        self._gate = PrioritySerialGate(
            batch_interval=_sget_float(settings, "guangya_min_interval_sec", 0.35),
            playback_interval=_sget_float(
                settings, "guangya_playback_min_interval_sec", 0.1),
        )
        self._limiter = RateLimiter(_sget_float(settings, "guangya_min_interval_sec", 0.35))
        # access_token 内存缓存：避免每次请求都读设置（解密）；
        # 最长缓存 60 秒，外部改写令牌后至多 60 秒内生效，
        # 401 时刷新路径会强制重读。
        self._token_cache: tuple[str, float] = ("", 0.0)
        self._qr_sessions: dict[str, dict] = {}
        self._sms_sessions: dict[str, dict] = {}
        self._device_id = ""
        self._smid = ""

    def _loop_lock(self, name: str) -> asyncio.Lock:
        loop = asyncio.get_running_loop()
        current = self._locks.get(name)
        if current is None or current[0] is not loop:
            lock = asyncio.Lock()
            self._locks[name] = (loop, lock)
            return lock
        return current[1]

    @property
    def _serial_lock(self) -> asyncio.Lock:  # type: ignore[override]
        return self._loop_lock("serial")

    @property
    def _refresh_lock(self) -> asyncio.Lock:  # type: ignore[override]
        return self._loop_lock("refresh")

    async def aclose(self) -> None:
        if self._own_client:
            await self.client.aclose()

    async def __aenter__(self) -> "GuangyaClient":
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    # -- 设备标识 ---------------------------------------------------------
    def device_id(self) -> str:
        if self._device_id:
            return self._device_id
        device_id = _sget(self.settings, "guangya_device_id", "")
        if not device_id:
            device_id = uuid.uuid4().hex
            _sset(self.settings, "guangya_device_id", device_id)
        self._device_id = device_id
        return device_id

    def _smid_value(self) -> str:
        if self._smid:
            return self._smid
        smid = _sget(self.settings, "guangya_smid", "")
        if not smid:
            fingerprint = "|".join([
                platform.system() or "Linux",
                platform.release() or "0",
                platform.machine() or "x86_64",
                platform.python_version(),
                str(uuid.getnode()),
            ])
            smid = base64.b64encode(fingerprint.encode("utf-8")).decode("ascii")
            _sset(self.settings, "guangya_smid", smid)
        self._smid = smid
        return smid

    def _account_headers(self, sdk_version: str = "9.1.3") -> dict[str, str]:
        device_id = self.device_id()
        return {
            "accept": "*/*",
            "content-type": "application/json",
            "origin": "https://www.guangyapan.com",
            "referer": "https://www.guangyapan.com/",
            "user-agent": _CHROME_UA,
            "x-client-id": CLIENT_ID,
            "x-client-version": "0.0.1",
            "x-device-id": device_id,
            "x-device-model": "chrome%2F147.0.0.0",
            "x-device-name": "PC-Chrome",
            "x-net-work-type": "NONE",
            "x-os-version": "MacIntel",
            "x-platform-version": "1",
            "x-protocol-version": "301",
            "x-provider-name": "NONE",
            "x-sdk-version": sdk_version,
            "x-device-sign": f"wdi10.{device_id}{'x' * 32}",
        }

    def _file_headers(self, auth: bool = True, anonymous: bool = False) -> dict[str, str]:
        did = uuid.uuid4().hex if anonymous else self.device_id()
        traceparent = f"00-{uuid.uuid4().hex}-{uuid.uuid4().hex[:16]}-01"
        headers = {
            "accept": "application/json, text/plain, */*",
            "accept-language": "zh-CN,zh;q=0.8",
            "content-type": "application/json",
            "origin": "https://www.guangyapan.com",
            "referer": "https://www.guangyapan.com/",
            "user-agent": _CHROME_UA,
            "did": did,
            "dt": "4",
            "traceparent": traceparent,
            "smid": self._smid_value(),
        }
        if auth and not anonymous:
            token = self._access_token_cached()
            if token:
                headers["authorization"] = f"Bearer {token}"
        return headers

    # -- 令牌存取 ---------------------------------------------------------
    def _access_token_cached(self) -> str:
        """内存缓存的 access_token（60 秒）；过期或为空时重读设置。"""
        token, until = self._token_cache
        if token and time.monotonic() < until:
            return token
        token = self._access_token()
        self._token_cache = (token, time.monotonic() + 60.0)
        return token

    def _access_token(self) -> str:
        return (_sget(self.settings, "guangya_access_token", "", secret=True)
                or _sget(self.settings, "guangya_token", "", secret=True))

    def _refresh_token_value(self) -> str:
        return (_sget(self.settings, "guangya_refresh_token", "", secret=True)
                or _sget(self.settings, "guanyga_refresh_token", "", secret=True))

    def _persist_tokens(self, access_token: str, refresh_token: str = "", expires_in: Any = None) -> None:
        if access_token:
            _sset(self.settings, "guangya_access_token", access_token, secret=True)
            _sset(self.settings, "guangya_token", access_token, secret=True)
        if refresh_token:
            _sset(self.settings, "guangya_refresh_token", refresh_token, secret=True)
        ttl = _as_int(expires_in, 7200) or 7200
        _sset(self.settings, "guangya_token_expires_at", str(int(time.time() + ttl)))
        self._token_cache = (access_token, time.monotonic() + 60.0)

    def _token_expires_at(self) -> float:
        # JWT exp 优先（设置页粘贴的 token 没有本地过期记录，以 JWT 为准）
        token = self._access_token()
        parts = token.split(".")
        if len(parts) == 3:
            try:
                payload = parts[1] + "=" * (-len(parts[1]) % 4)
                data = json.loads(base64.urlsafe_b64decode(payload.encode("ascii")))
                exp = float(data.get("exp") or 0)
                if exp:
                    return exp
            except Exception:
                pass
        return _sget_float(self.settings, "guangya_token_expires_at", 0.0)

    # -- HTTP 基础 --------------------------------------------------------
    async def _raw_request(self, method: str, url: str, *, json_body: dict | None = None,
                           headers: dict | None = None,
                           priority: int = PRIORITY_BATCH) -> httpx.Response:
        """经优先级门串行执行；仅 ConnectError 退避重试（0.5/1/2 秒，共 4 次）。

        播放路径（direct_url 等）传 PRIORITY_PLAYBACK 插队于扫描
        列举之前；重试退避在门内等待（与旧串行锁语义一致）。
        """
        await self._gate.acquire(priority)
        try:
            last_exc: Exception | None = None
            for attempt in range(4):
                try:
                    return await self.client.request(method, url, json=json_body, headers=headers)
                except httpx.ConnectError as exc:
                    last_exc = exc
                    if attempt < 3:
                        await asyncio.sleep(0.5 * (2 ** attempt))
                except httpx.TimeoutException:
                    raise _err("network", "光鸭请求超时")
                except httpx.HTTPError:
                    raise _err("network", "光鸭网络请求失败")
            raise _err("network", "光鸭连接失败（已重试）") from last_exc
        finally:
            await self._gate.release()

    @staticmethod
    def _retry_after(response: httpx.Response) -> str:
        value = response.headers.get("Retry-After") or response.headers.get("retry-after") or ""
        return f"，Retry-After: {value} 秒" if value else ""

    async def _api_post(self, path: str, body: dict, *, auth: bool = True, anonymous: bool = False,
                        allow_codes: set[int] | None = None, retry_auth: bool = True,
                        priority: int = PRIORITY_BATCH) -> dict:
        url = f"{API_HOST}{path}"
        response = await self._raw_request("POST", url, json_body=body,
                                           headers=self._file_headers(auth=auth, anonymous=anonymous),
                                           priority=priority)
        if response.status_code == 429:
            raise _err("throttle", f"光鸭请求过于频繁（429）{self._retry_after(response)}",
                       status_code=429)
        if response.status_code in (401, 403) and auth and not anonymous and retry_auth:
            await self.refresh_token(priority)
            return await self._api_post(path, body, auth=auth, anonymous=anonymous,
                                        allow_codes=allow_codes, retry_auth=False,
                                        priority=priority)
        if response.status_code >= 500:
            raise _err("network", f"光鸭服务异常（HTTP {response.status_code}）",
                       status_code=response.status_code)
        try:
            payload = response.json()
        except ValueError:
            raise _err("invalid", "光鸭返回了非 JSON 响应", status_code=response.status_code)
        if not isinstance(payload, dict):
            payload = {"data": payload}
        code = payload.get("code")
        code_int = _as_int(code, -999) if code is not None else None
        if allow_codes and code_int in allow_codes:
            return payload
        if response.status_code in (401, 403):
            raise _err("auth", "光鸭登录已失效，请重新扫码登录", status_code=response.status_code)
        if not _biz_ok(payload):
            message = _biz_message(payload) or f"HTTP {response.status_code}"
            if any(h in message for h in ("登录", "令牌", "token", "未授权", "unauthorized")):
                raise _err("auth", "光鸭登录已失效，请重新扫码登录",
                           status_code=response.status_code, provider_code=code)
            raise _err("invalid", f"光鸭接口错误：{message}",
                       status_code=response.status_code, provider_code=code)
        return payload

    async def _account_post(self, path: str, body: dict, sdk_version: str = "9.1.3",
                            extra_headers: dict | None = None,
                            priority: int = PRIORITY_BATCH) -> tuple[int, dict]:
        headers = self._account_headers(sdk_version)
        if extra_headers:
            headers.update(extra_headers)
        response = await self._raw_request("POST", f"{ACCOUNT_HOST}{path}", json_body=body,
                                           headers=headers, priority=priority)
        if response.status_code == 429:
            raise _err("throttle", f"光鸭账号接口限流（429）{self._retry_after(response)}",
                       status_code=429)
        try:
            payload = response.json()
        except ValueError:
            payload = {}
        if not isinstance(payload, dict):
            payload = {"data": payload}
        return response.status_code, payload

    # -- 扫码登录 ---------------------------------------------------------
    async def start_qr_login(self) -> QRSession:
        status_code, payload = await self._account_post(
            "/v1/auth/device/code", {"scope": "", "client_id": CLIENT_ID, "project_id": ""})
        device_code = str(payload.get("device_code") or "")
        qr_content = str(payload.get("verification_uri_complete") or payload.get("verification_uri")
                         or payload.get("verification_url") or "")
        if status_code != 200 or not device_code or not qr_content:
            raise _err("network", "光鸭二维码获取失败，请稍后重试", status_code=status_code)
        interval = _as_int(payload.get("interval"), 3) or 3
        expires_in = _as_int(payload.get("expires_in"), 120) or 120
        session_id = uuid.uuid4().hex
        expires_at = time.time() + expires_in
        self._qr_sessions[session_id] = {
            "device_code": device_code,
            "interval": interval,
            "expires_at": expires_at,
            "qr_content": qr_content,
            "user_code": str(payload.get("user_code") or ""),
        }
        return QRSession(session_id=session_id, qr_content=qr_content, status="waiting",
                         message="请使用光鸭 App 扫码授权", expires_at=expires_at,
                         extra={"interval": interval, "user_code": str(payload.get("user_code") or "")})

    async def poll_qr_login(self, session_id: str) -> QRSession:
        session = self._qr_sessions.get(str(session_id))
        if session is None:
            return QRSession(session_id=str(session_id), qr_content="", status="expired",
                             message="二维码会话不存在或已过期，请重新获取")
        qr_content = session["qr_content"]
        expires_at = float(session["expires_at"])
        if time.time() > expires_at:
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content=qr_content, status="expired",
                             message="二维码已过期，请重新获取", expires_at=expires_at)
        status_code, payload = await self._account_post(
            "/v1/auth/token",
            {"grant_type": _DEVICE_CODE_GRANT, "device_code": session["device_code"],
             "client_id": CLIENT_ID})
        access_token = str(payload.get("access_token") or "")
        if status_code == 200 and access_token:
            self._persist_tokens(access_token, str(payload.get("refresh_token") or ""),
                                 payload.get("expires_in"))
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content=qr_content, status="authorized",
                             message="光鸭登录成功", expires_at=expires_at,
                             extra={"authorized": True})
        error = str(payload.get("error") or "")
        if error in ("expired_token", "access_denied", "invalid_grant"):
            self._qr_sessions.pop(str(session_id), None)
            return QRSession(session_id=str(session_id), qr_content=qr_content, status="expired",
                             message="二维码已过期或授权被拒绝，请重新获取", expires_at=expires_at)
        # authorization_pending / slow_down / 其他非 200：继续等待
        return QRSession(session_id=str(session_id), qr_content=qr_content, status="waiting",
                         message="等待扫码授权", expires_at=expires_at,
                         extra={"interval": session["interval"]})

    # -- 短信验证码登录（扫码不可用时的备选） -------------------------------
    @staticmethod
    def _normalize_phone(phone: str) -> str:
        digits = "".join(ch for ch in str(phone or "") if ch.isdigit())
        if digits.startswith("86") and len(digits) == 13:
            digits = digits[2:]
        if len(digits) != 11 or not digits.startswith("1"):
            raise _err("invalid", "手机号格式不正确，请填写 11 位大陆手机号")
        return f"+86 {digits}"

    async def _shield_init(self, phone: str) -> str:
        status_code, payload = await self._account_post("/v1/shield/captcha/init", {
            "client_id": CLIENT_ID,
            "action": "POST:/v1/auth/verification",
            "device_id": self.device_id(),
            "captcha_token": "",
            "meta": {"phone_number": phone, "username": phone, "VERIFICATION_PHONE": phone},
        })
        token = str(payload.get("captcha_token") or "")
        if status_code != 200 or not token:
            raise _err("network", "光鸭短信盾初始化失败，请稍后重试", status_code=status_code)
        return token

    async def send_sms_code(self, phone: str) -> dict:
        phone = self._normalize_phone(phone)
        captcha_token = await self._shield_init(phone)
        for attempt in range(2):
            status_code, payload = await self._account_post(
                "/v1/auth/verification",
                {"phone_number": phone, "target": "ANY", "client_id": CLIENT_ID},
                extra_headers={"X-Captcha-Token": captcha_token})
            if status_code == 200 and payload.get("verification_id"):
                break
            err_text = json.dumps(payload, ensure_ascii=False)
            if attempt == 0 and ("captcha" in err_text.lower()):
                captcha_token = await self._shield_init(phone)
                continue
            message = str(payload.get("error_description") or payload.get("message")
                          or payload.get("error") or "")
            if status_code == 429 or "频繁" in message or "too" in message.lower():
                raise _err("throttle", "短信发送太频繁，请等几分钟再试", status_code=status_code)
            raise _err("invalid", f"短信发送失败：{message or 'HTTP ' + str(status_code)}",
                       status_code=status_code)
        session_id = uuid.uuid4().hex
        expires_in = _as_int(payload.get("expires_in"), 300) or 300
        self._sms_sessions[session_id] = {
            "verification_id": str(payload["verification_id"]),
            "phone": phone,
            "captcha_token": captcha_token,
            "expires_at": time.time() + expires_in,
        }
        return {"session_id": session_id, "expires_in": expires_in,
                "message": "验证码已发送，请查收短信"}

    async def login_sms(self, session_id: str, code: str) -> dict:
        session = self._sms_sessions.get(str(session_id))
        if session is None or time.time() > float(session["expires_at"]):
            self._sms_sessions.pop(str(session_id), None)
            raise _err("invalid", "验证码会话已过期，请重新发送验证码")
        code = "".join(ch for ch in str(code or "") if ch.isdigit())
        if not code:
            raise _err("invalid", "请填写短信验证码")
        headers = {"X-Captcha-Token": session["captcha_token"]}
        status_code, payload = await self._account_post(
            "/v1/auth/verification/verify",
            {"verification_id": session["verification_id"], "verification_code": code,
             "client_id": CLIENT_ID},
            extra_headers=headers)
        verification_token = str(payload.get("verification_token") or "")
        if status_code != 200 or not verification_token:
            message = str(payload.get("error_description") or payload.get("message")
                          or payload.get("error") or "")
            raise _err("invalid", f"验证码校验失败：{message or '验证码错误或已过期'}",
                       status_code=status_code)
        status_code, payload = await self._account_post(
            "/v1/auth/signin",
            {"verification_code": code, "verification_token": verification_token,
             "username": session["phone"], "client_id": CLIENT_ID},
            extra_headers=headers)
        access_token = str(payload.get("access_token") or "")
        if status_code != 200 or not access_token:
            message = str(payload.get("error_description") or payload.get("message")
                          or payload.get("error") or "")
            raise _err("auth", f"光鸭短信登录失败：{message or 'HTTP ' + str(status_code)}",
                       status_code=status_code)
        self._persist_tokens(access_token, str(payload.get("refresh_token") or ""),
                             payload.get("expires_in"))
        self._sms_sessions.pop(str(session_id), None)
        return {"ok": True, "message": "光鸭短信登录成功"}

    async def refresh_token(self, priority: int = PRIORITY_BATCH) -> str:
        """单飞刷新 access_token；轮换的 refresh_token 非空时覆盖保存。"""
        async with self._refresh_lock:
            refresh = self._refresh_token_value()
            if not refresh:
                raise _err("auth", "光鸭未登录，请扫码登录")
            status_code, payload = await self._account_post(
                "/v1/auth/token",
                {"client_id": CLIENT_ID, "grant_type": "refresh_token", "refresh_token": refresh},
                sdk_version="9.0.2", priority=priority)
            access_token = str(payload.get("access_token") or "")
            if status_code == 200 and access_token:
                rotated = str(payload.get("refresh_token") or "")
                self._persist_tokens(access_token, rotated, payload.get("expires_in"))
                return access_token
            error = str(payload.get("error") or "")
            if error == "invalid_grant" or status_code in (400, 401):
                raise _err("auth", "光鸭登录已失效，请重新扫码登录", status_code=status_code)
            raise _err("network", "光鸭令牌刷新失败，请稍后重试", status_code=status_code)

    async def ensure_token(self, priority: int = PRIORITY_BATCH) -> str:
        """确保 access_token 可用：过期前 5 分钟主动刷新。

        令牌有效时走内存缓存快路径（60 秒内不重读设置）；刷新
        失败的 401 由 _api_post 的 retry_auth 兜底强制刷新。
        """
        access = self._access_token_cached()
        if access:
            expires_at = self._token_expires_at()
            if not expires_at or expires_at - time.time() > 300:
                return access
            return await self.refresh_token(priority)
        if not self._refresh_token_value():
            raise _err("not_configured", "光鸭尚未登录，请先扫码登录")
        return await self.refresh_token(priority)

    # -- 分享（匿名） -------------------------------------------------------
    async def _share_summary(self, share_id: str) -> bool:
        try:
            await self._api_post("/nd.bizuserres.s/v1/get_share_summary", {"shareId": share_id},
                                 auth=False, anonymous=True)
            return True
        except ClientError:
            return False

    async def _share_access_token(self, share_id: str, code: str) -> str:
        payload = await self._api_post("/nd.bizuserres.s/v1/get_share_access_token",
                                       {"shareId": share_id, "code": code or ""},
                                       auth=False, anonymous=True)
        data = payload.get("data")
        if isinstance(data, str) and data:
            return data
        token = _first(data, "access_token", "accessToken", "token", default="") if isinstance(data, dict) else ""
        if not token:
            token = _first(payload, "access_token", "accessToken", "token", default="") or ""
        return str(token or "")

    async def validate_share(self, link: Any) -> dict:
        """匿名校验分享链接：返回 {ok, needs_code, message}。"""
        try:
            share_id, code = parse_guangya_link(link)
        except ClientError as exc:
            return {"ok": False, "needs_code": False, "message": exc.message}
        exists = await self._share_summary(share_id)
        if not exists and "_" in share_id:
            exists = await self._share_summary(share_id.split("_", 1)[0])
        if not exists:
            return {"ok": False, "needs_code": False, "message": "分享不存在或已失效"}
        try:
            token = await self._share_access_token(share_id, code)
        except ClientError as exc:
            if exc.kind in ("network", "throttle"):
                return {"ok": False, "needs_code": False, "message": f"暂时无法确认链接状态：{exc.message}"}
            token = ""
        if token:
            return {"ok": True, "needs_code": False, "message": "链接有效"}
        if code:
            return {"ok": False, "needs_code": False, "message": "提取码错误"}
        return {"ok": False, "needs_code": True, "message": "该分享需要提取码"}

    async def list_share_files(self, access_token: str, parent_id: str = "") -> list[FileEntry]:
        """列分享内文件（字段多键容错提取），分页聚合。"""
        entries: list[FileEntry] = []
        page = 1
        page_size = 50
        while True:
            payload = await self._api_post(
                "/nd.bizuserres.s/v1/get_share_page_files_list",
                {"accessToken": access_token, "parentId": parent_id or "", "page": page,
                 "pageSize": page_size, "orderBy": 0, "sortType": 0},
                auth=False, anonymous=True)
            items = _extract_list(payload)
            entries.extend(_entry_from_share(item, parent_id or "") for item in items)
            total = _as_int(_first(payload.get("data") or {}, "total", default=0), 0)
            if len(items) < page_size or (total and len(entries) >= total):
                break
            page += 1
            if page > 50:
                break
        return entries

    # -- 个人盘 -------------------------------------------------------------
    @staticmethod
    def _normalize_parent(parent_id: Any) -> str:
        text = str(parent_id or "")
        return "" if text in ("0", "/", "root") else text

    async def list_dir_page(
        self, parent_id: str = "", page: int = 0, page_size: int = 100,
        priority: int = PRIORITY_BATCH,
    ) -> tuple[list[FileEntry], int]:
        """列个人盘目录单页：返回 (条目, 总数)。供按名查找时早停分页。"""
        await self.ensure_token(priority)
        parent = self._normalize_parent(parent_id)
        payload = await self._api_post(
            "/userres/v1/file/get_file_list",
            {"parentId": parent, "page": int(page), "pageSize": int(page_size),
             "orderBy": 3, "sortType": 1, "clientId": CLIENT_ID},
            priority=priority)
        items = _extract_list(payload)
        entries = [_entry_from_own(item, parent) for item in items]
        total = _as_int(_first(payload.get("data") or {}, "total", default=0), 0)
        return entries, total

    async def list_dir(self, parent_id: str = "",
                       priority: int = PRIORITY_BATCH) -> list[FileEntry]:
        """列个人盘目录（page 从 0 起，聚合全部分页）。"""
        entries: list[FileEntry] = []
        page = 0
        page_size = 100
        while True:
            batch, total = await self.list_dir_page(
                parent_id, page, page_size, priority)
            entries.extend(batch)
            if len(batch) < page_size or (total and len(entries) >= total):
                break
            page += 1
            if page > 100:
                break
        return entries

    async def direct_url(self, file_id: str,
                         priority: int = PRIORITY_PLAYBACK) -> tuple[str, float | None]:
        """取文件下载直链（播放 302 用）：返回 (url, 建议缓存秒数)。

        ``POST /nd.bizuserres.s/v1/get_res_download_url``，直链在
        ``data.signedURL``（回退 ``data.downloadURL``），有效期
        ``data.urlDuration`` 秒，缓存取其减 300 秒安全余量。
        令牌经 ensure_token 统一刷新（与转存共用同一会话）。
        """
        await self.ensure_token(priority)
        payload = await self._api_post(
            "/nd.bizuserres.s/v1/get_res_download_url", {"fileId": str(file_id or "")},
            priority=priority)
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        url = str(_first(data, "signedURL", "downloadURL", "url", default="") or "")
        if not url.startswith(("http://", "https://")):
            raise _err("invalid", "光鸭直链响应缺少下载地址")
        duration = _as_int(_first(data, "urlDuration", "duration", default=0), 0)
        ttl = float(duration - 300) if duration > 300 else None
        return url, ttl

    async def ensure_dir(self, name: str, parent_id: str = "") -> FileEntry:
        """按名定位目录，不存在则创建（支持 a/b 嵌套路径；159 复用已有目录）。"""
        await self.ensure_token()
        segments = [seg for seg in str(name or "").split("/") if seg]
        if not segments:
            return FileEntry(id=self._normalize_parent(parent_id), name="", is_dir=True,
                             parent_id=self._normalize_parent(parent_id))
        current_id = self._normalize_parent(parent_id)
        current: FileEntry | None = None
        for segment in segments:
            found = None
            for entry in await self.list_dir(current_id):
                if entry.is_dir and entry.name == segment:
                    found = entry
                    break
            if found is not None:
                current = found
                current_id = found.id
                continue
            payload = await self._api_post(
                "/nd.bizuserres.s/v1/file/create_dir",
                {"parentId": current_id, "dirName": segment, "failIfNameExist": True},
                allow_codes={159})
            data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
            new_id = str(_first(data, "fileId", "fid", "id", default="") or "")
            if new_id:
                current = FileEntry(id=new_id, name=segment, is_dir=True, parent_id=current_id, raw=data)
                current_id = new_id
                continue
            # 兜底：回查目录按名匹配
            for entry in await self.list_dir(current_id):
                if entry.is_dir and entry.name == segment:
                    current = entry
                    current_id = entry.id
                    break
            if current is None or current.name != segment:
                raise _err("invalid", f"光鸭目录「{segment}」创建后未能确认")
        assert current is not None
        return current

    # -- 文件操作（移动/重命名/删除） --------------------------------------
    async def _wait_task_if_any(self, payload: dict, action: str) -> None:
        """响应带 taskId 时轮询到终态；失败/超时抛错（调用方再列表核实）。"""
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        task_id = str(_first(data, "taskId", "task_id", default="") or "")
        if not task_id:
            return
        outcome = await self._poll_task(task_id)
        if outcome != "done":
            raise _err("network", f"光鸭{action}任务未完成（{outcome}）")

    async def move_file(self, file_id: str, target_parent_id: str) -> None:
        """移动文件/目录到目标目录（``/file/move_file``，异步任务轮询）。

        接口族与 AList GuangYaPan 驱动一致（create_dir/delete_file/
        rename 同族）；部署后须经对照校验实测。业务错误由 _api_post
        分类抛出（auth/throttle/invalid/network），调用方应再列表核实
        落点，避免「接口报成功但未落盘」。
        """
        await self.ensure_token()
        # 目标目录字段名是 parentId（2026-12-10 实测：targetParentId 会被
        # 接口忽略、文件被移到根目录）
        payload = await self._api_post(
            "/nd.bizuserres.s/v1/file/move_file",
            {"fileIds": [str(file_id or "")],
             "parentId": self._normalize_parent(target_parent_id)})
        await self._wait_task_if_any(payload, "移动")

    async def rename_file(self, file_id: str, new_name: str) -> None:
        """重命名文件/目录（``/file/rename``）。"""
        name = str(new_name or "").strip()
        if not name:
            raise _err("invalid", "光鸭重命名目标名为空")
        await self.ensure_token()
        payload = await self._api_post(
            "/nd.bizuserres.s/v1/file/rename",
            {"fileId": str(file_id or ""), "newName": name})
        await self._wait_task_if_any(payload, "重命名")

    async def delete_file(self, file_id: str) -> None:
        """删除文件/目录（``/file/delete_file``，异步任务轮询）。"""
        await self.ensure_token()
        payload = await self._api_post(
            "/nd.bizuserres.s/v1/file/delete_file",
            {"fileIds": [str(file_id or "")]})
        await self._wait_task_if_any(payload, "删除")

    async def download_text(self, file_id: str,
                            max_bytes: int = 65536) -> str:
        """下载小文本文件内容（STRM 等）：取直链后 GET，截断到 max_bytes。"""
        url, _ttl = await self.direct_url(file_id, priority=PRIORITY_BATCH)
        response = await self._raw_request("GET", url)
        if response.status_code >= 400:
            raise _err("network",
                       f"光鸭文件下载失败（HTTP {response.status_code}）",
                       status_code=response.status_code)
        return response.content[:max_bytes].decode(
            "utf-8", errors="replace").strip()

    # -- 转存 -------------------------------------------------------------
    async def _poll_task(self, task_id: str, timeout_sec: float = 60.0) -> str:
        """轮询通用任务：返回 done/failed/timeout（3/4 继续轮询到超时再回查落盘）。"""
        interval = _sget_float(self.settings, "guangya_poll_interval_sec", 1.0)
        deadline = time.monotonic() + timeout_sec
        while True:
            payload = await self._api_post("/nd.bizuserres.s/v1/get_task_status", {"taskId": task_id})
            data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
            status = _as_int(_first(data, "status", default=_first(payload, "status", default=0)), 0)
            if status == 2:
                return "done"
            if status in (-1, 5):
                return "failed"
            if time.monotonic() >= deadline:
                return "timeout"
            await asyncio.sleep(max(0.0, interval))

    async def transfer_share(self, link: Any, target_dir: str = "来自：分享") -> TransferResult:
        """分享转存到目标目录（快照 -> 转存 -> diff 确认落盘，幂等）。"""
        share_id, code = parse_guangya_link(link)
        await self.ensure_token()
        target_text = str(target_dir or "来自：分享")
        if target_text.isdigit() and len(target_text) >= 10:
            target_id = target_text
        else:
            target_entry = await self.ensure_dir(target_text)
            target_id = target_entry.id
        snapshot = await self.list_dir(target_id)
        snapshot_ids = {entry.id for entry in snapshot}
        snapshot_names = {entry.name for entry in snapshot}
        access_token = await self._share_access_token(share_id, code)
        if not access_token:
            if code:
                raise _err("invalid", "光鸭分享提取码错误")
            raise _err("invalid", "该光鸭分享需要提取码")
        share_files = await self.list_share_files(access_token, "")
        file_ids = [entry.id for entry in share_files if entry.id]
        expected_names = [entry.name for entry in share_files if entry.name]
        if not file_ids:
            raise _err("invalid", "光鸭分享内没有可转存的文件")
        if expected_names and all(name in snapshot_names for name in expected_names):
            return TransferResult(ok=True, status="exists", detail="目标目录已有同名文件，跳过转存",
                                  target_dir=target_text, landed_names=list(expected_names))
        payload = await self._api_post(
            "/nd.bizuserres.s/v1/restore_share",
            {"accessToken": access_token, "fileIds": file_ids, "parentId": target_id})
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        task_id = str(_first(data, "taskId", "task_id", "id", default="") or "")
        task_state = "done"
        if task_id:
            timeout = _sget_float(self.settings, "guangya_task_timeout_sec", 60.0)
            task_state = await self._poll_task(task_id, timeout_sec=timeout)
            if task_state == "failed":
                raise _err("invalid", "光鸭转存任务失败")
        # diff 确认落盘：1 秒间隔重试 15 次
        diff_interval = _sget_float(self.settings, "guangya_diff_interval_sec", 1.0)
        diff_retries = int(_sget_float(self.settings, "guangya_diff_retries", 15))
        landed: list[str] = []
        for attempt in range(max(1, diff_retries)):
            current = await self.list_dir(target_id)
            new_entries = [entry for entry in current if entry.id not in snapshot_ids]
            new_names = {entry.name for entry in new_entries}
            landed = [name for name in expected_names if name in new_names]
            if expected_names and len(landed) == len(expected_names):
                return TransferResult(ok=True, status="ok", detail="转存成功",
                                      target_dir=target_text, landed_names=landed)
            if attempt < diff_retries - 1:
                await asyncio.sleep(max(0.0, diff_interval))
        if landed:
            return TransferResult(ok=False, status="failed",
                                  detail=f"部分文件已落盘（{len(landed)}/{len(expected_names)}）",
                                  error="转存未完全落盘", target_dir=target_text,
                                  landed_names=landed)
        if task_state == "timeout":
            raise _err("invalid", "光鸭转存任务超时且未确认落盘")
        raise _err("invalid", "光鸭转存后未在目标目录找到文件")

    # -- 云添加 -------------------------------------------------------------
    async def cloud_add(self, url: str, target_dir: str = "来自：云添加") -> dict:
        """云添加磁力/ed2k/http 直链，返回任务信息 dict。"""
        url = str(url or "").strip()
        if not url:
            raise _err("invalid", "云添加链接为空")
        await self.ensure_token()
        target_text = str(target_dir or "来自：云添加")
        if target_text.isdigit() and len(target_text) >= 10:
            target_id = target_text
        else:
            target_id = (await self.ensure_dir(target_text)).id
        task_url = url
        resolved_name = ""
        if url.lower().startswith(("http://", "https://")):
            payload = await self._api_post("/cloudcollection/v1/resolve_res", {"url": url})
            data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
            info = data.get("urlResInfo") if isinstance(data.get("urlResInfo"), dict) else {}
            task_url = str(_first(info, "url", default="") or _first(data, "url", default="") or url)
            resolved_name = str(_first(info, "fileName", "name", default="") or "")
        body: dict[str, Any] = {"url": task_url, "parentId": target_id}
        if resolved_name:
            body["newName"] = resolved_name
        payload = await self._api_post("/cloudcollection/v1/create_task", body)
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        task_id = str(_first(data, "taskId", "task_id", "id", default="") or "")
        return {"task_id": task_id, "status": "created", "status_text": "已创建",
                "target_dir": target_text, "url": url, "name": resolved_name}

    async def poll_cloud_task(self, task_id: str) -> dict:
        """查询云添加任务状态，返回归一 dict。"""
        await self.ensure_token()
        payload = await self._api_post("/cloudcollection/v1/list_task", {"taskIds": [str(task_id)]})
        items = _extract_list(payload)
        for item in items:
            item_id = str(_first(item, "taskId", "task_id", "id", default="") or "")
            if item_id == str(task_id) or len(items) == 1:
                status = _as_int(_first(item, "status", "state", default=0), 0)
                return {
                    "task_id": item_id or str(task_id),
                    "status": status,
                    "status_text": _CLOUD_STATUS_TEXT.get(status, f"状态 {status}"),
                    "done": status == 2,
                    "failed": status in (3, 5),
                    "file_id": str(_first(item, "fileId", "file_id", default="") or ""),
                    "name": str(_first(item, "fileName", "name", "newName", default="") or ""),
                    "raw": item,
                }
        raise _err("invalid", "未找到该云添加任务")

    # -- 状态 -------------------------------------------------------------
    async def status(self) -> AccountStatus:
        if not self._access_token() and not self._refresh_token_value():
            return AccountStatus(ok=False, configured=False, message="光鸭未登录", needs_login=True)
        try:
            await self.ensure_token()
            payload = await self._api_post("/assets/v1/get_assets", {})
            data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
            total = _as_int(data.get("totalSpaceSize"), 0)
            used = _as_int(data.get("usedSpaceSize"), 0)
            message = "光鸭已登录"
            if total:
                message += f"，已用 {used / 1024**3:.1f}GB / {total / 1024**3:.1f}GB"
            return AccountStatus(ok=True, configured=True, message=message)
        except ClientError as exc:
            if exc.kind in ("auth", "not_configured"):
                return AccountStatus(ok=False, configured=True, message=f"光鸭登录已失效：{exc.message}",
                                     needs_login=True)
            # get_assets 失败时回退文件列表探活
            try:
                await self._api_post("/userres/v1/file/get_file_list",
                                     {"parentId": "", "page": 0, "pageSize": 1, "orderBy": 3,
                                      "sortType": 1, "clientId": CLIENT_ID})
                return AccountStatus(ok=True, configured=True, message="光鸭已登录（容量接口暂不可用）")
            except ClientError as exc2:
                return AccountStatus(ok=False, configured=True, message=f"光鸭状态异常：{exc2.message}",
                                     needs_login=exc2.kind == "auth",
                                     needs_manual=exc2.kind == "manual")


GuangYaClient = GuangyaClient
