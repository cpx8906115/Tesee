"""网盘客户端基类：统一的路径解析与直链获取接口。

播放链路只依赖本模块的契约：

- ``resolve(cloud_path)``：把云盘内路径（如 ``媒体/电影/x.mkv``）解析为
  :class:`FileRef`；找不到抛 :class:`DriveError`（kind=not_found）。
- ``direct_url(ref, ua)``：取可 302 的下载直链；``ua`` 为取链时使用的
  User-Agent（115 直链通常绑定取链 UA，见 DESIGN 的 UA 策略）。
- ``check_login()`` / ``list_root()``：账号页测试连接用。

纪律：凭据只经 SettingsStore 加密存取，永不打印、永不进异常文本；
请求串行 + 最小间隔限速（默认 0.35 秒）。
"""

from __future__ import annotations

import asyncio
import time
from dataclasses import dataclass, field
from typing import Any, Protocol


class DriveError(Exception):
    """网盘错误。``kind``：auth / not_found / throttle / network / invalid。"""

    def __init__(self, message: str = "", kind: str = "invalid",
                 errno: Any = None) -> None:
        self.kind = kind
        self.errno = errno
        super().__init__(message or kind)


@dataclass
class FileRef:
    """云盘文件引用（直链获取所需的最小信息）。"""

    drive: str
    cloud_path: str
    file_id: str = ""
    pickcode: str = ""
    name: str = ""
    size: int = 0
    raw: dict = field(default_factory=dict)


@dataclass
class DirectUrl:
    """直链结果：URL + 建议缓存秒数（None 表示用全局配置）。"""

    url: str
    ttl_seconds: float | None = None


@dataclass
class DriveEntry:
    id: str
    name: str
    is_dir: bool = False
    size: int = 0
    pickcode: str = ""


from ...tesee.clients.common import (
    PRIORITY_BATCH,
    PRIORITY_PLAYBACK,
    PrioritySerialGate,
)

__all__ = [
    "PRIORITY_BATCH",
    "PRIORITY_PLAYBACK",
    "DirectUrl",
    "DriveClient",
    "DriveEntry",
    "DriveError",
    "FileRef",
    "SerialThrottle",
    "split_cloud_path",
]


class SerialThrottle:
    """串行 + 双通道优先级：播放请求插队、批处理防饿死、总量封顶。

    旧签名 ``run(factory)`` 兼容（默认批处理通道）；播放路径传
    ``priority=PRIORITY_PLAYBACK`` 走播放通道（间隔更短、优先放行）。
    机制见 :class:`PrioritySerialGate`。
    """

    def __init__(self, min_interval: float = 0.35,
                 playback_interval: float = 0.15) -> None:
        self.min_interval = max(0.0, float(min_interval))
        self.playback_interval = max(0.0, float(playback_interval))
        self._gate = PrioritySerialGate(
            batch_interval=self.min_interval,
            playback_interval=self.playback_interval,
        )

    async def run(self, coro_factory, priority: int = PRIORITY_BATCH):
        return await self._gate.run(coro_factory, priority)


class DriveClient(Protocol):
    name: str

    async def check_login(self) -> dict: ...
    async def list_root(self) -> list[DriveEntry]: ...
    async def resolve(self, cloud_path: str,
                      priority: int = PRIORITY_PLAYBACK) -> FileRef: ...
    async def direct_url(self, ref: FileRef, ua: str = "",
                         priority: int = PRIORITY_PLAYBACK) -> DirectUrl: ...


def split_cloud_path(cloud_path: str) -> list[str]:
    """云盘路径切段：去掉首尾斜杠与空段。"""
    return [seg for seg in str(cloud_path or "").replace("\\", "/").split("/") if seg]


_priority_support_cache: dict[int, tuple[Any, bool]] = {}


def accepts_priority(fn: Any) -> bool:
    """目标可调用对象是否接受 ``priority`` 关键字（测试替身兼容）。

    缓存以底层函数对象为键并强引用之：绑定方法每次属性访问都
    新建对象，只按 id 缓存会在对象回收后 id 复用而误判。
    """
    target = getattr(fn, "__func__", fn)
    key = id(target)
    cached = _priority_support_cache.get(key)
    if cached is not None and cached[0] is target:
        return cached[1]
    import inspect

    try:
        params = inspect.signature(fn).parameters
        ok = "priority" in params or any(
            p.kind is inspect.Parameter.VAR_KEYWORD for p in params.values())
    except (TypeError, ValueError):
        ok = False
    _priority_support_cache[key] = (target, ok)
    return ok


async def call_with_priority(fn: Any, *args: Any,
                             priority: int = PRIORITY_PLAYBACK,
                             **kwargs: Any) -> Any:
    """调用异步函数：其签名支持 priority 时透传，否则不传（替身兼容）。"""
    if accepts_priority(fn):
        return await fn(*args, priority=priority, **kwargs)
    return await fn(*args, **kwargs)
