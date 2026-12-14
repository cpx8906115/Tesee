"""Tesee 融入运行时：装配客户端/引擎/调度，并以独立线程跑 asyncio 循环。

MyMedia 主进程是同步线程模型（watcher/rapid 调度线程），Tesee 引擎
是 asyncio 风格。本模块起一个专属线程跑事件循环：

- ``TeseeRuntime(db, settings)`` 构造全部客户端与引擎；
- ``start()`` / ``stop()`` 管理线程与 Scheduler 生命周期；
- ``run_job_now(name)`` 供 Web 层同步触发（subs/radar/checkin）；
- ``run_coro(coro)`` 供 Web 层调用任意引擎/客户端协程（带超时）。

门控语义不在此层改动：auto_unlock 与解锁上限的判定全部在
``engine.subs`` 内，与 Tesee 原实现一致。
"""

from __future__ import annotations

import asyncio
import logging
import threading
from typing import Any

from .clients.emby import EmbyClient
from .clients.guangya import GuangyaClient
from .clients.hdhaven import HDHavenClient
from .clients.jying import JyingClient
from .clients.p115 import P115Client
from .clients.p123 import P123Client
from .clients.radar import RadarClient
from .clients.re0 import Re0Client
from .clients.tg import BotRunner, TelegramClient
from .clients.tmdb import TMDBClient
from .engine.checkin import CheckinEngine
from .engine.subs import SubsEngine
from .engine.transfer import TransferEngine
from .scheduler import Scheduler

log = logging.getLogger("mymedia.tesee.runtime")


