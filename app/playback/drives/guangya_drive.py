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
    #: 持久 path -> file_id 缓存 TTL（秒，A2 优化）：落 DB
    #: guangya_path_cache（含中间目录前缀），重启后冷起播全路径
    #: 命中只剩一次取链、同目录新集只列一层。file_id 移动不变、
    #: 删除/替换由取链失败自愈失效（见 direct_url），故可放宽
    #: 到 7 天；超期行读时判失效并顺手清理。
    PATH_CACHE_TTL = 7 * 86400.0

    def __init__(self, settings: Any,
                 transport: httpx.AsyncBaseTransport | None = None,
                 timeout: float = 15.0,
                 client: GuangyaClient | None = None,
                 db: Any = None) -> None:
        self.settings = settings
        self.db = db
        self.client = client or GuangyaClient(
            settings, transport=transport, timeout=timeout)
        self._dir_cache: dict[str, tuple[float, list[DriveEntry]]] = {}
        self._entry_cache: dict[tuple[str, str], tuple[float, DriveEntry]] = {}
        self._ref_cache: dict[str, tuple[float, FileRef]] = {}
        self._path_cache_pruned_at = 0.0
        # 最近一次逐页查找已拉到的目录条目（父 id -> 条目）：冷解析
        # 成功后把同目录兄弟一并入持久缓存，下一集全路径命中。
        self._listing_stash: dict[str, list[DriveEntry]] = {}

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
                          priority: int = PRIORITY_PLAYBACK,
                          bypass_cache: bool = False) -> DriveEntry | None:
        """在目录中按名找条目：缓存优先，未命中逐页找、命中即停。

        大目录（如国产剧上千条目）不再为定位一段路径拉全部分页。
        bypass_cache 供取链失败自愈重解析：跳过内存缓存读（仍写回），
        避免旧 entry/dir 缓存把已删除文件的旧 id 再喂回来。
        """
        parent = str(parent_id or "")
        if not bypass_cache:
            hit = self._entry_cache.get((parent, name))
            if hit and time.monotonic() - hit[0] < self.DIR_CACHE_TTL:
                return hit[1]
            cached = self._dir_cache.get(parent)
            if cached and time.monotonic() - cached[0] < self.DIR_CACHE_TTL:
                return next((e for e in cached[1] if e.name == name), None)
        list_page = getattr(self.client, "list_dir_page", None)
        if not callable(list_page):
            if bypass_cache:
                self._dir_cache.pop(parent, None)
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
                # 暂存已拉条目供 resolve 兄弟入缓存（大目录封顶，
                # 只留最近一个目录，避免内存膨胀）
                self._listing_stash = (
                    {parent: list(collected)}
                    if len(collected) <= 2000 else {})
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
    def _path_cache_rows(self, prefixes: list[str]) -> dict[str, dict]:
        """持久缓存批量读（新鲜行）；无 DB/表缺失/异常按未命中。"""
        if self.db is None or not prefixes:
            return {}
        try:
            rows = self.db.guangya_path_get_many(prefixes)
        except Exception:
            return {}
        now = time.time()
        fresh: dict[str, dict] = {}
        stale: list[str] = []
        for path, row in (rows or {}).items():
            if now - float(row.get("updated_at") or 0) < self.PATH_CACHE_TTL:
                fresh[path] = row
            else:
                stale.append(path)
        if stale:
            for path in stale:
                try:
                    self.db.guangya_path_delete(path)
                except Exception:
                    pass
        # 每进程至多每小时顺手清一轮超期行（防表无限增长）
        if now - self._path_cache_pruned_at > 3600:
            self._path_cache_pruned_at = now
            try:
                self.db.guangya_path_prune(now - self.PATH_CACHE_TTL)
            except Exception:
                pass
        return fresh

    def _path_cache_store(
            self, entries: list[tuple[str, str, str, int, bool]]) -> None:
        if self.db is None or not entries:
            return
        try:
            self.db.guangya_path_set_many(entries, time.time())
        except Exception:
            pass  # 缓存写失败不影响起播

    def _path_cache_invalidate(self, cloud_path: str) -> None:
        normalized = "/".join(split_cloud_path(cloud_path))
        self._ref_cache.pop(normalized, None)
        if self.db is not None and normalized:
            try:
                self.db.guangya_path_delete(normalized)
            except Exception:
                pass

    async def resolve(self, cloud_path: str,
                      priority: int = PRIORITY_PLAYBACK,
                      _bypass_cache: bool = False) -> FileRef:
        segments = split_cloud_path(cloud_path)
        if not segments:
            raise DriveError("云盘路径为空", kind="invalid")
        normalized = "/".join(segments)
        if not _bypass_cache:
            cached = self._ref_cache.get(normalized)
            if cached and time.monotonic() - cached[0] < self.REF_CACHE_TTL:
                return cached[1]
        prefixes = ["/".join(segments[:i + 1])
                    for i in range(len(segments))]
        rows = {} if _bypass_cache else self._path_cache_rows(prefixes)
        full = rows.get(normalized)
        if full is not None and not int(full.get("is_dir") or 0) \
                and str(full.get("file_id") or ""):
            # 冷起播全路径命中：零列目录请求，只剩取链一次。
            ref = FileRef(
                drive=self.name, cloud_path=normalized,
                file_id=str(full["file_id"]),
                name=str(full.get("name") or segments[-1]),
                size=int(full.get("size") or 0),
                raw={"via_resolve": True, "path_cache_hit": True})
            self._ref_cache[normalized] = (time.monotonic(), ref)
            return ref
        # 最长已缓存目录前缀起步：同剧下一集通常只剩最后一层。
        parent = ""
        start_index = 0
        for index in range(len(segments) - 1, 0, -1):
            row = rows.get(prefixes[index - 1])
            if row is not None and int(row.get("is_dir") or 0) \
                    and str(row.get("file_id") or ""):
                parent = str(row["file_id"])
                start_index = index
                break
        entry: DriveEntry | None = None
        resolved: list[tuple[str, str, str, int, bool]] = []
        for index in range(start_index, len(segments)):
            segment = segments[index]
            entry = await self._find_entry(
                parent, segment, priority, bypass_cache=_bypass_cache)
            if entry is None:
                # 前缀缓存可能指向已移动目录：失效该前缀后报错，
                # 下次播放从更上层重新解析（不无限重试）。
                if start_index and index == start_index:
                    self._path_cache_invalidate(prefixes[index - 1])
                raise DriveError(f"光鸭中未找到：{cloud_path}", kind="not_found")
            resolved.append((prefixes[index], entry.id, entry.name,
                             entry.size, entry.is_dir))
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
                      file_id=entry.id, name=entry.name, size=entry.size,
                      raw={"via_resolve": True})
        self._ref_cache[normalized] = (time.monotonic(), ref)
        # 同目录兄弟一并入持久缓存：最后一层 listing 通常同页
        # 已含全部集数，下一集冷起播也全路径命中（只剩取链）。
        siblings = self._listing_stash.get(parent)
        if siblings is None:
            cached_dir = self._dir_cache.get(parent)
            siblings = cached_dir[1] if cached_dir else []
        parent_path = prefixes[-2] if len(prefixes) > 1 else ""
        known = {row[0] for row in resolved}
        for sibling in siblings[:2000]:
            sibling_path = (f"{parent_path}/{sibling.name}"
                            if parent_path else sibling.name)
            if sibling_path not in known and sibling.id:
                resolved.append((sibling_path, sibling.id, sibling.name,
                                 sibling.size, sibling.is_dir))
        self._path_cache_store(resolved)
        return ref

    async def _direct_url_once(self, ref: FileRef,
                               priority: int) -> DirectUrl:
        url, ttl = await call_with_priority(
            self.client.direct_url, ref.file_id, priority=priority)
        return DirectUrl(url=url, ttl_seconds=ttl)

    async def direct_url(self, ref: FileRef, ua: str = "",
                         priority: int = PRIORITY_PLAYBACK) -> DirectUrl:
        try:
            return await self._direct_url_once(ref, priority)
        except Exception as exc:
            error = _to_drive_error(exc)
            # 取链失败可能是路径缓存指向已删除/替换的文件：清内存+
            # 持久缓存；经 resolve 得到的 ref 当场绕缓存重解析一次
            # 自愈（新 file_id 才重试取链），不再等下一次播放。
            self._path_cache_invalidate(str(ref.cloud_path or ""))
            if error.kind in ("not_found", "invalid") \
                    and (ref.raw or {}).get("via_resolve"):
                try:
                    fresh = await self.resolve(
                        str(ref.cloud_path or ""), priority=priority,
                        _bypass_cache=True)
                except Exception:
                    raise error from exc
                if fresh.file_id and fresh.file_id != ref.file_id:
                    return await self._direct_url_once(fresh, priority)
            raise error from exc
