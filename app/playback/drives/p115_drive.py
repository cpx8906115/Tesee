"""115 网盘客户端（cookie 家族）：登录检测、目录列表、路径解析、直链下载。

协议依据（只读源码事实，见 DESIGN.md「协议确立依据」）：
- 会话 cookie：``UID; CID; SEID; KID``（webapi.115.com 全部请求携带）。
- 列目录：``GET https://webapi.115.com/files``（aid=1, cid, show_dir=1,
  offset/limit 分页）；文件条目字段 ``fid/n/s/pc(pickcode)/sha1``，
  目录条目 ``cid/n``、``fc=0``。
- 登录检测：``GET https://my.115.com/?ct=ajax&ac=get_user_aq`` 返回 uid；
  errno 99 = 登录过期。
- 直链：``GET https://webapi.115.com/files/download?pickcode=<pc>``，
  响应 ``data.url.url`` 为下载直链（兼容多种响应形态解析）。
  115 直链绑定取链请求的 UA（且可能绑 IP），取链 UA 必须与播放客户端
  实际请求的 UA 一致，策略见 DESIGN。

纪律：cookie 只经 SettingsStore 加密存取，永不打印；请求串行限速 ≥300ms。
同步 httpx 客户端在线程中执行（asyncio.to_thread），串行由 SerialThrottle 保证。
"""

from __future__ import annotations

import asyncio
import json
import time
from typing import Any
from urllib.parse import parse_qs, urlsplit

import httpx

from .base import (
    PRIORITY_BATCH,
    PRIORITY_PLAYBACK,
    DirectUrl,
    DriveEntry,
    DriveError,
    FileRef,
    SerialThrottle,
    call_with_priority,
    split_cloud_path,
)
from .m115cipher import m115_decrypt, m115_encrypt

BROWSER_UA = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
)

_FILES_URL = "https://webapi.115.com/files"
_DOWNLOAD_URL = "https://webapi.115.com/files/download"
_DOWNURL_URL = "https://proapi.115.com/app/chrome/downurl"
_USER_AQ_URL = "https://my.115.com/?ct=ajax&ac=get_user_aq"


def _errno_of(payload: Any) -> int | None:
    if not isinstance(payload, dict):
        return None
    for key in ("errno", "errNo", "code"):
        value = payload.get(key)
        if value is None:
            continue
        try:
            return int(value)
        except (TypeError, ValueError):
            continue
    return None


def _msg_of(payload: Any) -> str:
    if not isinstance(payload, dict):
        return ""
    for key in ("error", "msg", "message"):
        value = payload.get(key)
        if value:
            return str(value)
    return ""


def extract_download_url(payload: Any) -> str:
    """从 files/download 响应里提取直链（兼容已知形态）。"""
    if not isinstance(payload, dict):
        return ""
    candidates: list[Any] = [payload.get("file_url")]
    data = payload.get("data")
    if isinstance(data, dict):
        url_field = data.get("url")
        if isinstance(url_field, dict):
            candidates.append(url_field.get("url"))
        candidates.extend([url_field, data.get("download_url"), data.get("down_url")])
    candidates.append(payload.get("url"))
    for cand in candidates:
        if isinstance(cand, str) and cand.startswith(("http://", "https://")):
            return cand
    return ""


def ttl_from_url(url: str, now_ts: float | None = None) -> float | None:
    """直链 ``t`` 参数为过期时间戳：缓存秒数取 t-300-now（留 5 分钟余量）。"""
    try:
        query = parse_qs(urlsplit(url).query)
        raw = (query.get("t") or [""])[0]
        expire_ts = float(raw)
    except (TypeError, ValueError):
        return None
    ttl = expire_ts - 300 - (now_ts if now_ts is not None else time.time())
    return ttl if ttl > 0 else None


