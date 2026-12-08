"""直链缓存：DB 落库（管理页可查看/清理）+ 同文件并发请求合并。

缓存键含 UA：115 直链与取链 UA 绑定，不同 UA 必须分别缓存
（键 = drive + 云盘路径 + UA 哈希）。过期取网盘返回的 TTL 与全局配置
``url_cache_expire`` 的较小值（网盘 TTL 已预留 300 秒余量）。
"""

from __future__ import annotations

import asyncio
import hashlib
import time
from typing import Awaitable, Callable

from ..db import Database
from .drives.base import DirectUrl


def cache_key(drive: str, cloud_path: str, ua: str) -> str:
    ua_hash = hashlib.sha1((ua or "").encode("utf-8")).hexdigest()[:12]
    return f"{drive}|{cloud_path}|{ua_hash}"


class DirectUrlCache:
    def __init__(self, db: Database, default_expire: float = 1800.0) -> None:
        self.db = db
        self.default_expire = float(default_expire)
        self._inflight: dict[str, asyncio.Task] = {}
        self._lock = asyncio.Lock()
        # 预热标记：由播放预热写入的缓存键集合（内存态；命中消费一次后清除，
        # 进程重启后标记丢失但缓存条目仍在，仅影响 prefetch_hit 统计）。
        self._prefetched: set[str] = set()

    def mark_prefetched(self, drive: str, cloud_path: str, ua: str) -> None:
        self._prefetched.add(cache_key(drive, cloud_path, ua))

    def consume_prefetched(self, drive: str, cloud_path: str, ua: str) -> bool:
        """该键是否为预热写入（命中即消费标记，重复播放不再重复计数）。"""
        key = cache_key(drive, cloud_path, ua)
        if key in self._prefetched:
            self._prefetched.discard(key)
            return True
        return False

    def get(self, drive: str, cloud_path: str, ua: str) -> str | None:
        row = self.db.redia_cache_get(cache_key(drive, cloud_path, ua))
        if not row:
            return None
        if float(row.get("expires_at") or 0) <= time.time():
            self.db.redia_cache_delete(str(row["cache_key"]))
            return None
        url = str(row.get("url") or "")
        return url or None

    def set(self, drive: str, cloud_path: str, ua: str, direct: DirectUrl) -> None:
        ttl = self.default_expire
        if direct.ttl_seconds is not None:
            ttl = min(ttl, float(direct.ttl_seconds))
        if ttl <= 0:
            return
        self.db.redia_cache_set(cache_key(drive, cloud_path, ua), drive, cloud_path,
                          direct.url, ua, time.time() + ttl)

    async def get_or_fetch(
        self, drive: str, cloud_path: str, ua: str,
        fetch: Callable[[], Awaitable[DirectUrl]],
    ) -> tuple[str, bool]:
        """取直链：命中缓存返回 (url, True)；未命中合并并发后取链。

        同一缓存键的并发请求只执行一次 ``fetch``，其余等待同一结果；
        fetch 抛错时全部等待者收到同一异常，且不写缓存。
        """
        cached = self.get(drive, cloud_path, ua)
        if cached:
            return cached, True
        key = cache_key(drive, cloud_path, ua)
        async with self._lock:
            task = self._inflight.get(key)
            if task is None:
                task = asyncio.ensure_future(self._fetch_and_store(drive, cloud_path, ua, fetch))
                self._inflight[key] = task
        try:
            url = await task
            return url, False
        finally:
            async with self._lock:
                if self._inflight.get(key) is task and task.done():
                    self._inflight.pop(key, None)

    async def _fetch_and_store(
        self, drive: str, cloud_path: str, ua: str,
        fetch: Callable[[], Awaitable[DirectUrl]],
    ) -> str:
        direct = await fetch()
        self.set(drive, cloud_path, ua, direct)
        # 正常取链写入后不再是「预热条目」（预热路径在取链完成后单独标记）
        self._prefetched.discard(cache_key(drive, cloud_path, ua))
        return direct.url