class TeseeRuntime:
    """Tesee 子系统的运行时句柄（挂在 ``app.state.tesee``）。"""

    def __init__(self, db: Any, settings: Any, license_manager: Any = None) -> None:
        self.db = db
        self.settings = settings
        self.license_manager = license_manager
        self._seed_default_rules()
        self.clients: dict[str, Any] = {
            "hdhaven": HDHavenClient(settings),
            "re0": Re0Client(settings),
            "jying": JyingClient(settings),
            "guangya": GuangyaClient(settings),
            "p115": P115Client(settings),
            "p123": P123Client(settings),
            "radar": RadarClient(settings),
            "tmdb": TMDBClient(settings),
            "emby": EmbyClient(settings),
            "tg": TelegramClient(settings),
        }
        tg_client = self.clients["tg"]
        notify = getattr(tg_client, "send_message", None)
        self.transfer_engine = TransferEngine(
            db, settings, clients=self.clients, notify=notify,
            license_manager=license_manager)
        from ..hdhaven_direct import HDHavenDirectService

        self.hdhaven_direct = HDHavenDirectService(
            db, settings, hdhaven_client=self.clients["hdhaven"],
            transfer_engine=self.transfer_engine)
        from ..re0_direct import Re0DirectService

        self.re0_direct = Re0DirectService(
            db, settings, re0_client=self.clients["re0"],
            transfer_engine=self.transfer_engine)
        self.subs_engine = SubsEngine(
            db, settings, clients=self.clients,
            transfer_engine=self.transfer_engine, notify=notify,
            license_manager=license_manager,
        )
        self.checkin_engine = CheckinEngine(
            db, settings, clients=self.clients, notify=notify,
            license_manager=license_manager)
        self.bot_runner = BotRunner(
            settings=settings, db=db, tg_client=tg_client,
            subs_engine=self.subs_engine, checkin_engine=self.checkin_engine,
            transfer_engine=self.transfer_engine,
        )
        from ..pt.engine import PtCheckinEngine, PtSubsEngine

        self.pt_engine = PtSubsEngine(
            db, settings, tmdb_client=self.clients.get("tmdb"))
        self.pt_checkin_engine = PtCheckinEngine(db, settings)
        self.scheduler = Scheduler(
            db, settings, self.subs_engine, self.checkin_engine,
            tg_runner=self.bot_runner, license_manager=license_manager,
            pt_engine=self.pt_engine, pt_checkin_engine=self.pt_checkin_engine,
        )
        self._loop: asyncio.AbstractEventLoop | None = None
        self._thread: threading.Thread | None = None
        self._ready = threading.Event()

    # -- 默认规则（全新安装时种入，与 Tesee 原 db.init 一致） ----------------
    def _seed_default_rules(self) -> None:
        try:
            row = self.db.query_one("SELECT COUNT(*) AS c FROM tesee_sub_rules")
            if row and int(row["c"]) == 0:
                for name, sort, media_type, target_res in (
                    ("电影规则", 1, "movie", ""),
                    ("剧集规则", 2, "tv", "1080p"),
                ):
                    self.db.execute(
                        "INSERT INTO tesee_sub_rules "
                        "(name, sort, enabled, media_type, pans, auto_unlock, "
                        " auto_transfer, target_res) VALUES (?, ?, 1, ?, 'guangya', 1, 1, ?)",
                        (name, sort, media_type, target_res),
                    )
        except Exception:
            log.exception("种入默认规则失败")

    # -- 生命周期 ---------------------------------------------------------
    def start(self) -> None:
        if self._thread is not None and self._thread.is_alive():
            return
        self._ready.clear()
        self._thread = threading.Thread(
            target=self._thread_main, name="tesee-scheduler", daemon=True)
        self._thread.start()
        self._ready.wait(timeout=10)

    def _thread_main(self) -> None:
        loop = asyncio.new_event_loop()
        self._loop = loop
        asyncio.set_event_loop(loop)
        try:
            loop.run_until_complete(self.scheduler.start())
        except Exception:
            log.exception("Tesee 调度器启动失败")
        self._ready.set()
        try:
            loop.run_forever()
        finally:
            try:
                loop.run_until_complete(self.scheduler.stop())
            except Exception:
                log.exception("Tesee 调度器停止失败")
            loop.close()

    def stop(self) -> None:
        loop = self._loop
        if loop is not None and loop.is_running():
            loop.call_soon_threadsafe(loop.stop)
        if self._thread is not None:
            self._thread.join(timeout=10)
            self._thread = None
        self._loop = None

    # -- 同步桥 -----------------------------------------------------------
    def run_coro(self, coro: Any, timeout: float = 120.0) -> Any:
        """在调度线程的事件循环里跑协程并等结果（Web 层用）。

        超时必须真正取消协程并等待取消清理完成才抛 TimeoutError：
        只放弃等待会让原任务继续在后台搜索/解锁/转存，UI 报失败后
        用户重试便与原任务重叠。取消完成后才返回，重试是干净的。"""
        loop = self._loop
        if loop is None or not loop.is_running():
            # 调度未启动时用临时循环执行（测试/手动触发兜底）；
            # wait_for 同样在超时后取消协程并等清理完成。
            if timeout is None:
                return asyncio.run(coro)
            return asyncio.run(asyncio.wait_for(coro, timeout=timeout))
        # 包装一层记录真实完成时刻：run_coroutine_threadsafe 的
        # concurrent future 一旦 cancel() 成功，result() 立即抛
        # CancelledError，并不等内层任务清理完——不能拿它当
        # 「取消完成」的证据。done 事件在协程 finally 后才置位。
        done = threading.Event()
        holder: dict[str, Any] = {}

        async def _runner():
            try:
                holder["result"] = await coro
                return holder["result"]
            except BaseException as exc:  # noqa: BLE001 - 记录后原样上抛
                holder["error"] = exc
                raise
            finally:
                done.set()

        future = asyncio.run_coroutine_threadsafe(_runner(), loop)
        try:
            return future.result(timeout=timeout)
        except TimeoutError:
            if future.done() and done.is_set():
                raise  # 协程自身抛的 TimeoutError，原样上抛
            future.cancel()
            # 等取消真正完成（finally 清理跑完）再报超时；循环已停
            # 则取消无从完成，不无限等。
            while not done.wait(timeout=0.05):
                if not loop.is_running():
                    break
            if "result" in holder:
                # 协程吞掉取消并正常完成，如实给结果
                return holder["result"]
            error = holder.get("error")
            if error is not None and not isinstance(
                    error, asyncio.CancelledError):
                raise error
            raise TimeoutError(
                f"操作超时（{timeout} 秒），已取消") from None

    def run_job_now(self, name: str, timeout: float = 300.0) -> Any:
        return self.run_coro(self.scheduler.run_job_now(name), timeout=timeout)


def build_runtime(db: Any, settings: Any, license_manager: Any = None) -> TeseeRuntime:
    return TeseeRuntime(db, settings, license_manager=license_manager)
