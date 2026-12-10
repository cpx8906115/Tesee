"""播放直链解析：Emby 条目 -> STRM 源 -> 路径映射 -> 网盘直链。

决策结果三类：
- ``redirect``：拿到直链，302 跳转（客户端直连云盘播放）。
- ``proxy``：本地文件 / 非 STRM / 未命中映射，直接代理转发 Emby 流。
- ``failed``：STRM 已映射但直链获取失败，代理层按服务器开关回退转发
  并发 TG 通知（fail_302）。

UA 策略（设置 ``ua_strategy``）：
- ``client``（默认）：用播放客户端的真实 UA 取链。115 直链与取链 UA
  绑定，此策略下 302 后客户端以同一 UA 拉流，不会 403。
- ``fixed``：用 ``ua_fixed``（或内置浏览器 UA）取链；仅当客户端 UA
  不稳定时使用，115 可能因 UA 不一致 403，慎用。
缓存键含实际取链 UA，两种策略互不污染。
"""

from __future__ import annotations

import hashlib
import json
from dataclasses import dataclass
from typing import Any

from .cache import DirectUrlCache
from .drives.base import (
    PRIORITY_BATCH,
    PRIORITY_PLAYBACK,
    DriveClient,
    DriveError,
    call_with_priority,
)
from .drives.p115_drive import BROWSER_UA
from .emby import EmbyClient, EmbyError, item_display_name, pick_media_source
from .strm import (
    default_mappings,
    is_http_url,
    is_strm_path,
    map_source_path,
    parse_mappings,
    read_strm_source,
)


@dataclass
class PlayDecision:
    action: str  # redirect / proxy / failed
    url: str = ""
    item_name: str = ""
    drive: str = ""
    cloud_path: str = ""
    cache_hit: bool = False
    prefetch_hit: bool = False
    error: str = ""


def effective_ua(settings: Any, client_ua: str) -> str:
    """按 UA 策略计算实际取链 UA（播放反代与媒体服务端共用）。"""
    try:
        strategy = str(settings.get("ua_strategy", "client") or "client").strip().lower()
    except Exception:
        strategy = "client"
    if strategy == "fixed":
        try:
            fixed = str(settings.get("ua_fixed", "") or "").strip()
        except Exception:
            fixed = ""
        return fixed or BROWSER_UA
    return (client_ua or "").strip() or BROWSER_UA


def mappings_json_for_db(db: Any) -> str:
    """媒体服务端取映射规则：第一条启用 redia 服务器的 mappings_json。

    无启用服务器或其映射为空/非法时回落默认映射（115open / 光鸭云盘），
    保证媒体服务端在未配置播放反代时也能解析常见 STRM 源。
    """
    try:
        servers = db.list_redia_servers()
    except Exception:
        servers = []
    for server in servers or []:
        if not server.get("enabled"):
            continue
        raw = str(server.get("mappings_json") or "")
        if parse_mappings(raw):
            return raw
    return json.dumps(default_mappings(), ensure_ascii=False)


