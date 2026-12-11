"""直链缓存：DB 落库（管理页可查看/清理）+ 同文件并发请求合并。

缓存键含 UA：115 直链与取链 UA 绑定，不同 UA 必须分别缓存
（键 = drive + 云盘路径 + UA 哈希）。光鸭直链不绑 UA（取链接口
不传客户端 UA、签名链与 UA 无关，ffprobe 以不同 UA 读链成功），
光鸭键去 UA 化，预热/探测/不同播放器共用同一条缓存。过期取
链路有效期与全局配置 ``url_cache_expire``（默认 86400 秒）的
较小值（网盘 TTL 已预留 300 秒余量；115 链实测有效期约 17 天，
光鸭链仅约 15 分钟，靠预热刷新续命）；链路无明确有效期时
默认缓存 1200 秒，避免把未知有效期的直链缓存过久。

内存 L1：取链完成后先同步写入 L1 再异步落库，消除「取链已
完成、DB 写未落地」窗口内并发请求重复取链的竞态；DB 行存在
时以 DB 为准（管理页清理/过期判定即时生效），DB 读失败时
回退 L1。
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
#: 直链不绑 UA 的网盘：缓存键不含 UA，各客户端共用同一条。
UA_FREE_DRIVES = frozenset({"guangya"})


def cache_key(drive: str, cloud_path: str, ua: str) -> str:
    if drive in UA_FREE_DRIVES:
        ua_hash = hashlib.sha1(b"").hexdigest()[:12]
    else:
        ua_hash = hashlib.sha1((ua or "").encode("utf-8")).hexdigest()[:12]
    return f"{drive}|{cloud_path}|{ua_hash}"


class DirectUrlCache:
    def __init__(self, db: Database, default_expire: float = 86400.0) -> None:
        self.db = db
        self.default_expire = float(default_expire)
        self._inflight: dict[str, asyncio.Task] = {}
        self._lock = asyncio.Lock()
        # 预热标记：由播放预热写入的缓存键集合（内存态；命中消费一次后清除，
        # 进程重启后标记丢失但缓存条目仍在，仅影响 prefetch_hit 统计）。
        self._prefetched: set[str] = set()
        # 预热发起的在途取链键：播放请求合并进预热取链时记为预热命中，
        # 否则 PlaybackInfo 预热与 stream 几乎同时到达时永远计未命中。
        self._prefetch_inflight: set[str] = set()
        self._prefetch_joined: set[str] = set()
        # 内存 L1：key -> (url, expires_at)，取链完成即同步写入。
        self._l1: dict[str, tuple[str, float]] = {}

    # -- 预热标记 --------------------------------------------------------
    def mark_prefetched(self, drive: str, cloud_path: str, ua: str) -> None:
        self._prefetched.add(cache_key(drive, cloud_path, ua))

    def is_prefetched(self, drive: str, cloud_path: str, ua: str) -> bool:
        return cache_key(drive, cloud_path, ua) in self._prefetched

    def consume_prefetched(self, drive: str, cloud_path: str, ua: str) -> bool:
        """该键是否为预热写入（命中即消费标记，重复播放不再重复计数）。

        合并进预热在途取链的播放同样计预热命中（预热确实为它
        提前发起了取链，只是取链尚未完成时 stream 已到达）。
        """
        key = cache_key(drive, cloud_path, ua)
        joined = key in self._prefetch_joined
        self._prefetch_joined.discard(key)
        if key in self._prefetched:
            self._prefetched.discard(key)
            return True
        return joined

    # -- TTL -------------------------------------------------------------
    def _ttl_for(self, direct: DirectUrl) -> float:
        link_ttl = (float(direct.ttl_seconds)
                    if direct.ttl_seconds is not None
                    else UNKNOWN_TTL_DEFAULT)
        return min(link_ttl, self.default_expire)

    def ttl_remaining(self, drive: str, cloud_path: str, ua: str) -> float | None:
        """缓存条目剩余秒数（无条目/已过期返回 None），供预热刷新排程。"""
        key = cache_key(drive, cloud_path, ua)
        now = time.time()
        l1 = self._l1.get(key)
        if l1 is not None and l1[1] > now:
            return l1[1] - now
        try:
            row = self.db.url_cache_get(key)
        except Exception:
            return None
        if not row:
            return None
        remaining = float(row.get("expires_at") or 0) - now
        return remaining if remaining > 0 else None

    def expire_entry(self, drive: str, cloud_path: str, ua: str) -> None:
        """主动失效一条缓存（预热刷新续命前调用，强制重新取链）。"""
        key = cache_key(drive, cloud_path, ua)
        self._l1.pop(key, None)
        try:
            self.db.url_cache_delete(key)
        except Exception:
            pass

    # -- 读写 ------------------------------------------------------------
    def get(self, drive: str, cloud_path: str, ua: str) -> str | None:
        key = cache_key(drive, cloud_path, ua)
        now = time.time()
        l1 = self._l1.get(key)
        l1_url = l1[0] if l1 is not None and l1[1] > now else None
        if l1 is not None and l1_url is None:
            self._l1.pop(key, None)
        try:
            row = self.db.url_cache_get(key)
        except Exception:
            # 缓存读失败（如写库高峰锁等待）回退 L1，不拖慢播放
            return l1_url
        if not row:
            # DB 无行但 L1 有：取链刚完成、落库尚在途，直接用 L1
            return l1_url
        if float(row.get("expires_at") or 0) <= now:
            self._l1.pop(key, None)
            try:
                self.db.url_cache_delete(str(row["cache_key"]))
            except Exception:
                pass
            return None
        url = str(row.get("url") or "")
        if url:
            self._l1[key] = (url, float(row.get("expires_at") or 0))
        return url or None

    def set(self, drive: str, cloud_path: str, ua: str, direct: DirectUrl) -> None:
        ttl = self._ttl_for(direct)
        if ttl <= 0:
            return
        expires_at = time.time() + ttl
        self._l1[cache_key(drive, cloud_path, ua)] = (direct.url, expires_at)
        self.db.url_cache_set(cache_key(drive, cloud_path, ua), drive, cloud_path,
                          direct.url, ua, expires_at)

    async def get_or_fetch(
        self, drive: str, cloud_path: str, ua: str,
        fetch: Callable[[], Awaitable[DirectUrl]],
        timeout: float | None = DEFAULT_FETCH_TIMEOUT,
        prefetch: bool = False,
    ) -> tuple[str, bool]:
        """取直链：命中缓存返回 (url, True)；未命中合并并发后取链。

        同一缓存键的并发请求只执行一次 ``fetch``（single-flight），
        其余等待同一结果；fetch 抛错时全部等待者收到同一异常，
        且不写缓存。等待超过 ``timeout`` 秒抛 DriveError(network)，
        但底层取链任务不被取消（shield）：它完成后仍写入缓存，
        下一次请求可直接命中。

        ``prefetch=True`` 表示本次取链由预热发起：后续播放请求
        合并进该在途任务时按命中计（且可被 consume_prefetched
        识别为预热命中），因为取链已由预热提前启动。
        """
        cached = self.get(drive, cloud_path, ua)
        if cached:
            return cached, True
        key = cache_key(drive, cloud_path, ua)
        joined_prefetch = False
        async with self._lock:
            task = self._inflight.get(key)
            if task is None:
                task = asyncio.ensure_future(self._fetch_and_store(drive, cloud_path, ua, fetch))
                # 超时后任务仍在后台跑：完成时取走异常，避免
                # "exception never retrieved" 警告（结果已由等待者处理）。
                task.add_done_callback(
                    lambda t: t.exception() if not t.cancelled() else None)
                self._inflight[key] = task
                if prefetch:
                    self._prefetch_inflight.add(key)
            elif not prefetch and key in self._prefetch_inflight:
                joined_prefetch = True
                self._prefetch_joined.add(key)
        effective_timeout = (
            DEFAULT_FETCH_TIMEOUT if timeout is None else float(timeout))
        try:
            if effective_timeout > 0:
                url = await asyncio.wait_for(
                    asyncio.shield(task), effective_timeout)
            else:
                url = await task
            return url, joined_prefetch
        except asyncio.TimeoutError:
            raise DriveError(
                f"直链解析超时（{effective_timeout:.0f} 秒）",
                kind="network") from None
        finally:
            async with self._lock:
                if self._inflight.get(key) is task and task.done():
                    self._inflight.pop(key, None)
                    self._prefetch_inflight.discard(key)

    async def _fetch_and_store(
        self, drive: str, cloud_path: str, ua: str,
        fetch: Callable[[], Awaitable[DirectUrl]],
    ) -> str:
        direct = await fetch()
        # 先同步写 L1 关闭落库窗口竞态，再后台线程落库
        # （同步 DB 写在写库高峰会锁等数十秒，失败静默，
        # L1 仍可服务本进程内后续请求）。
        ttl = self._ttl_for(direct)
        if ttl > 0:
            self._l1[cache_key(drive, cloud_path, ua)] = (
                direct.url, time.time() + ttl)

        async def _store() -> None:
            try:
                await asyncio.to_thread(self.set, drive, cloud_path, ua, direct)
            except Exception:
                pass

        asyncio.ensure_future(_store())
        # 正常取链写入后不再是「预热条目」（预热路径在取链完成后单独标记）
        self._prefetched.discard(cache_key(drive, cloud_path, ua))
        return direct.url
