"""归档触发协调：定时轮询 / 手动运行的统一入口。

触发链：

- 每任务 ``interval_minutes`` 定时轮询：到期先做廉价签名检查
  （网盘 API 列 watch 目录顶层，或挂载顶层变化/未处理文件状态），
  有变化才跑完整归档。
- 手动运行（任务页「立即扫描」/历史重试）走同一协调器等待结果。

互斥语义与媒体扫描同模式：同一任务运行中再次触发只标记 pending，
当前运行结束后补跑一次（不排队多次）。归档真实运行（非 dry_run）
产生新 STRM 后，内部触发媒体服务端对应库扫描（复用其防抖/互斥）。
"""

from __future__ import annotations

import asyncio
import logging
import time
from pathlib import Path
from typing import Any


logger = logging.getLogger("mymedia.archive_trigger")

#: 稳定性门两遍扫描的间隔：首遍登记后仍有未稳定文件时，延迟此秒数补跑。
STABILITY_RETRY_SEC = 5.0
#: 轮询调度 tick（秒）：检查哪些任务到期。
POLL_TICK_SEC = 20.0
SOURCE_POLL = "poll"
SOURCE_MANUAL = "manual"
SOURCE_LABELS = {
    SOURCE_POLL: "定时轮询",
    SOURCE_MANUAL: "手动运行",
}


def _sget(settings: Any, key: str, default: str = "") -> str:
    if settings is None:
        return default
    if isinstance(settings, dict):
        value = settings.get(key, default)
        return default if value is None else str(value)
    try:
        return str(settings.get(key, default) or "")
    except Exception:
        return default


def _truthy(value: Any, default: bool = False) -> bool:
    if value is None:
        return default
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        return value.strip().lower() in {"1", "true", "yes", "on", "y"}
    return bool(value)


def normalize_path(value: Any) -> str:
    text = str(value or "").strip().replace("\\", "/")
    if len(text) > 1:
        text = text.rstrip("/")
    return text


