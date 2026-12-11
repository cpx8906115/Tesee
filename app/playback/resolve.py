"""播放直链解析：STRM 源 -> 路径映射 -> 网盘直链。

决策结果三类：
- ``redirect``：拿到直链，302 跳转（客户端直连云盘播放）。
- ``proxy``：本地文件 / 非 STRM / 未命中映射，直接代理转发 Emby 流。
- ``failed``：STRM 已映射但直链获取失败，调用方回退本地直出或报错。

UA 策略（设置 ``ua_strategy``）：
- ``client``（默认）：用播放客户端的真实 UA 取链。115 直链与取链 UA
  绑定，此策略下 302 后客户端以同一 UA 拉流，不会 403。
- ``fixed``：用 ``ua_fixed``（或内置浏览器 UA）取链；仅当客户端 UA
  不稳定时使用，115 可能因 UA 不一致 403，慎用。
缓存键含实际取链 UA，两种策略互不污染。
"""

from __future__ import annotations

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
from .strm import (
    default_mappings,
    is_http_url,
    map_source_path,
    parse_mappings,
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
    # 实际写入/命中的缓存键路径段（id:/pc:/映射路径），预热标记
    # 必须用它而非按 cloud_file_id 猜测：id 分支失败回落路径
    # 分支时两者不同，猜错会让预热标记永不命中。
    cache_path: str = ""


def effective_ua(settings: Any, client_ua: str) -> str:
    """按 UA 策略计算实际取链 UA（媒体服务端播放解析使用）。"""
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
    """媒体服务端取映射规则：内置默认映射（115open / 光鸭云盘）。

    历史上曾取第一条启用反代服务器的 mappings_json；反代链删除后
    统一使用默认映射，常见 STRM 源（/media、/CloudNAS 形态）均可解析。
    """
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
    prefetch: bool = False,
) -> PlayDecision:
    """共享直链解析：STRM 源路径 -> http 直出 / 网盘直链（走直链缓存）。

    媒体服务端播放解析与预热共用同一实现与同一缓存：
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
                    fetch, timeout=timeout, prefetch=prefetch)
                prefetch_hit = bool(
                    cache_hit and cache.consume_prefetched(
                        drive_name, cache_key, effective))
                return PlayDecision(
                    action="redirect", url=url, item_name=item_name,
                    drive=drive_name,
                    cloud_path=(mapped_cloud_path
                                if drive_name == "115" else source),
                    cache_hit=cache_hit, prefetch_hit=prefetch_hit,
                    cache_path=cache_key)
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
            timeout=timeout, prefetch=prefetch)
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
                        cache_hit=cache_hit, prefetch_hit=prefetch_hit,
                        cache_path=mapped.cloud_path)


