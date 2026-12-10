"""Emby 条目查询短缓存（播放解析 redia 与标注 mp 共用）。

- TTL 60 秒内存缓存：同一条目在窗口内重复查询（播放连点、榜单标注
  反复扫库）只发一次 Emby 请求。
- 缓存键含 ``base_url + item_id + fields``：不同字段集互不复用，
  避免拿到缺字段的条目。
- 并发合并：同键并发未命中只执行一次 fetch，其余等待同一结果；
  fetch 抛错时全部等待者收到同一异常且不写缓存。
- 返回深拷贝，调用方对条目 dict 的任何修改都不会污染缓存。

条目变更风险（已知取舍）：60 秒窗口内条目的 Path/MediaSources 若被
替换（文件被覆盖、STRM 被重写、Emby 重新刮削），缓存可能返回旧路径。
播放链路失败时本就有代理回退，标注最迟 60 秒后刷新；条目刷新
（refresh_item）会主动失效对应条目与 tmdb 索引。
"""

from __future__ import annotations

import asyncio
import copy
import threading
import time
from typing import Any, Awaitable, Callable

EMBY_ITEM_CACHE_TTL = 60.0
_MAX_ENTRIES = 1024


def normalize_fields(fields: str) -> str:
    """字段集规范化：去空格、去重、排序，使等价字段集命中同一键。"""
    parts = sorted({p.strip() for p in str(fields or "").split(",") if p.strip()})
    return ",".join(parts)


def item_cache_key(base_url: str, item_id: str, fields: str) -> tuple[str, str, str]:
    return (str(base_url or "").rstrip("/"), str(item_id), normalize_fields(fields))


class EmbyItemCache:
    """60 秒 TTL 条目缓存 + 同键并发合并。时钟可注入（测试用）。"""

    def __init__(self, ttl: float = EMBY_ITEM_CACHE_TTL,
                 clock: Callable[[], float] = time.monotonic) -> None:
        self.ttl = float(ttl)
        self._clock = clock
        self._store: dict[Any, tuple[float, Any]] = {}
        self._store_lock = threading.Lock()
        # inflight 按事件循环分开存放：Task 与 loop 绑定，跨 loop 不可复用。
        self._inflight: dict[tuple[int, Any], asyncio.Task] = {}
        self._inflight_lock = threading.Lock()

    # -- 基础读写 -------------------------------------------------------
    def get(self, key: Any) -> Any | None:
        now = self._clock()
        with self._store_lock:
            entry = self._store.get(key)
            if entry is None:
                return None
            expires_at, value = entry
            if now >= expires_at:
                self._store.pop(key, None)
                return None
            return copy.deepcopy(value)

    def put(self, key: Any, value: Any) -> None:
        with self._store_lock:
            if len(self._store) >= _MAX_ENTRIES:
                now = self._clock()
                for stale in [k for k, (exp, _v) in self._store.items() if now >= exp]:
                    self._store.pop(stale, None)
                if len(self._store) >= _MAX_ENTRIES:
                    self._store.clear()
            self._store[key] = (self._clock() + self.ttl, copy.deepcopy(value))

    def invalidate(self, key: Any = None, *, base_url: str = "",
                   item_id: str = "") -> None:
        """失效：给 key 精确失效；给 item_id 失效该条目全部字段集；
        都不给则清空全部。"""
        with self._store_lock:
            if key is not None:
                self._store.pop(key, None)
                return
            if item_id:
                base = str(base_url or "").rstrip("/")
                for stale in [k for k in self._store
                              if isinstance(k, tuple) and len(k) >= 2
                              and k[1] == str(item_id)
                              and (not base or k[0] == base)]:
                    self._store.pop(stale, None)
                return
            self._store.clear()

    def clear(self) -> None:
        with self._store_lock:
            self._store.clear()
        with self._inflight_lock:
            self._inflight.clear()

    # -- 并发合并 -------------------------------------------------------
    async def get_or_fetch(self, key: Any,
                           fetch: Callable[[], Awaitable[Any]]) -> Any:
        """命中返回缓存；未命中合并同键并发，只执行一次 fetch。"""
        cached = self.get(key)
        if cached is not None:
            return cached
        loop_id = id(asyncio.get_running_loop())
        inflight_key = (loop_id, key)
        with self._inflight_lock:
            task = self._inflight.get(inflight_key)
            if task is None:
                task = asyncio.ensure_future(self._fetch_and_store(key, fetch))
                self._inflight[inflight_key] = task
        try:
            result = await task
            return copy.deepcopy(result)
        finally:
            with self._inflight_lock:
                if self._inflight.get(inflight_key) is task and task.done():
                    self._inflight.pop(inflight_key, None)

    async def _fetch_and_store(self, key: Any,
                               fetch: Callable[[], Awaitable[Any]]) -> Any:
        result = await fetch()
        if result is not None:
            self.put(key, result)
        return result


#: 进程级共享实例：redia 播放与 mp 标注共用同一份 60 秒缓存。
shared_item_cache = EmbyItemCache()


def clear_shared_item_cache() -> None:
    shared_item_cache.clear()
