"""光鸭直链驱动（适配层）：令牌、刷新、短信登录与取链统一走 Tesee 光鸭客户端。

合并约定：
- 令牌只存 Tesee 的设置键（``guangya_access_token`` /
  ``guangya_refresh_token`` / ``guangya_token_expires_at`` /
  ``guangya_device_id`` / ``guangya_smid``），播放与追更转存共用同一会话；
- 过期刷新走 ``GuangyaClient.ensure_token``（单飞 + refresh_token 轮换）；
- 运行时优先复用 Tesee 运行时的同一客户端实例，避免双实例刷新竞态；
  独立构造时（测试）自建客户端，``transport`` 供注入 mock；
- 短信登录入口在播放设置页，写入同一令牌键。

本模块只做 DriveClient 契约适配（FileRef/DirectUrl/DriveError），
协议实现全部在 ``app.tesee.clients.guangya``。
"""

from __future__ import annotations

import time
from typing import Any

import httpx

from ...tesee.clients.guangya import GuangyaClient
from ...tesee.errors import ClientError
from .base import (
    PRIORITY_BATCH,
    PRIORITY_PLAYBACK,
    DirectUrl,
    DriveEntry,
    DriveError,
    FileRef,
    call_with_priority,
    split_cloud_path,
)

_KIND_MAP = {
    "auth": "auth",
    "not_configured": "auth",
    "throttle": "throttle",
    "network": "network",
    "not_found": "not_found",
    "invalid": "invalid",
    "manual": "invalid",
}


def _to_drive_error(exc: BaseException) -> DriveError:
    if isinstance(exc, DriveError):
        return exc
    if isinstance(exc, ClientError):
        kind = _KIND_MAP.get(str(getattr(exc, "kind", "") or ""), "invalid")
        message = str(getattr(exc, "message", "") or exc)
        return DriveError(message, kind=kind)
    return DriveError(f"光鸭请求失败：{type(exc).__name__}", kind="network")


