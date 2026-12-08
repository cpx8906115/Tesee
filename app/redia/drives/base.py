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


class SerialThrottle:
    """串行 + 最小间隔：所有网盘请求排队执行，相邻请求至少间隔 N 秒。"""

    def __init__(self, min_interval: float = 0.35) -> None:
        self.min_interval = max(0.0, float(min_interval))
        self._lock = asyncio.Lock()
        self._last = 0.0

    async def run(self, coro_factory):
        async with self._lock:
            now = time.monotonic()
            wait = self._last + self.min_interval - now
            if wait > 0:
                await asyncio.sleep(wait)
            try:
                return await coro_factory()
            finally:
                self._last = time.monotonic()


class DriveClient(Protocol):
    name: str

    async def check_login(self) -> dict: ...
    async def list_root(self) -> list[DriveEntry]: ...
    async def resolve(self, cloud_path: str) -> FileRef: ...
    async def direct_url(self, ref: FileRef, ua: str = "") -> DirectUrl: ...


def split_cloud_path(cloud_path: str) -> list[str]:
    """云盘路径切段：去掉首尾斜杠与空段。"""
    return [seg for seg in str(cloud_path or "").replace("\\", "/").split("/") if seg]