class ArchiveTriggerCoordinator:
    """归档任务触发协调器（app.state.archive_trigger）。

    runner: async callable(task: dict) -> list[dict]，默认 watcher.process_task。
    media_runtime_getter: callable() -> 媒体服务端 runtime 或 None。
    """

    def __init__(
        self, db: Any, settings: Any, runner: Any = None,
        license_manager: Any = None, media_runtime_getter: Any = None,
        tick_sec: float = POLL_TICK_SEC,
        stability_retry_sec: float = STABILITY_RETRY_SEC,
    ) -> None:
        self.db = db
        self.settings = settings
        self._runner = runner
        self.license_manager = license_manager
        self._media_runtime_getter = media_runtime_getter
        self.tick_sec = float(tick_sec)
        self.stability_retry_sec = float(stability_retry_sec)
        self._lock = asyncio.Lock()
        self._states: dict[int, dict] = {}
        self._run_tasks: dict[int, asyncio.Task] = {}
        self._next_due: dict[int, float] = {}
        self._signatures: dict[int, Any] = {}
        self._loop_task: asyncio.Task | None = None

    # -- 基础 ---------------------------------------------------------------
    def _archive_allowed(self) -> bool:
        manager = self.license_manager
        if manager is None:
            return True
        try:
            return bool(manager.feature_allowed("archive"))
        except Exception:
            return False

    async def _run_task(self, task: dict) -> list[dict]:
        if self._runner is not None:
            result = self._runner(task)
            if asyncio.iscoroutine(result):
                result = await result
            return list(result or [])
        from .watcher import process_task

        return await process_task(task, self.db, self.settings)

    def _state(self, task_id: int) -> dict:
        return self._states.setdefault(int(task_id), {
            "running": False, "pending": False, "pending_source": "",
            "last_source": "", "last_results": [],
        })

    # -- 触发 -----------------------------------------------------------------
    async def trigger(
        self, task_id: int, source: str = SOURCE_MANUAL,
        wait: bool = False,
    ) -> dict:
        """触发单个任务运行（互斥/pending 合并）；wait=True 等待完成。"""
        task_id = int(task_id)
        async with self._lock:
            state = self._state(task_id)
            if state["running"]:
                state["pending"] = True
                state["pending_source"] = source
                task_handle = self._run_tasks.get(task_id)
                outcome = {"task_id": task_id, "status": "pending",
                           "source": source, "results": []}
            else:
                state["running"] = True
                task_handle = asyncio.create_task(
                    self._runner_loop(task_id, source))
                self._run_tasks[task_id] = task_handle
                outcome = {"task_id": task_id, "status": "started",
                           "source": source, "results": []}
        if wait and task_handle is not None:
            try:
                await task_handle
            except asyncio.CancelledError:
                raise
            except Exception:
                pass
            outcome["status"] = "done"
            outcome["results"] = list(
                self._state(task_id).get("last_results") or [])
        return outcome

    async def _runner_loop(self, task_id: int, source: str) -> None:
        current_source = source
        try:
            while True:
                await self._run_once(task_id, current_source)
                async with self._lock:
                    state = self._state(task_id)
                    if state["pending"]:
                        state["pending"] = False
                        current_source = state["pending_source"] or current_source
                        continue
                    state["running"] = False
                    return
        except asyncio.CancelledError:
            async with self._lock:
                self._state(task_id)["running"] = False
            raise
        finally:
            if self._run_tasks.get(task_id) is asyncio.current_task():
                self._run_tasks.pop(task_id, None)

    async def _run_once(self, task_id: int, source: str) -> None:
        state = self._state(task_id)
        task = self.db.get_task(task_id)
        if task is None:
            state["last_results"] = []
            return
        # 轮询只跑 enabled 任务；手动运行不受 enabled 限制
        if source != SOURCE_MANUAL and not _truthy(
                task.get("enabled"), default=False):
            state["last_results"] = []
            return
        if not self._archive_allowed():
            logger.info("归档触发跳过（授权未开通 archive）：任务 %s", task_id)
            state["last_results"] = []
            return
        state["last_source"] = source
        try:
            self.db.set_task_trigger_info(task_id, source)
        except Exception:
            logger.debug("触发信息落库失败：%s", task_id, exc_info=True)
        try:
            results = await self._run_task(task)
            # 稳定性门两遍扫描：watcher 首见文件只登记（stable_count=0），
            # 单轮触发会扑空（转存后立即触发实测 0 候选）。首遍后仍有
            # 未稳定文件时短延迟补跑一遍；传输中文件签名变化会被重置，
            # 不会误取。补跑结果并入本轮。
            watch_dir = str(task.get("watch_dir") or "")
            try:
                unstable = self.db.unstable_file_state_count(watch_dir)
            except Exception:
                unstable = 0
            if unstable > 0:
                if self.stability_retry_sec > 0:
                    await asyncio.sleep(self.stability_retry_sec)
                results = list(results or []) + list(
                    await self._run_task(task) or [])
        except Exception:
            logger.exception("归档任务运行失败：%s", task_id)
            results = []
        state["last_results"] = list(results or [])
        self._after_run(task, state["last_results"])

    def _after_run(self, task: dict, results: list[dict]) -> None:
        """归档真实运行产生新 STRM 后触发媒体服务端对应库扫描。"""
        if _truthy(task.get("dry_run"), default=True):
            return
        successes = [
            r for r in results
            if str(r.get("status") or "") == "success"
        ]
        if not successes:
            return
        if self._media_runtime_getter is None:
            return
        try:
            runtime = self._media_runtime_getter()
        except Exception:
            runtime = None
        if runtime is None:
            return
        paths = [
            str(r.get("strm_path") or "") for r in successes
            if str(r.get("strm_path") or "")
        ]
        if not paths:
            fallback = normalize_path(
                task.get("strm_root") or task.get("target_root"))
            paths = [fallback] if fallback else []
        try:
            runtime.notify_media_updated(paths)
            logger.info("归档完成已触发媒体扫描：任务 %s，%d 条新 STRM",
                        task.get("id"), len(successes))
        except Exception:
            logger.exception("归档后触发媒体扫描失败：任务 %s", task.get("id"))

    # -- 定时轮询 ---------------------------------------------------------------
    async def _api_signature(self, task: dict) -> Any:
        """API 归档任务的轮询签名：经网盘 API 列 watch 目录顶层。

        CD2 撤除后挂载签名失效（目录为空），115/光鸭 API 任务改走
        API 列举：115 列 Tesee、光鸭列「来自：分享」，签名格式与
        挂载版一致（条目名/类型/修改时间/大小 + 未处理数）。列举
        失败返回 None（本轮跳过，下轮重试），不误触发。
        """
        watch_dir = str(task.get("watch_dir") or "")
        try:
            unprocessed = self.db.unprocessed_file_state_count(
                normalize_path(watch_dir))
        except Exception:
            unprocessed = 0
        try:
            if "115open" in watch_dir and _truthy(
                    _sget(self.settings, "archive_api_115", "1"), default=True):
                from .tesee.clients.p115 import P115Client

                client = P115Client(self.settings)
                Tesee_cid = await client.get_dir_id("Tesee")
                entries = await client.list_dir(Tesee_cid)
                sig = tuple(sorted(
                    (e.name, bool(e.is_dir), int(e.modified or 0),
                     int(e.size or 0)) for e in entries))
                return (sig, unprocessed)
            if "光鸭" in watch_dir and _truthy(
                    _sget(self.settings, "archive_api_guangya", "1"),
                    default=True):
                from .tesee.clients.guangya import GuangyaClient

                client = GuangyaClient(self.settings)
                root = await client.list_dir("")
                share = next(
                    (e for e in root if e.name == "来自：分享" and e.is_dir),
                    None)
                if share is None:
                    return ((), unprocessed)
                entries = await client.list_dir(share.id)
                sig = tuple(sorted(
                    (e.name, bool(e.is_dir), int(e.modified or 0),
                     int(e.size or 0)) for e in entries))
                return (sig, unprocessed)
        except Exception:
            logger.exception("归档轮询 API 签名失败 task=%s", task.get("id"))
            return None
        return None

    def _top_level_signature(self, watch_dir: str) -> Any:
        """watch_dir 顶层签名：条目名/类型/mtime/大小 + 未处理文件数。"""
        root = Path(str(watch_dir or ""))
        entries: list[tuple] = []
        try:
            children = sorted(root.iterdir(), key=lambda p: p.name)
        except OSError:
            return None
        for child in children:
            try:
                stat = child.stat()
                entries.append((
                    child.name, child.is_dir(),
                    int(stat.st_mtime), int(stat.st_size)))
            except OSError:
                entries.append((child.name, False, 0, 0))
        try:
            unprocessed = self.db.unprocessed_file_state_count(
                normalize_path(watch_dir))
        except Exception:
            unprocessed = 0
        return (tuple(entries), unprocessed)

    async def poll_tick(self) -> list[int]:
        """一轮轮询检查：到期且签名有变化的任务触发运行；返回触发的任务 id。"""
        triggered: list[int] = []
        now = time.monotonic()
        for task in self.db.list_tasks():
            if not _truthy(task.get("enabled"), default=False):
                continue
            try:
                interval = int(task.get("interval_minutes") or 0)
            except (TypeError, ValueError):
                interval = 0
            if interval <= 0:
                continue
            task_id = int(task["id"])
            due_at = self._next_due.get(task_id)
            if due_at is not None and now < due_at:
                continue
            self._next_due[task_id] = now + interval * 60.0
            signature = await self._api_signature(task)
            if signature is None:
                signature = self._top_level_signature(
                    str(task.get("watch_dir") or ""))
            if signature is None:
                continue
            previous = self._signatures.get(task_id)
            self._signatures[task_id] = signature
            changed = previous != signature
            has_unprocessed = bool(signature[1])
            if previous is None and not has_unprocessed:
                # 首次检查只记签名基线；有未处理文件时直接跑（稳定性流程需要）
                if not signature[0]:
                    continue
                changed = True
            if changed or has_unprocessed:
                await self.trigger(task_id, source=SOURCE_POLL)
                triggered.append(task_id)
        return triggered

    async def _poll_loop(self) -> None:
        while True:
            try:
                await self.poll_tick()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("归档轮询检查异常")
            await asyncio.sleep(self.tick_sec)

    def start(self) -> None:
        if self._loop_task is None or self._loop_task.done():
            self._loop_task = asyncio.ensure_future(self._poll_loop())

    async def stop(self) -> None:
        if self._loop_task is not None:
            self._loop_task.cancel()
            self._loop_task = None
        for task in list(self._run_tasks.values()):
            task.cancel()
        self._run_tasks.clear()

    # -- 状态（设置面板） ---------------------------------------------------------
    def status(self) -> dict:
        tasks_status: dict[str, dict] = {}
        for task in self.db.list_tasks():
            task_id = int(task["id"])
            state = self._states.get(task_id) or {}
            try:
                interval = int(task.get("interval_minutes") or 0)
            except (TypeError, ValueError):
                interval = 0
            tasks_status[str(task_id)] = {
                "name": str(task.get("name") or ""),
                "enabled": _truthy(task.get("enabled"), default=False),
                "interval_minutes": interval,
                "running": bool(state.get("running")),
                "pending": bool(state.get("pending")),
                "last_trigger_at": str(task.get("last_trigger_at") or ""),
                "last_trigger_source": str(
                    task.get("last_trigger_source") or ""),
            }
        return {"tasks": tasks_status}
