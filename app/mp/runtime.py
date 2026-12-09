"""MP 后台调度线程：下载完成监控 + 字幕每日自动补全。

由主应用 lifespan 在 start_watcher 时启动（与 sync/rapid 调度线程同级）。
每轮现建客户端（读最新设置），单轮失败只记日志不退出线程。
"""

from __future__ import annotations

import asyncio
import logging
import threading
from datetime import datetime
from typing import Any

from .common import sget, sget_bool, sget_int, sset
from .downloads import run_archive_monitor
from .emby import EmbyClient
from .qbittorrent import QBittorrentClient
from .subtitles import make_provider, run_auto_fill

log = logging.getLogger("mymedia.mp.runtime")


class MPRuntime:
    def __init__(self, db: Any, settings: Any, license_manager: Any = None) -> None:
        self.db = db
        self.settings = settings
        self.license_manager = license_manager
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None
        self._last_qb_run = 0.0

    def start(self) -> None:
        if self._thread is not None and self._thread.is_alive():
            return
        self._stop.clear()
        self._thread = threading.Thread(target=self._loop, name="mp-scheduler", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        if self._thread is not None:
            self._thread.join(timeout=10)
            self._thread = None

    def _loop(self) -> None:
        while not self._stop.is_set():
            try:
                asyncio.run(self._cycle())
            except Exception:
                log.exception("MP 调度周期失败")
            self._stop.wait(30)

    async def _cycle(self) -> None:
        import time

        # 授权门控：mp 功能位未开通时整轮跳过
        if self.license_manager is not None and not self.license_manager.feature_allowed("mp"):
            return

        now = time.monotonic()
        qb_interval = max(30, sget_int(self.settings, "qb_poll_interval_sec", 60))
        if sget_bool(self.settings, "qb_archive_enabled", False) and now - self._last_qb_run >= qb_interval:
            self._last_qb_run = now
            qb = QBittorrentClient.from_settings(self.settings)
            try:
                summary = await run_archive_monitor(self.db, self.settings, qb)
                log.info("下载归档监控：%s", summary)
            finally:
                await qb.aclose()
        if sget_bool(self.settings, "subtitle_auto_enabled", False):
            today = datetime.now().date().isoformat()
            last = sget(self.settings, "mp_subtitle_last_auto_date", "")
            auto_hour = sget_int(self.settings, "subtitle_auto_hour", 3)
            if last != today and datetime.now().hour >= auto_hour:
                emby = EmbyClient.from_settings(self.settings)
                provider = make_provider(self.settings)
                summary = await run_auto_fill(self.db, self.settings, provider, emby)
                sset(self.settings, "mp_subtitle_last_auto_date", today)
                log.info("字幕每日补全：%s", summary)


def build_runtime(db: Any, settings: Any, license_manager: Any = None) -> MPRuntime:
    return MPRuntime(db, settings, license_manager=license_manager)
