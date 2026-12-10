"""归档触发协调：CloudDrive2 webhook / 定时轮询 / 手动运行的统一入口。

触发链（接管 既有归档工具 的 CD2 file_notify 触发链）：

- CD2 把 file_notify POST 到 ``/api/v1/webhook/clouddrive2/file_notify``
  （与 既有归档工具 同路径，CD2 只需改 base_url 指到 Tesee）；按路径前缀
  映射（``cd2_path_prefix_map``）匹配归档任务 watch_dir 后防抖触发；
  双跑期可经 ``cd2_webhook_forward_url`` 原样转发给 既有归档工具。
- 每任务 ``interval_minutes`` 定时轮询兜底：到期先做廉价签名检查
  （watch_dir 顶层变化或存在未处理文件状态），有变化才跑完整归档。
- 手动运行（任务页「立即扫描」/历史重试）走同一协调器等待结果。

互斥语义与媒体扫描同模式：同一任务运行中再次触发只标记 pending，
当前运行结束后补跑一次（不排队多次）；webhook 在 30 秒防抖窗口内
多次到达合并为一次触发。归档真实运行（非 dry_run）产生新 STRM 后，
内部触发媒体服务端对应库扫描（复用其防抖/互斥）。
"""

from __future__ import annotations

import asyncio
import json
import logging
import time
from pathlib import Path
from typing import Any

from .db import now_iso

logger = logging.getLogger("mymedia.archive_trigger")

#: webhook 防抖窗口（秒）：窗口内多次通知合并为一次触发。
WEBHOOK_DEBOUNCE_SEC = 30.0
#: 稳定性门两遍扫描的间隔：首遍登记后仍有未稳定文件时，延迟此秒数补跑。
STABILITY_RETRY_SEC = 5.0
#: 轮询调度 tick（秒）：检查哪些任务到期。
POLL_TICK_SEC = 20.0
#: CD2 路径前缀默认映射（设置项 cd2_path_prefix_map 可覆盖）。
DEFAULT_PREFIX_MAP = {
    "/115open": "/CloudNAS/115open",
    "/光鸭云盘": "/CloudNAS/光鸭云盘",
}