class GuangyaDrive:
    """光鸭直链客户端（适配 Tesee GuangyaClient）。"""

    name = "guangya"

    #: 目录列表缓存 TTL（秒）：路径解析的逐段列目录先查内存。
    DIR_CACHE_TTL = 600.0
    #: 路径 -> FileRef 缓存 TTL（秒）：重复播放同集免逐段解析。
    REF_CACHE_TTL = 1800.0

    def __init__(self, settings: Any,
                 transport: httpx.AsyncBaseTransport | None = None,
                 timeout: float = 15.0,
                 client: GuangyaClient | None = None) -> None:
        self.settings = settings
        self.client = client or GuangyaClient(
            settings, transport=transport, timeout=timeout)
        self._dir_cache: dict[str, tuple[float, list[DriveEntry]]] = {}
        self._entry_cache: dict[tuple[str, str], tuple[float, DriveEntry]] = {}
        self._ref_cache: dict[str, tuple[float, FileRef]] = {}

    async def aclose(self) -> None:
        await self.client.aclose()

    # -- 令牌（统一走 Tesee 客户端） --------------------------------------
    def configured(self) -> bool:
        try:
            access = str(self.settings.get_secret("guangya_access_token", "") or "")
            legacy = str(self.settings.get_secret("guangya_token", "") or "")
            refresh = str(self.settings.get_secret("guangya_refresh_token", "") or "")
        except Exception:
            return False
        return bool(access or legacy or refresh)

    async def ensure_token(self, priority: int = PRIORITY_PLAYBACK) -> str:
        try:
            return await call_with_priority(
                self.client.ensure_token, priority=priority)
        except Exception as exc:
            raise _to_drive_error(exc) from exc

    async def refresh_token(self, priority: int = PRIORITY_PLAYBACK) -> str:
        try:
            return await call_with_priority(
                self.client.refresh_token, priority=priority)
        except Exception as exc:
            raise _to_drive_error(exc) from exc

    # -- 短信登录（写入 Tesee 令牌键） -------------------------------------
    async def send_sms_code(self, phone: str) -> dict:
        try:
            result = await self.client.send_sms_code(phone)
        except Exception as exc:
            raise _to_drive_error(exc) from exc
        digits = "".join(ch for ch in str(phone or "") if ch.isdigit())
        if digits.startswith("86") and len(digits) == 13:
            digits = digits[2:]
        try:
            self.settings.set("guangya_phone", f"+86 {digits}" if digits else "")
        except Exception:
            pass
        return result

    async def login_sms(self, session_id: str, code: str) -> dict:
        try:
            return await self.client.login_sms(session_id, code)
        except Exception as exc:
            raise _to_drive_error(exc) from exc

    # -- 账号与目录 --------------------------------------------------------
    async def check_login(self) -> dict:
        if not self.configured():
            return {"ok": False, "configured": False, "message": "光鸭未登录"}
        try:
            status = await self.client.status()
        except Exception as exc:
            err = _to_drive_error(exc)
            return {"ok": False, "configured": True,
                    "message": f"光鸭状态异常：{err}"}
        ok = bool(getattr(status, "ok", False))
        message = str(getattr(status, "message", "") or "")
        if ok:
            try:
                from datetime import datetime, timezone

                self.settings.set(
                    "guangya_verified_at",
                    datetime.now(timezone.utc).isoformat(timespec="seconds"))
            except Exception:
                pass
            return {"ok": True, "configured": True, "message": message or "光鸭已登录"}
        if getattr(status, "needs_login", False):
            return {"ok": False, "configured": True,
                    "message": message or "光鸭登录已失效，请重新登录"}
        return {"ok": False, "configured": True,
                "message": message or "光鸭状态异常"}

    @staticmethod
    def _to_entry(e: Any) -> DriveEntry:
        return DriveEntry(id=str(e.id), name=str(e.name),
                          is_dir=bool(e.is_dir), size=int(e.size or 0))

    async def list_dir(self, parent_id: str = "",
                       priority: int = PRIORITY_PLAYBACK) -> list[DriveEntry]:
        parent = str(parent_id or "")
        cached = self._dir_cache.get(parent)
        if cached and time.monotonic() - cached[0] < self.DIR_CACHE_TTL:
            return list(cached[1])
        try:
            entries = await call_with_priority(
                self.client.list_dir, parent_id, priority=priority)
        except Exception as exc:
            raise _to_drive_error(exc) from exc
        result = [self._to_entry(e) for e in entries]
        self._dir_cache[parent] = (time.monotonic(), result)
        return list(result)

    async def _find_entry(self, parent_id: str, name: str,
                          priority: int = PRIORITY_PLAYBACK) -> DriveEntry | None:
        """在目录中按名找条目：缓存优先，未命中逐页找、命中即停。

        大目录（如国产剧上千条目）不再为定位一段路径拉全部分页。
        """
        parent = str(parent_id or "")
        hit = self._entry_cache.get((parent, name))
        if hit and time.monotonic() - hit[0] < self.DIR_CACHE_TTL:
            return hit[1]
        cached = self._dir_cache.get(parent)
        if cached and time.monotonic() - cached[0] < self.DIR_CACHE_TTL:
            return next((e for e in cached[1] if e.name == name), None)
        list_page = getattr(self.client, "list_dir_page", None)
        if not callable(list_page):
            entries = await self.list_dir(parent_id, priority)
            return next((e for e in entries if e.name == name), None)
        page = 0
        # 大目录（电影根上万子目录）按名查找：页大小拉到 1000 减少
        # 请求数（接口若封顶 100，seen/total 逻辑仍正确）。
        page_size = 1000
        collected: list[DriveEntry] = []
        seen = 0
        try:
            while True:
                batch_raw, total = await call_with_priority(
                    list_page, parent_id, page, page_size,
                    priority=priority)
                batch = [self._to_entry(e) for e in batch_raw]
                collected.extend(batch)
                seen += len(batch)
                found = next((e for e in batch if e.name == name), None)
                if found is not None:
                    self._entry_cache[(parent, name)] = (time.monotonic(), found)
                    return found
                if len(batch) < page_size or (total and seen >= total):
                    break
                page += 1
                if page > 100:
                    break
        except Exception as exc:
            raise _to_drive_error(exc) from exc
        # 全量拉完仍未找到：完整列表入缓存，后续查找免请求
        self._dir_cache[parent] = (time.monotonic(), collected)
        return None

    async def list_root(self) -> list[DriveEntry]:
        return await self.list_dir("", priority=PRIORITY_BATCH)

    # -- 路径解析与直链 ------------------------------------------------------
    async def resolve(self, cloud_path: str,
                      priority: int = PRIORITY_PLAYBACK) -> FileRef:
        segments = split_cloud_path(cloud_path)
        if not segments:
            raise DriveError("云盘路径为空", kind="invalid")
        normalized = "/".join(segments)
        cached = self._ref_cache.get(normalized)
        if cached and time.monotonic() - cached[0] < self.REF_CACHE_TTL:
            return cached[1]
        parent = ""
        entry: DriveEntry | None = None
        for index, segment in enumerate(segments):
            entry = await self._find_entry(parent, segment, priority)
            if entry is None:
                raise DriveError(f"光鸭中未找到：{cloud_path}", kind="not_found")
            if index < len(segments) - 1:
                if not entry.is_dir:
                    raise DriveError(
                        f"光鸭路径中间段不是目录：{segment}", kind="not_found")
                parent = entry.id
        assert entry is not None
        if entry.is_dir:
            raise DriveError(
                f"光鸭路径指向目录而非文件：{cloud_path}", kind="not_found")
        ref = FileRef(drive=self.name, cloud_path=normalized,
                      file_id=entry.id, name=entry.name, size=entry.size)
        self._ref_cache[normalized] = (time.monotonic(), ref)
        return ref

    async def direct_url(self, ref: FileRef, ua: str = "",
                         priority: int = PRIORITY_PLAYBACK) -> DirectUrl:
        try:
            url, ttl = await call_with_priority(
                self.client.direct_url, ref.file_id, priority=priority)
        except Exception as exc:
            # 取链失败可能是路径缓存指向已移动/删除的文件：清缓存自愈
            self._ref_cache.pop(str(ref.cloud_path or ""), None)
            raise _to_drive_error(exc) from exc
        return DirectUrl(url=url, ttl_seconds=ttl)