async def resolve_source_direct_url(
    source_path: str,
    mappings_json: str | list | None,
    ua: str,
    item_name: str = "",
    *,
    cache: DirectUrlCache,
    drives: dict[str, DriveClient],
    cloud_file_id: str = "",
    timeout: float | None = None,
    priority: int = PRIORITY_PLAYBACK,
) -> PlayDecision:
    """共享直链解析：STRM 源路径 -> http 直出 / 网盘直链（走直链缓存）。

    播放反代（PlaybackResolver）与媒体服务端共用同一实现与同一缓存：
    - 源为 http(s) URL：直接 redirect（drive="http"）。
    - ``cloud_file_id`` 非空（光鸭 API 扫描回填）：优先按 file_id
      直接取链，跳过逐段路径解析（CD2 撤除后仍可用）；失败回落
      下面的路径映射解析。
    - 源命中映射规则：经网盘驱动取直链，``ua`` 为实际取链 UA
      （调用方先经 :func:`effective_ua` 计算）。
    - 未命中映射：action="proxy"（调用方自行回退，如本地文件直出）。
    - 网盘未配置或取链失败：action="failed"。
    """
    source = str(source_path or "").strip()
    if not source and not cloud_file_id:
        return PlayDecision(action="proxy", item_name=item_name,
                            error="STRM 源路径为空")
    if is_http_url(source):
        return PlayDecision(action="redirect", url=source,
                            item_name=item_name, drive="http",
                            cloud_path=source)
    effective = (ua or "").strip() or BROWSER_UA
    if cloud_file_id:
        # cloud_file_id 语义按网盘区分：光鸭为 file_id，115 为
        # pickcode（115 直链只认 pickcode）。先按源路径映射定
        # drive 再取链，避免把 115 的 pickcode 误送光鸭驱动；
        # 映射未命中时按光鸭（存量行为）→115 顺序尝试。任一
        # 分支失败回落下面的路径映射解析。
        from .drives.base import FileRef

        mapped_drive = ""
        mapped_cloud_path = source
        if source:
            probe = map_source_path(source, parse_mappings(mappings_json))
            if probe is None:
                probe = map_source_path(
                    source, parse_mappings(default_mappings()))
            if probe is not None:
                mapped_drive = probe.drive
                mapped_cloud_path = probe.cloud_path
        attempts = []
        if mapped_drive == "115":
            attempts = ["115"]
        elif mapped_drive == "guangya":
            attempts = ["guangya"]
        else:
            attempts = ["guangya", "115"]
        for drive_name in attempts:
            drive_client = drives.get(drive_name)
            if drive_client is None:
                continue
            if drive_name == "115":
                cache_key = f"pc:{cloud_file_id}"

                async def _fetch_by_pc(_client=drive_client):
                    ref = FileRef(drive="115",
                                  cloud_path=mapped_cloud_path,
                                  pickcode=str(cloud_file_id),
                                  name=item_name)
                    return await call_with_priority(
                        _client.direct_url, ref, effective,
                        priority=priority)

                fetch = _fetch_by_pc
            else:
                cache_key = f"id:{cloud_file_id}"

                async def _fetch_by_id(_client=drive_client):
                    ref = FileRef(drive="guangya", cloud_path=source,
                                  file_id=str(cloud_file_id),
                                  name=item_name)
                    return await call_with_priority(
                        _client.direct_url, ref, effective,
                        priority=priority)

                fetch = _fetch_by_id
            try:
                url, cache_hit = await cache.get_or_fetch(
                    drive_name, cache_key, effective,
                    fetch, timeout=timeout)
                prefetch_hit = bool(
                    cache_hit and cache.consume_prefetched(
                        drive_name, cache_key, effective))
                return PlayDecision(
                    action="redirect", url=url, item_name=item_name,
                    drive=drive_name,
                    cloud_path=(mapped_cloud_path
                                if drive_name == "115" else source),
                    cache_hit=cache_hit, prefetch_hit=prefetch_hit)
            except Exception:
                continue  # 回落路径映射解析
    if not source:
        return PlayDecision(action="proxy", item_name=item_name,
                            error="STRM 源路径为空")
    rules = parse_mappings(mappings_json)
    mapped = map_source_path(source, rules)
    if mapped is None:
        # 配置映射未覆盖时回落默认映射（/media 形态等），避免
        # 本可直链的条目因映射缺口退化为本地文件代理出流。
        mapped = map_source_path(source, parse_mappings(default_mappings()))
    if mapped is None:
        return PlayDecision(action="proxy", item_name=item_name,
                            error="STRM 源路径未命中映射规则")
    drive_client = drives.get(mapped.drive)
    if drive_client is None:
        return PlayDecision(action="failed", item_name=item_name,
                            drive=mapped.drive, cloud_path=mapped.cloud_path,
                            error=f"网盘 {mapped.drive} 未配置")

    async def _fetch():
        ref = await call_with_priority(
            drive_client.resolve, mapped.cloud_path, priority=priority)
        return await call_with_priority(
            drive_client.direct_url, ref, effective, priority=priority)

    try:
        url, cache_hit = await cache.get_or_fetch(
            mapped.drive, mapped.cloud_path, effective, _fetch,
            timeout=timeout)
    except DriveError as exc:
        return PlayDecision(action="failed", item_name=item_name,
                            drive=mapped.drive, cloud_path=mapped.cloud_path,
                            error=str(exc))
    except Exception as exc:  # 兜底：直链链路任何异常都回退
        return PlayDecision(action="failed", item_name=item_name,
                            drive=mapped.drive, cloud_path=mapped.cloud_path,
                            error=f"直链解析异常：{type(exc).__name__}")
    prefetch_hit = bool(
        cache_hit and cache.consume_prefetched(
            mapped.drive, mapped.cloud_path, effective))
    return PlayDecision(action="redirect", url=url, item_name=item_name,
                        drive=mapped.drive, cloud_path=mapped.cloud_path,
                        cache_hit=cache_hit, prefetch_hit=prefetch_hit)