SOURCE_WEBHOOK = "webhook"
SOURCE_POLL = "poll"
SOURCE_MANUAL = "manual"
SOURCE_LABELS = {
    SOURCE_WEBHOOK: "webhook 通知",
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


def _sset(settings: Any, key: str, value: Any) -> None:
    if settings is None:
        return
    if isinstance(settings, dict):
        settings[key] = value
        return
    try:
        settings.set(key, value)
    except Exception:
        logger.debug("设置写回失败：%s", key, exc_info=True)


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


def path_under(path: str, root: str) -> bool:
    path = normalize_path(path)
    root = normalize_path(root)
    if not path or not root:
        return False
    if path == root:
        return True
    prefix = root if root.endswith("/") else root + "/"
    return path.startswith(prefix)


def load_prefix_map(settings: Any) -> dict[str, str]:
    """读取 cd2_path_prefix_map（JSON）；解析失败回落默认映射。"""
    raw = _sget(settings, "cd2_path_prefix_map", "").strip()
    if raw:
        try:
            parsed = json.loads(raw)
            if isinstance(parsed, dict) and parsed:
                return {
                    normalize_path(k): normalize_path(v)
                    for k, v in parsed.items()
                    if normalize_path(k) and normalize_path(v)
                }
        except (TypeError, ValueError):
            logger.warning("cd2_path_prefix_map 不是合法 JSON，回落默认映射")
    return dict(DEFAULT_PREFIX_MAP)


def map_cd2_path(path: Any, prefix_map: dict[str, str]) -> str:
    """CD2 路径 -> Tesee 本地路径（最长前缀替换；未命中原样返回）。"""
    text = normalize_path(path)
    if not text:
        return ""
    best: tuple[str, str] | None = None
    for src, dst in prefix_map.items():
        if text == src or text.startswith(src + "/"):
            if best is None or len(src) > len(best[0]):
                best = (src, dst)
    if best is None:
        return text
    src, dst = best
    return dst + text[len(src):]


def parse_cd2_paths(body: Any) -> list[str]:
    """CD2 file_notify body -> 涉及路径列表（source/destination）。"""
    paths: list[str] = []
    if not isinstance(body, dict):
        return paths
    data = body.get("data")
    if isinstance(data, dict):
        data = [data]
    if not isinstance(data, list):
        return paths
    for entry in data:
        if not isinstance(entry, dict):
            continue
        for key in ("source_file", "destination_file"):
            value = normalize_path(entry.get(key))
            if value and value not in paths:
                paths.append(value)
    return paths


def match_tasks(
    paths: list[str], tasks: list[dict], prefix_map: dict[str, str]
) -> list[dict]:
    """按映射后路径前缀匹配 enabled 任务的 watch_dir；无命中返回空。"""
    mapped = [map_cd2_path(p, prefix_map) for p in paths]
    matched: list[dict] = []
    for task in tasks:
        if not _truthy(task.get("enabled"), default=False):
            continue
        watch_dir = normalize_path(task.get("watch_dir"))
        if not watch_dir:
            continue
        if any(path_under(p, watch_dir) for p in mapped):
            matched.append(task)
    return matched


async def forward_webhook(
    raw_body: bytes, authorization: str, url: str,
    client: Any = None, timeout: float = 10.0,
) -> bool:
    """把 CD2 原始通知转发给 既有归档工具（双跑兼容）；失败只记日志。"""
    target = str(url or "").strip()
    if not target:
        return False
    headers = {"Content-Type": "application/json"}
    if authorization:
        headers["authorization"] = authorization
    try:
        if client is not None:
            resp = await client.post(
                target, content=raw_body, headers=headers, timeout=timeout)
        else:
            from .http_pool import get_shared_client

            own = get_shared_client("cd2-webhook-forward", timeout=timeout)
            resp = await own.post(
                target, content=raw_body, headers=headers, timeout=timeout)
        ok = 200 <= int(resp.status_code) < 300
        if not ok:
            logger.warning("CD2 webhook 转发返回 %s：%s",
                           resp.status_code, target)
        return ok
    except Exception:
        logger.warning("CD2 webhook 转发失败：%s", target, exc_info=True)
        return False


class ArchiveTriggerCoordinator:
    """归档任务触发协调器（app.state.archive_trigger）。

    runner: async callable(task: dict) -> list[dict]，默认 watcher.process_task。
    media_runtime_getter: callable() -> 媒体服务端 runtime 或 None。
    """

    def __init__(
        self, db: Any, settings: Any, runner: Any = None,
        license_manager: Any = None, media_runtime_getter: Any = None,
        debounce_sec: float = WEBHOOK_DEBOUNCE_SEC,
        tick_sec: float = POLL_TICK_SEC,
        stability_retry_sec: float = STABILITY_RETRY_SEC,
    ) -> None:
        self.db = db
        self.settings = settings
        self._runner = runner
        self.license_manager = license_manager
        self._media_runtime_getter = media_runtime_getter
        self.debounce_sec = float(debounce_sec)
        self.tick_sec = float(tick_sec)
        self.stability_retry_sec = float(stability_retry_sec)
        self._lock = asyncio.Lock()
        self._states: dict[int, dict] = {}
        self._run_tasks: dict[int, asyncio.Task] = {}
        self._debounce_tasks: dict[int, asyncio.Task] = {}
        self._next_due: dict[int, float] = {}
        self._signatures: dict[int, Any] = {}
        self._loop_task: asyncio.Task | None = None
        #: 转发用 HTTP 客户端（测试注入）；None 时用共享客户端。
        self.forward_client: Any = None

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
        # webhook/轮询只跑 enabled 任务；手动运行不受 enabled 限制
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

    # -- webhook ---------------------------------------------------------------
    def _schedule_debounced(self, task_id: int) -> None:
        task_id = int(task_id)
        existing = self._debounce_tasks.get(task_id)
        if existing is not None and not existing.done():
            return  # 防抖窗口已打开：合并进同一次触发

        async def _fire(tid: int = task_id) -> None:
            try:
                await asyncio.sleep(max(0.0, self.debounce_sec))
                await self.trigger(tid, source=SOURCE_WEBHOOK)
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("webhook 防抖触发失败：%s", tid)
            finally:
                if self._debounce_tasks.get(tid) is asyncio.current_task():
                    self._debounce_tasks.pop(tid, None)

        self._debounce_tasks[task_id] = asyncio.create_task(_fire())

    async def handle_cd2_webhook(
        self, raw_body: bytes, authorization: str = ""
    ) -> dict:
        """处理 CD2 file_notify：校验 token → 匹配任务 → 防抖触发 → 转发。

        返回 {status_code, matched: [task_id...], forwarded: bool}。
        token 不符时 status_code=401 且不触发不转发。
        """
        expected_token = _sget(self.settings, "cd2_webhook_token", "")
        if expected_token and str(authorization or "") != expected_token:
            logger.warning("CD2 webhook token 校验失败，已拒绝")
            return {"status_code": 401, "matched": [], "forwarded": False}
        try:
            body = json.loads((raw_body or b"").decode("utf-8", "ignore")
                              or "{}")
        except (TypeError, ValueError):
            body = {}
        paths = parse_cd2_paths(body)
        prefix_map = load_prefix_map(self.settings)
        tasks = self.db.list_tasks()
        matched = match_tasks(paths, tasks, prefix_map)
        if not matched:
            matched = [
                t for t in tasks
                if _truthy(t.get("enabled"), default=False)
            ]
            if paths:
                logger.info("CD2 webhook 路径未命中任务 watch_dir，"
                            "触发全部 enabled 任务：%s", paths[:3])
        matched_ids = [int(t["id"]) for t in matched]
        for task_id in matched_ids:
            self._schedule_debounced(task_id)
        _sset(self.settings, "cd2_webhook_last_at", now_iso())
        _sset(self.settings, "cd2_webhook_last_tasks", json.dumps(
            [str(t.get("name") or t.get("id")) for t in matched],
            ensure_ascii=False))
        forwarded = False
        forward_url = _sget(self.settings, "cd2_webhook_forward_url", "")
        if forward_url.strip():
            forwarded = await forward_webhook(
                raw_body or b"", str(authorization or ""), forward_url,
                client=self.forward_client)
        return {"status_code": 200, "matched": matched_ids,
                "forwarded": forwarded}

    # -- 定时轮询 ---------------------------------------------------------------
    async def _api_signature(self, task: dict) -> Any:
        """API 归档任务的轮询签名：经网盘 API 列 watch 目录顶层。

        云盘挂载撤除后挂载签名失效（目录为空），115/光鸭 API 任务
        改走 API 列举：115 列任务监控目录、光鸭列「来自：分享」，
        签名格式与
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
                api_dir = watch_dir
                for _pref in ("/CloudNAS/115open/", "/media/115open/"):
                    if api_dir.startswith(_pref):
                        api_dir = api_dir[len(_pref):]
                        break
                api_dir = api_dir.strip("/") or (
                    _sget(self.settings, "p115_target_dir", "Tesee")
                    or "Tesee")
                watch_cid = await client.get_dir_id(api_dir)
                entries = await client.list_dir(watch_cid)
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
        for task in list(self._debounce_tasks.values()):
            task.cancel()
        self._debounce_tasks.clear()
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
        last_tasks: list[str] = []
        raw_last = _sget(self.settings, "cd2_webhook_last_tasks", "")
        if raw_last:
            try:
                parsed = json.loads(raw_last)
                if isinstance(parsed, list):
                    last_tasks = [str(x) for x in parsed]
            except (TypeError, ValueError):
                last_tasks = []
        return {
            "webhook_last_at": _sget(
                self.settings, "cd2_webhook_last_at", ""),
            "webhook_last_tasks": last_tasks,
            "forward_enabled": bool(
                _sget(self.settings, "cd2_webhook_forward_url", "").strip()),
            "forward_url": _sget(
                self.settings, "cd2_webhook_forward_url", ""),
            "token_set": bool(
                _sget(self.settings, "cd2_webhook_token", "")),
            "tasks": tasks_status,
        }