class P115Drive:
    """115 直链客户端。``transport`` 供测试注入 mock。"""

    name = "115"

    #: 目录列表缓存 TTL（秒）：路径解析的逐段列目录先查内存。
    DIR_CACHE_TTL = 600.0
    #: 路径 -> FileRef 缓存 TTL（秒）：重复播放同集免逐段解析。
    REF_CACHE_TTL = 1800.0
    #: 登录校验结果缓存 TTL（秒）：有效期内 check_login 不发请求。
    LOGIN_CACHE_TTL = 300.0

    def __init__(self, settings: Any, transport: httpx.BaseTransport | None = None,
                 timeout: float = 20.0) -> None:
        self.settings = settings
        self._transport = transport
        self._timeout = timeout
        self._client: httpx.Client | None = None
        interval = 0.35
        playback_interval = 0.15
        try:
            interval = max(0.3, float(settings.get("drive_min_interval_sec", "0.35")))
        except Exception:
            pass
        try:
            playback_interval = max(
                0.05, float(settings.get("drive_playback_min_interval_sec", "0.15")))
        except Exception:
            pass
        self._throttle = SerialThrottle(interval, playback_interval)
        self._dir_cache: dict[str, tuple[float, list[DriveEntry]]] = {}
        self._entry_cache: dict[tuple[str, str], tuple[float, DriveEntry]] = {}
        self._ref_cache: dict[str, tuple[float, FileRef]] = {}
        self._login_ok_until = 0.0
        self._login_uid = ""

    # -- 基础 ----------------------------------------------------------
    def _cookie(self) -> str:
        try:
            return str(self.settings.get_secret("p115_cookie", "") or "").strip()
        except Exception:
            return ""

    def configured(self) -> bool:
        return bool(self._cookie())

    def _headers(self, ua: str = "") -> dict[str, str]:
        return {
            "Cookie": self._cookie(),
            "User-Agent": ua or BROWSER_UA,
            "Referer": "https://115.com/",
            "Accept": "application/json, text/plain, */*",
        }

    def _sync_client(self) -> httpx.Client:
        """复用的同步会话对象（连接池跨请求复用；httpx.Client 线程安全，
        且本驱动的请求经 SerialThrottle 串行化）。"""
        if self._client is None or self._client.is_closed:
            self._client = httpx.Client(
                timeout=self._timeout, transport=self._transport,
                follow_redirects=False, trust_env=False)
        return self._client

    def close(self) -> None:
        if self._client is not None:
            try:
                self._client.close()
            except Exception:
                pass
            self._client = None

    def _request_json_sync(self, method: str, url: str, ua: str = "",
                           params: dict | None = None,
                           form: dict | None = None) -> dict:
        if not self.configured():
            raise DriveError("115 尚未配置 cookie，请在账号页填写", kind="auth")
        try:
            resp = self._sync_client().request(
                method, url, headers=self._headers(ua), params=params, data=form)
        except httpx.HTTPError as exc:
            raise DriveError("115 网络请求失败", kind="network") from exc
        if resp.status_code == 429:
            raise DriveError("115 请求过于频繁", kind="throttle")
        try:
            payload = resp.json()
        except Exception:
            raise DriveError(f"115 响应非 JSON（HTTP {resp.status_code}）", kind="network")
        if not isinstance(payload, dict):
            raise DriveError("115 响应格式异常", kind="network")
        errno = _errno_of(payload)
        if errno == 99:
            self._login_ok_until = 0.0
            raise DriveError("115 登录已过期，请重新填写 cookie", kind="auth", errno=99)
        return payload

    async def _request_json(self, method: str, url: str, ua: str = "",
                            params: dict | None = None,
                            form: dict | None = None,
                            priority: int = PRIORITY_PLAYBACK) -> dict:
        return await self._throttle.run(
            lambda: asyncio.to_thread(
                self._request_json_sync, method, url, ua, params, form),
            priority,
        )

    # -- 账号 ----------------------------------------------------------
    def _stamp_check(self, ok: bool, uid: str = "") -> None:
        """把验证结果回写 settings（与秒传/账号中心共用同一登录态记录）。"""
        try:
            from datetime import datetime, timezone

            self.settings.set(
                "p115_check_at",
                datetime.now(timezone.utc).isoformat(timespec="seconds"))
            self.settings.set("p115_check_ok", "1" if ok else "0")
            if ok and uid:
                self.settings.set("p115_userid", str(uid))
        except Exception:
            pass

    async def check_login(self) -> dict:
        if not self.configured():
            return {"ok": False, "configured": False, "message": "尚未填写 115 cookie"}
        if time.monotonic() < self._login_ok_until:
            return {"ok": True, "configured": True,
                    "message": "115 登录正常", "uid": self._login_uid}
        try:
            payload = await self._request_json("GET", _USER_AQ_URL)
        except DriveError as exc:
            self._stamp_check(False)
            return {"ok": False, "configured": True, "message": str(exc)}
        data = payload.get("data") if isinstance(payload.get("data"), dict) else {}
        uid = data.get("uid") or payload.get("uid")
        if uid:
            self._login_uid = str(uid)
            self._login_ok_until = time.monotonic() + self.LOGIN_CACHE_TTL
            self._stamp_check(True, str(uid))
            return {"ok": True, "configured": True, "message": "115 登录正常", "uid": str(uid)}
        self._stamp_check(False)
        return {"ok": False, "configured": True,
                "message": _msg_of(payload) or "115 登录状态异常"}

    # -- 目录 ----------------------------------------------------------
    async def _list_dir_page(self, cid: str, offset: int, limit: int,
                             priority: int = PRIORITY_PLAYBACK) -> dict:
        payload = await self._request_json(
            "GET", _FILES_URL, priority=priority,
            params={"aid": 1, "cid": str(cid), "show_dir": 1,
                    "offset": int(offset), "limit": int(limit),
                    "o": "file_name", "asc": 1, "cur": 1},
        )
        if not payload.get("state"):
            raise DriveError(_msg_of(payload) or "115 列目录失败", kind="invalid",
                             errno=_errno_of(payload))
        try:
            count = int(payload.get("count") or 0)
        except (TypeError, ValueError):
            count = 0
        items: list[DriveEntry] = []
        for raw in payload.get("data") or []:
            if not isinstance(raw, dict):
                continue
            fc = raw.get("fc")
            if fc is None:
                is_dir = "fid" not in raw
            else:
                try:
                    is_dir = int(fc) == 0
                except (TypeError, ValueError):
                    is_dir = "fid" not in raw
            fid_value = raw.get("cid") if is_dir else raw.get("fid")
            if fid_value is None:
                fid_value = raw.get("fid") if is_dir else raw.get("cid")
            try:
                size = int(raw.get("s") or 0)
            except (TypeError, ValueError):
                size = 0
            items.append(DriveEntry(
                id=str(fid_value or ""), name=str(raw.get("n") or ""),
                is_dir=bool(is_dir), size=size,
                pickcode=str(raw.get("pc") or ""),
            ))
        return {"count": count, "items": items}

    async def list_dir(self, cid: str,
                       priority: int = PRIORITY_PLAYBACK) -> list[DriveEntry]:
        key = str(cid or "0")
        cached = self._dir_cache.get(key)
        if cached and time.monotonic() - cached[0] < self.DIR_CACHE_TTL:
            return list(cached[1])
        items: list[DriveEntry] = []
        offset = 0
        while True:
            page = await call_with_priority(
                self._list_dir_page, cid, offset, 1000, priority=priority)
            batch = page["items"]
            if not batch:
                break
            items.extend(batch)
            offset += len(batch)
            if len(items) >= page["count"]:
                break
        self._dir_cache[key] = (time.monotonic(), items)
        return list(items)

    async def _find_entry(self, cid: str, name: str,
                          priority: int = PRIORITY_PLAYBACK) -> DriveEntry | None:
        """在目录中按名找条目：缓存优先，未命中逐页找、命中即停。"""
        key = str(cid or "0")
        hit = self._entry_cache.get((key, name))
        if hit and time.monotonic() - hit[0] < self.DIR_CACHE_TTL:
            return hit[1]
        cached = self._dir_cache.get(key)
        if cached and time.monotonic() - cached[0] < self.DIR_CACHE_TTL:
            return next((e for e in cached[1] if e.name == name), None)
        items: list[DriveEntry] = []
        offset = 0
        while True:
            page = await call_with_priority(
                self._list_dir_page, cid, offset, 1000, priority=priority)
            batch = page["items"]
            if not batch:
                break
            items.extend(batch)
            found = next((e for e in batch if e.name == name), None)
            if found is not None:
                self._entry_cache[(key, name)] = (time.monotonic(), found)
                return found
            offset += len(batch)
            if len(items) >= page["count"]:
                break
        self._dir_cache[key] = (time.monotonic(), items)
        return None

    async def list_root(self) -> list[DriveEntry]:
        return await self.list_dir("0", priority=PRIORITY_BATCH)

    # -- 路径解析与直链 --------------------------------------------------
    async def resolve(self, cloud_path: str,
                      priority: int = PRIORITY_PLAYBACK) -> FileRef:
        segments = split_cloud_path(cloud_path)
        if not segments:
            raise DriveError("云盘路径为空", kind="invalid")
        normalized = "/".join(segments)
        cached = self._ref_cache.get(normalized)
        if cached and time.monotonic() - cached[0] < self.REF_CACHE_TTL:
            return cached[1]
        cid = "0"
        entry: DriveEntry | None = None
        for index, segment in enumerate(segments):
            entry = await self._find_entry(cid, segment, priority)
            if entry is None:
                raise DriveError(f"115 中未找到：{cloud_path}", kind="not_found")
            if index < len(segments) - 1:
                if not entry.is_dir:
                    raise DriveError(f"115 路径中间段不是目录：{segment}", kind="not_found")
                cid = entry.id
        assert entry is not None
        if entry.is_dir:
            raise DriveError(f"115 路径指向目录而非文件：{cloud_path}", kind="not_found")
        if not entry.pickcode:
            raise DriveError("115 文件缺少 pickcode，无法取直链", kind="invalid")
        ref = FileRef(drive=self.name, cloud_path=normalized,
                      file_id=entry.id, pickcode=entry.pickcode,
                      name=entry.name, size=entry.size)
        self._ref_cache[normalized] = (time.monotonic(), ref)
        return ref

    async def direct_url(self, ref: FileRef, ua: str = "",
                         priority: int = PRIORITY_PLAYBACK) -> DirectUrl:
        """取直链：主走 chrome/downurl（M115），失败时降级 webapi files/download。"""
        try:
            return await self._direct_url_downurl(ref, ua, priority)
        except DriveError as primary_exc:
            if primary_exc.kind in ("auth", "throttle"):
                raise
            try:
                return await self._direct_url_webapi(ref, ua, priority)
            except DriveError:
                # 双路皆败可能是路径缓存 pickcode 已失效：清缓存自愈
                self._ref_cache.pop(str(ref.cloud_path or ""), None)
                raise

    async def _direct_url_downurl(self, ref: FileRef, ua: str,
                                   priority: int = PRIORITY_PLAYBACK) -> DirectUrl:
        body = json.dumps({"pickcode": ref.pickcode}, separators=(",", ":")).encode()
        payload = await self._request_json(
            "POST", _DOWNURL_URL, ua=ua, priority=priority,
            params={"t": int(time.time() * 1000)},
            form={"data": m115_encrypt(body).decode("ascii")},
        )
        if not payload.get("state", True):
            errno = _errno_of(payload)
            kind = "throttle" if errno == 911 else "invalid"
            raise DriveError(_msg_of(payload) or "115 直链获取失败", kind=kind, errno=errno)
        encoded = payload.get("data")
        if not isinstance(encoded, str) or not encoded:
            raise DriveError("115 直链响应缺少加密数据", kind="invalid")
        try:
            decoded = json.loads(m115_decrypt(encoded).decode("utf-8"))
        except Exception as exc:
            raise DriveError("115 直链响应解密失败", kind="invalid") from exc
        url = ""
        if isinstance(decoded, dict):
            url_field = decoded.get("url")
            if url_field is None and decoded:
                # 实测形态：{file_id: {url: {url: ...}, ...}}
                first = next(iter(decoded.values()), None)
                if isinstance(first, dict):
                    url_field = first.get("url")
            if isinstance(url_field, dict):
                url = str(url_field.get("url") or "")
            elif isinstance(url_field, str):
                url = url_field
        if not url.startswith(("http://", "https://")):
            raise DriveError("115 直链响应缺少下载地址", kind="invalid")
        return DirectUrl(url=url, ttl_seconds=ttl_from_url(url))

    async def _direct_url_webapi(self, ref: FileRef, ua: str,
                                 priority: int = PRIORITY_PLAYBACK) -> DirectUrl:
        payload = await self._request_json(
            "GET", _DOWNLOAD_URL, ua=ua, params={"pickcode": ref.pickcode},
            priority=priority,
        )
        if not payload.get("state", True):
            errno = _errno_of(payload)
            kind = "throttle" if errno == 911 else "invalid"
            raise DriveError(_msg_of(payload) or "115 直链获取失败", kind=kind, errno=errno)
        url = extract_download_url(payload)
        if not url:
            raise DriveError("115 直链响应缺少下载地址", kind="invalid")
        return DirectUrl(url=url, ttl_seconds=ttl_from_url(url))
