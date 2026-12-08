"""共享 httpx.AsyncClient 连接池（按事件循环分开存放）。

背景：多个客户端（TMDB / Emby / 指标抓取）此前每次请求新建
``httpx.AsyncClient``，TCP/TLS 握手无法复用。httpx 的连接池与事件
循环绑定，跨 loop 复用会报错，故按 ``(name, loop_id)`` 分开存放，
与 status/system_status 中防击穿锁的既有模式一致。

keep-alive：httpx 默认开启（Limits 默认 max_keepalive_connections=20）；
这里显式给出保守上限（NAS 低 CPU 场景连接数不宜过大），并设
keepalive_expiry 让空闲连接及时回收。
"""

from __future__ import annotations

import asyncio
import threading
from typing import Any

import httpx

SHARED_LIMITS = httpx.Limits(
    max_connections=10,
    max_keepalive_connections=5,
    keepalive_expiry=30.0,
)

_MAX_ENTRIES = 32
_clients: dict[tuple[str, int], httpx.AsyncClient] = {}
_lock = threading.Lock()


def get_shared_client(name: str, **kwargs: Any) -> httpx.AsyncClient:
    """取当前事件循环下名为 ``name`` 的共享客户端（不存在则创建）。

    ``kwargs`` 只在首次创建时生效（timeout/transport 等）；调用方需要
    不同超时时应在单次请求上用 ``timeout=`` 覆盖，而不是新建客户端。
    """
    loop_id = id(asyncio.get_running_loop())
    key = (str(name), loop_id)
    with _lock:
        client = _clients.get(key)
        if client is not None and not client.is_closed:
            return client
        if len(_clients) >= _MAX_ENTRIES:
            # 旧 loop 的客户端已无法安全关闭（loop 可能已销毁），
            # 直接丢弃引用防无限累积；其连接由进程退出/超时回收。
            _clients.clear()
        kwargs.setdefault("limits", SHARED_LIMITS)
        client = httpx.AsyncClient(**kwargs)
        _clients[key] = client
        return client


async def aclose_shared_clients() -> None:
    """关闭当前 loop 下的全部共享客户端（测试清理用）。"""
    loop_id = id(asyncio.get_running_loop())
    with _lock:
        mine = [c for (n, lid), c in list(_clients.items()) if lid == loop_id]
        for key in [k for k in _clients if k[1] == loop_id]:
            _clients.pop(key, None)
    for client in mine:
        try:
            await client.aclose()
        except Exception:
            pass


def clear_shared_clients() -> None:
    """丢弃全部共享客户端引用（不关闭；测试隔离用）。"""
    with _lock:
        _clients.clear()