class PlaybackResolver:
    def __init__(self, settings: Any, cache: DirectUrlCache,
                 drives: dict[str, DriveClient],
                 emby_client_factory=None) -> None:
        self.settings = settings
        self.cache = cache
        self.drives = drives
        self._emby_client_factory = emby_client_factory or (
            lambda server: EmbyClient(str(server.get("backend_url") or ""),
                                      str(server.get("emby_api_key") or ""))
        )
        # 按服务器复用 EmbyClient 实例：其用户名缓存（10 分钟）与连接
        # 复用才跨请求生效；键含 api_key 哈希，凭据轮换后自动换新实例。
        self._emby_clients: dict[tuple[str, str], Any] = {}

    def _emby_for(self, server: dict) -> Any:
        backend = str(server.get("backend_url") or "")
        key_hash = hashlib.sha256(
            str(server.get("emby_api_key") or "").encode("utf-8")).hexdigest()[:12]
        cache_key = (backend, key_hash)
        client = self._emby_clients.get(cache_key)
        if client is None:
            if len(self._emby_clients) >= 16:
                self._emby_clients.clear()
            client = self._emby_client_factory(server)
            self._emby_clients[cache_key] = client
        return client

    async def resolve_user(self, server: dict, token: str) -> str:
        """用请求令牌解析 Emby 用户名（失败返回空串）。"""
        try:
            return await self._emby_for(server).resolve_user(token)
        except Exception:
            return ""

    def _effective_ua(self, client_ua: str) -> str:
        return effective_ua(self.settings, client_ua)

    def _prefetch_enabled(self) -> bool:
        try:
            raw = str(self.settings.get("prefetch_next_episode", "1") or "1")
        except Exception:
            return True
        return raw.strip().lower() not in ("0", "false", "no", "off", "")

    async def prefetch_next(self, server: dict, item_id: str,
                            client_ua: str) -> bool:
        """播放预热：后台预取同剧下一集直链入直链缓存。失败静默返回 False。

        仅对剧集条目生效（需 SeriesId 与集号）；下一集经 Emby
        Shows/Episodes 查询定位（含跨季），取链走与正常播放相同的
        STRM 映射与缓存路径，写入后标记为预热条目。
        """
        if not self._prefetch_enabled():
            return False
        try:
            emby = self._emby_for(server)
            get_next = getattr(emby, "get_next_episode", None)
            if not callable(get_next):
                return False
            item = await emby.get_item(item_id)
            next_item = await get_next(item)
            if not isinstance(next_item, dict) or not next_item:
                return False
            decision = await self._resolve_item(
                server, next_item, "", client_ua, priority=PRIORITY_BATCH)
            if decision.action != "redirect" or not decision.drive \
                    or decision.drive == "http" or decision.cache_hit:
                return False
            self.cache.mark_prefetched(
                decision.drive, decision.cloud_path,
                self._effective_ua(client_ua))
            return True
        except Exception:
            return False

    async def resolve(self, server: dict, item_id: str, media_source_id: str,
                      client_ua: str) -> PlayDecision:
        emby = self._emby_for(server)
        try:
            item = await emby.get_item(item_id)
        except EmbyError as exc:
            return PlayDecision(action="proxy", error=f"Emby 条目查询失败：{exc}")
        return await self._resolve_item(server, item, media_source_id, client_ua)

    async def _resolve_item(self, server: dict, item: dict, media_source_id: str,
                            client_ua: str,
                            priority: int = PRIORITY_PLAYBACK) -> PlayDecision:
        item_name = item_display_name(item)
        source = pick_media_source(item, media_source_id)
        source_path = ""
        if source is not None:
            source_path = str(source.get("Path") or "")
        item_path = str(item.get("Path") or "")
        # Emby 对 STRM 条目：条目 Path 是 .strm 文件，MediaSources[].Path
        # 已是 STRM 内容解析后的真实源路径。两者任一能确定源即可。
        if is_strm_path(item_path):
            strm_source = read_strm_source(item_path) or source_path
        elif is_strm_path(source_path):
            strm_source = read_strm_source(source_path)
        else:
            return PlayDecision(action="proxy", item_name=item_name)
        if not strm_source:
            return PlayDecision(action="proxy", item_name=item_name,
                                error="STRM 文件不可读")
        return await resolve_source_direct_url(
            strm_source,
            str(server.get("mappings_json") or "[]"),
            self._effective_ua(client_ua),
            item_name=item_name,
            cache=self.cache,
            drives=self.drives,
            priority=priority,
        )
