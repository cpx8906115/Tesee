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
from dataclasses import dataclass
from typing import Any

from .cache import DirectUrlCache
from .drives.base import DriveClient, DriveError
from .drives.p115_drive import BROWSER_UA
from .emby import EmbyClient, EmbyError, item_display_name, pick_media_source
from .strm import is_http_url, is_strm_path, map_source_path, parse_mappings, read_strm_source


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
        strategy = str(self.settings.get("ua_strategy", "client") or "client").strip().lower()
        if strategy == "fixed":
            fixed = str(self.settings.get("ua_fixed", "") or "").strip()
            return fixed or BROWSER_UA
        return (client_ua or "").strip() or BROWSER_UA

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
            decision = await self._resolve_item(server, next_item, "", client_ua)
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
                            client_ua: str) -> PlayDecision:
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
        if is_http_url(strm_source):
            return PlayDecision(action="redirect", url=strm_source,
                                item_name=item_name, drive="http",
                                cloud_path=strm_source)

        rules = parse_mappings(str(server.get("mappings_json") or "[]"))
        mapped = map_source_path(strm_source, rules)
        if mapped is None:
            return PlayDecision(action="proxy", item_name=item_name,
                                error="STRM 源路径未命中映射规则")
        drive_client = self.drives.get(mapped.drive)
        if drive_client is None:
            return PlayDecision(action="failed", item_name=item_name,
                                drive=mapped.drive, cloud_path=mapped.cloud_path,
                                error=f"网盘 {mapped.drive} 未配置")
        ua = self._effective_ua(client_ua)

        async def _fetch():
            ref = await drive_client.resolve(mapped.cloud_path)
            return await drive_client.direct_url(ref, ua)

        try:
            url, cache_hit = await self.cache.get_or_fetch(
                mapped.drive, mapped.cloud_path, ua, _fetch)
        except DriveError as exc:
            return PlayDecision(action="failed", item_name=item_name,
                                drive=mapped.drive, cloud_path=mapped.cloud_path,
                                error=str(exc))
        except Exception as exc:  # 兜底：直链链路任何异常都回退代理
            return PlayDecision(action="failed", item_name=item_name,
                                drive=mapped.drive, cloud_path=mapped.cloud_path,
                                error=f"直链解析异常：{type(exc).__name__}")
        prefetch_hit = bool(
            cache_hit and self.cache.consume_prefetched(
                mapped.drive, mapped.cloud_path, ua))
        return PlayDecision(action="redirect", url=url, item_name=item_name,
                            drive=mapped.drive, cloud_path=mapped.cloud_path,
                            cache_hit=cache_hit, prefetch_hit=prefetch_hit)
