"""直链缓存：DB 落库（管理页可查看/清理）+ 同文件并发请求合并。

缓存键含 UA：115 直链与取链 UA 绑定，不同 UA 必须分别缓存
（键 = drive + 云盘路径 + UA 哈希）。过期取链路有效期与全局配置
``url_cache_expire``（默认 1800 秒）的较小值（网盘 TTL 已预留
300 秒余量）；链路无明确有效期时默认缓存 1200 秒，避免把未知
有效期的直链缓存过久。
"""

from __future__ import annotations

import asyncio
import hashlib
import time
from typing import Awaitable, Callable

from ..db import Database
from .drives.base import DirectUrl, DriveError

#: 链路无明确有效期时的默认缓存秒数（20 分钟）。
UNKNOWN_TTL_DEFAULT = 1200.0
#: 冷解析默认超时（秒）：光鸭大目录逐段解析在限流下可达 70s+，
#: 25s 会误杀冷起播（CD2 撤除后无挂载兜底）；90s 内完成即可，
#: 完成后写入缓存，后续播放秒开，预热覆盖下一集。
DEFAULT_FETCH_TIMEOUT = 90.0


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
        try:
            row = self.db.redia_cache_get(cache_key(drive, cloud_path, ua))
        except Exception:
            # 缓存读失败（如写库高峰锁等待）按未命中处理，不拖慢播放
            return None
        if not row:
            return None
        if float(row.get("expires_at") or 0) <= time.time():
            try:
                self.db.redia_cache_delete(str(row["cache_key"]))
            except Exception:
                pass
            return None
        url = str(row.get("url") or "")
        return url or None

    def set(self, drive: str, cloud_path: str, ua: str, direct: DirectUrl) -> None:
        # TTL = min(链路有效期, 全局上限)；链路有效期未知时默认 20 分钟。
        link_ttl = (float(direct.ttl_seconds)
                    if direct.ttl_seconds is not None
                    else UNKNOWN_TTL_DEFAULT)
        ttl = min(link_ttl, self.default_expire)
        if ttl <= 0:
            return
        self.db.redia_cache_set(cache_key(drive, cloud_path, ua), drive, cloud_path,
                          direct.url, ua, time.time() + ttl)

    async def get_or_fetch(
        self, drive: str, cloud_path: str, ua: str,
        fetch: Callable[[], Awaitable[DirectUrl]],
        timeout: float | None = DEFAULT_FETCH_TIMEOUT,
    ) -> tuple[str, bool]:
        """取直链：命中缓存返回 (url, True)；未命中合并并发后取链。

        同一缓存键的并发请求只执行一次 ``fetch``（single-flight），
        其余等待同一结果；fetch 抛错时全部等待者收到同一异常，
        且不写缓存。等待超过 ``timeout`` 秒抛 DriveError(network)，
        但底层取链任务不被取消（shield）：它完成后仍写入缓存，
        下一次请求可直接命中。
        """
        cached = self.get(drive, cloud_path, ua)
        if cached:
            return cached, True
        key = cache_key(drive, cloud_path, ua)
        async with self._lock:
            task = self._inflight.get(key)
            if task is None:
                task = asyncio.ensure_future(self._fetch_and_store(drive, cloud_path, ua, fetch))
                # 超时后任务仍在后台跑：完成时取走异常，避免
                # "exception never retrieved" 警告（结果已由等待者处理）。
                task.add_done_callback(
                    lambda t: t.exception() if not t.cancelled() else None)
                self._inflight[key] = task
        effective_timeout = (
            DEFAULT_FETCH_TIMEOUT if timeout is None else float(timeout))
        try:
            if effective_timeout > 0:
                url = await asyncio.wait_for(
                    asyncio.shield(task), effective_timeout)
            else:
                url = await task
            return url, False
        except asyncio.TimeoutError:
            raise DriveError(
                f"直链解析超时（{effective_timeout:.0f} 秒）",
                kind="network") from None
        finally:
            async with self._lock:
                if self._inflight.get(key) is task and task.done():
                    self._inflight.pop(key, None)

    async def _fetch_and_store(
        self, drive: str, cloud_path: str, ua: str,
        fetch: Callable[[], Awaitable[DirectUrl]],
    ) -> str:
        direct = await fetch()
        # 写缓存不阻塞播放响应：同步 DB 写在写库高峰会锁等数十秒，
        # 放后台线程执行且失败静默（下次播放重新取链即可）。
        async def _store() -> None:
            try:
                await asyncio.to_thread(self.set, drive, cloud_path, ua, direct)
            except Exception:
                pass

        asyncio.ensure_future(_store())
        # 正常取链写入后不再是「预热条目」（预热路径在取链完成后单独标记）
        self._prefetched.discard(cache_key(drive, cloud_path, ua))
        return direct.url
