"""媒体服务端运行时：装配扫描器、播放解析、时长懒探测与 8140 监听。

集成契约（主应用按此接入）::

    runtime = build_runtime(db, settings, data_dir,
                            license_manager=..., playback_runtime=...)
    await runtime.start()   # media_server_enabled 关闭时不监听
    await runtime.stop()

设置键：media_server_enabled / media_server_port（环境变量
TESEE_MEDIA_PORT 覆盖，默认 8140）/ media_server_id（缺失时生成
uuid 写回）/ media_server_name（默认 Tesee）/ media_download_images
（默认开）/ media_image_size_mode（图片尺寸模式 sized/original，
默认 sized：TMDB 图片按展示尺寸落盘）/ media_auto_scan_hours（定时增量扫描间隔小时，默认 6，
0=关）/ media_auto_scan_next_at / media_auto_scan_last_at /
media_auto_scan_last_result（调度状态，供设置面板展示）。

自动扫描：Emby 兼容刷新通知（/Library/Refresh、/Library/Media/Updated、
/Items/{id}/Refresh）与定时调度共用 per-library 扫描协调——同一库
扫描进行中再次触发只标记 pending，当前扫描结束后补跑一次；
Media/Updated 在 30 秒防抖窗口内多次到达合并为一次触发。定时扫描
执行前查 1 分钟负载，>4.0 跳过本轮（NAS CPU 约束）。

播放解析复用播放子系统同一套直链缓存与网盘驱动：优先复用
playback_runtime 的直链缓存/驱动，未提供时自建（同一 DB 缓存表）。
"""

from __future__ import annotations

import asyncio
import json
import logging
import os
import shutil
import threading
import time
import uuid
from dataclasses import dataclass
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

import uvicorn

from ..db import Database, now_iso
from ..playback.drives.base import PRIORITY_BATCH, PRIORITY_PLAYBACK
from ..playback.resolve import effective_ua, mappings_json_for_db, resolve_source_direct_url
from ..playback.strm import is_http_url, is_strm_path, read_strm_source
from . import scanner as scanner_mod
from .tmdb_meta import build_meta_client, wrap_meta_client
from ..settings_util import sget as _sget_util, sget_bool as _sget_bool_util, sget_int as _sget_int_util
from ..settings_util import sset as _sset_util

logger = logging.getLogger("mymedia.mediaserver.runtime")

DEFAULT_PORT = 8140
PORT_ENV = "TESEE_MEDIA_PORT"
PROBE_TIMEOUT_SEC = 20.0
#: 媒体流探测失败重试间隔（秒）：失败标记后 7 天内不重复探测。
MEDIA_PROBE_RETRY_SEC = 7 * 24 * 3600

#: Media/Updated 通知防抖窗口（秒）：窗口内多次到达合并为一次扫描触发。
MEDIA_UPDATED_DEBOUNCE_SEC = 30.0
#: 定时扫描负载保护：1 分钟负载超过该值跳过本轮（NAS CPU 约束）。
AUTO_SCAN_LOAD_LIMIT = 4.0
#: 定时扫描间隔可选值（小时；0=关）。
AUTO_SCAN_HOURS_CHOICES = (0, 1, 3, 6, 12, 24)
AUTO_SCAN_DEFAULT_HOURS = 6


def _loadavg1() -> float:
    """1 分钟系统负载；平台不支持时返回 0（不拦截）。"""
    try:
        return float(os.getloadavg()[0])
    except (AttributeError, OSError):
        return 0.0


def _normalize_scan_path(value: Any) -> str:
    """路径规范化（防抖映射用）：反斜杠转正斜杠、去尾斜杠。"""
    text = str(value or "").strip().replace("\\", "/")
    if len(text) > 1:
        text = text.rstrip("/")
    return text


_SEASON_DIR_RE = None


def _show_dir_names_from_paths(paths: Any) -> list[str]:
    """从归档 STRM 路径提取剧/影目录名（快照失效匹配用）。

    季目录（Season 1 / S01 / 第X季）取其父级剧名；其余取
    文件所在目录名（电影目录）。
    """
    import re

    global _SEASON_DIR_RE
    if _SEASON_DIR_RE is None:
        _SEASON_DIR_RE = re.compile(
            r"^(season\s*\d+|s\d{1,2}|第\s*[0-9一二三四五六七八九十]+\s*季)$",
            re.IGNORECASE)
    names: list[str] = []
    for raw in paths or []:
        parts = [p for p in str(raw or "").replace("\\", "/").split("/")
                 if p]
        if len(parts) < 2:
            continue
        parent = parts[-2]
        if _SEASON_DIR_RE.match(parent) and len(parts) >= 3:
            names.append(parts[-3])
        else:
            names.append(parent)
    return names


def sget(settings: Any, key: str, default: str = "") -> str:
    """兼容 SettingsStore 与 dict 两种 settings 形态的读取。"""
    return _sget_util(settings, key, default, falsy_blank=True, retry_key_only=False)


def sset(settings: Any, key: str, value: Any) -> None:
    _sset_util(settings, key, value, on_error="log", dict_mode="raw")


def sget_bool(settings: Any, key: str, default: bool = False) -> bool:
    return _sget_bool_util(settings, key, default, mode="both", falsy_blank=True)


def sget_int(settings: Any, key: str, default: int = 0) -> int:
    return _sget_int_util(settings, key, default, falsy_blank=True)


@dataclass
class StreamDecision:
    """播放流解析结果：file 本地直出 / redirect 302 直链 / error 错误。"""

    kind: str  # file / redirect / error
    path: str = ""
    url: str = ""
    status: int = 200
    error: str = ""
    drive: str = ""
    cloud_path: str = ""
    prefetch_hit: bool = False
    cache_hit: bool = False
    cache_path: str = ""


class MediaServerRuntime:
    """媒体服务端运行时句柄（主应用挂 ``app.state.mediaserver``）。"""

    def __init__(
        self, db: Database, settings: Any, data_dir: str | Path,
        license_manager: Any = None, playback_runtime: Any = None,
        tmdb_client: Any = None, image_downloader: Any = None,
        download_images: bool | None = None,
        image_size_mode: str | None = None,
    ) -> None:
        self.db = db
        self.settings = settings
        self.data_dir = Path(data_dir)
        self.license_manager = license_manager
        self.playback_runtime = playback_runtime
        self._tmdb_client_injected = tmdb_client
        self._meta_client: Any = None
        self._meta_client_built = False
        self.image_downloader = image_downloader
        self._download_images_override = download_images
        self._image_size_mode_override = image_size_mode
        self._server_id_cache = ""
        self._uv_server: uvicorn.Server | None = None
        self._uv_task: asyncio.Task | None = None
        self.listening = False
        self.listen_error = ""
        self._own_cache: Any = None
        self._own_drives: dict[str, Any] | None = None
        self._scan_lock = threading.Lock()
        self._scan_state: dict[int, dict] = {}
        self._scan_tasks: dict[int, asyncio.Task] = {}
        self._debounce_tasks: dict[int, asyncio.Task] = {}
        #: Media/Updated 防抖窗口（秒）；测试可注入短窗口。
        self.media_updated_debounce_sec = MEDIA_UPDATED_DEBOUNCE_SEC
        #: 定时扫描间隔秒数覆盖（测试钩子）；None 时按设置小时数换算。
        self.auto_scan_interval_sec: float | None = None
        self._auto_scan_task: asyncio.Task | None = None
        self._probe_sem: asyncio.Semaphore | None = None
        self._probing: set[int] = set()
        self._probe_tasks: set[asyncio.Task] = set()
        self._prefetching: set[int] = set()
        self._prefetch_refreshing: set[int] = set()
        self._cover_generating: set[int] = set()
        self._cover_lock = threading.Lock()
        self._prefetch_tasks: set[asyncio.Task] = set()
        self.ffprobe_path: str | None = shutil.which("ffprobe")
        #: 演职员回填：后台任务与状态（断点靠 ms_items.people_fetched_at）。
        self._people_backfill_task: asyncio.Task | None = None
        self._people_backfill_state: dict[str, Any] = {
            "running": False, "last_run_at": "", "last_result": {},
        }
        #: 回填每条间隔秒（限速；测试可置 0）。
        self.people_backfill_interval_sec = 0.35
        #: 媒体流探测回填：后台任务与状态（断点靠 ms_media_streams）。
        self._media_probe_backfill_task: asyncio.Task | None = None
        self._media_probe_backfill_state: dict[str, Any] = {
            "running": False, "last_run_at": "", "last_result": {},
        }
        #: 媒体流回填每条间隔秒（单并发 + 限速，护 0.4 核 CPU 上限）。
        self.media_probe_backfill_interval_sec = 1.0
        #: 后台回填延迟启动秒：监听就绪后先让首屏预热/首击独占
        #: CPU 窗口，回填随后跟上（断点续跑，不丢进度）。测试可置 0。
        self.backfill_start_delay_sec = 20.0
        self._backfill_start_task: asyncio.Task | None = None

    # -- 基础属性 ----------------------------------------------------------
    @property
    def port(self) -> int:
        env_port = os.environ.get(PORT_ENV, "").strip()
        if env_port:
            try:
                return int(env_port)
            except ValueError:
                pass
        port = sget_int(self.settings, "media_server_port", DEFAULT_PORT)
        return port if port > 0 else DEFAULT_PORT

    def enabled(self) -> bool:
        return sget_bool(self.settings, "media_server_enabled", True)

    def download_images(self) -> bool:
        if self._download_images_override is not None:
            return bool(self._download_images_override)
        return sget_bool(self.settings, "media_download_images", True)

    def image_size_mode(self) -> str:
        from .tmdb_meta import normalize_image_size_mode

        if self._image_size_mode_override is not None:
            return normalize_image_size_mode(self._image_size_mode_override)
        return normalize_image_size_mode(
            sget(self.settings, "media_image_size_mode", "sized"))

    def image_webp(self) -> bool:
        """新下载图片是否转 WebP（media_image_webp，默认开）。

        Pillow 无 WebP 支持时下载层自动降级，此处只读设置。
        """
        return sget_bool(self.settings, "media_image_webp", True)

    def server_id(self) -> str:
        if self._server_id_cache:
            return self._server_id_cache
        existing = sget(self.settings, "media_server_id", "").strip()
        if existing:
            self._server_id_cache = existing
            return existing
        generated = uuid.uuid4().hex
        sset(self.settings, "media_server_id", generated)
        self._server_id_cache = generated
        return generated

    def server_name(self) -> str:
        return sget(self.settings, "media_server_name", "").strip() or "Tesee"

    def license_allowed(self) -> bool:
        manager = self.license_manager
        if manager is None:
            return True
        try:
            return bool(manager.feature_allowed("media"))
        except Exception:
            return False

    def meta_client(self) -> Any:
        """元数据客户端（注入优先，否则按 TMDB Key 懒构建）。"""
        if self._tmdb_client_injected is not None:
            return wrap_meta_client(self._tmdb_client_injected)
        if not self._meta_client_built:
            self._meta_client_built = True
            try:
                self._meta_client = build_meta_client(self.settings)
            except Exception:
                logger.debug("TMDB 元数据客户端构建失败", exc_info=True)
                self._meta_client = None
        return self._meta_client

    # -- 监听启停 ----------------------------------------------------------
    async def start(self) -> bool:
        """启动 8140 Emby 协议监听；未启用时不监听并返回 False。"""
        if not self.enabled():
            logger.info("媒体服务端未启用（media_server_enabled 关闭），不监听")
            return False
        if self._uv_server is not None and self.listening:
            return True
        from .emby_api import make_emby_app

        app = make_emby_app(self)
        config = uvicorn.Config(
            app, host="0.0.0.0", port=self.port, log_level="warning",
            access_log=False)
        server = uvicorn.Server(config)
        self._uv_server = server
        self._uv_task = asyncio.ensure_future(server.serve())
        for _ in range(50):
            if server.started:
                break
            if self._uv_task.done():
                break
            await asyncio.sleep(0.1)
        if server.started:
            self.listening = True
            self.listen_error = ""
            logger.info("媒体服务端已监听 %d", self.port)
            if self._auto_scan_task is None or self._auto_scan_task.done():
                self._auto_scan_task = asyncio.ensure_future(
                    self._auto_scan_loop())
            self._schedule_backfills()
            return True
        self.listening = False
        self.listen_error = f"端口 {self.port} 启动失败（可能被占用）"
        logger.warning("媒体服务端端口 %d 启动失败", self.port)
        return False

    def _schedule_backfills(self) -> None:
        """延迟启动演职员/媒体流回填：首屏窗口让给预热与首击。

        delay<=0 时立即启动（旧行为）；重复调用不重复排程。
        """
        if self._backfill_start_task is not None \
                and not self._backfill_start_task.done():
            return
        delay = max(0.0, float(self.backfill_start_delay_sec or 0.0))
        if delay <= 0:
            self.start_people_backfill()
            self.start_media_probe_backfill()
            return

        async def _delayed() -> None:
            try:
                await asyncio.sleep(delay)
                if self.listening:
                    self.start_people_backfill()
                    self.start_media_probe_backfill()
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("延迟启动后台回填失败")

        self._backfill_start_task = asyncio.ensure_future(_delayed())

    async def stop(self) -> None:
        if self._backfill_start_task is not None:
            self._backfill_start_task.cancel()
            self._backfill_start_task = None
        if self._media_probe_backfill_task is not None:
            self._media_probe_backfill_task.cancel()
            self._media_probe_backfill_task = None
        if self._people_backfill_task is not None:
            self._people_backfill_task.cancel()
            self._people_backfill_task = None
        if self._auto_scan_task is not None:
            self._auto_scan_task.cancel()
            self._auto_scan_task = None
        for task in list(self._debounce_tasks.values()):
            task.cancel()
        self._debounce_tasks.clear()
        for task in list(self._scan_tasks.values()):
            task.cancel()
        self._scan_tasks.clear()
        server, task = self._uv_server, self._uv_task
        self._uv_server, self._uv_task = None, None
        self.listening = False
        if server is not None:
            server.should_exit = True
        if task is not None:
            try:
                await asyncio.wait_for(task, timeout=5)
            except Exception:
                task.cancel()
        if self._own_drives:
            for drive in self._own_drives.values():
                try:
                    close = getattr(drive, "aclose", None) or getattr(
                        drive, "close", None)
                    if callable(close):
                        result = close()
                        if asyncio.iscoroutine(result):
                            await result
                except Exception:
                    pass
            self._own_drives = None

    # -- 扫描 --------------------------------------------------------------
    def _begin_scan(self, library_id: int) -> bool:
        with self._scan_lock:
            state = self._scan_state.get(int(library_id)) or {}
            if state.get("status") == "running":
                return False
            self._scan_state[int(library_id)] = {
                "status": "running",
                "started_at": now_iso(),
                "finished_at": "",
                "report": None,
                "error": "",
                "pending": False,
                "progress": {"root": "", "phase": "", "dirs_done": 0,
                             "roots_done": 0, "roots_total": 0},
            }
            return True

    def _mark_pending(self, library_id: int) -> None:
        """扫描进行中再次触发：只标记 pending，结束后补跑一次（不排队多次）。"""
        with self._scan_lock:
            state = self._scan_state.get(int(library_id)) or {}
            state["pending"] = True
            self._scan_state[int(library_id)] = state

    def _finish_scan(self, library_id: int, report: dict | None,
                     error: str = "") -> None:
        with self._scan_lock:
            state = self._scan_state.get(int(library_id)) or {}
            state.update({
                "status": "error" if error else "done",
                "finished_at": now_iso(),
                "report": report,
                "error": error,
            })
            self._scan_state[int(library_id)] = state

    def _guangya_client(self):
        """光鸭 API 客户端：优先复用播放链路同一实例（避免双实例
        刷新竞态），无则按设置自建。"""
        try:
            _cache, drives = self._playback_deps()
            drive = drives.get("guangya")
            client = getattr(drive, "client", None)
            if client is not None:
                return client
        except Exception:
            logger.debug("复用光鸭驱动客户端失败", exc_info=True)
        from ..tesee.clients.guangya import GuangyaClient

        return GuangyaClient(self.settings)

    def _snapshot_store(self):
        """光鸭目录快照存储（懒建单例，data 目录 JSON 文件）。"""
        store = getattr(self, "_gy_snapshot_store", None)
        if store is None:
            from .guangya_scan import GuangyaSnapshotStore

            store = GuangyaSnapshotStore(
                Path(self.data_dir) / "guangya_dir_snapshots.json")
            self._gy_snapshot_store = store
        return store

    def _p115_client(self):
        """115 API 客户端（懒建单例；同步层全局串行节流）。"""
        client = getattr(self, "_p115_api_client", None)
        if client is None:
            from ..tesee.clients.p115 import P115Client

            client = P115Client(self.settings)
            self._p115_api_client = client
        return client

    def _p115_snapshot_store(self):
        """115 目录快照存储（懒建单例，data 目录 JSON 文件）。"""
        store = getattr(self, "_p115_snapshot_store_obj", None)
        if store is None:
            from .p115_scan import P115SnapshotStore

            store = P115SnapshotStore(
                Path(self.data_dir) / "p115_dir_snapshots.json")
            self._p115_snapshot_store_obj = store
        return store

    def _p115_api_enabled(self) -> bool:
        try:
            enabled = str(self.settings.get(
                "media_scan_api_115", "1") or "1").strip().lower()
        except Exception:
            enabled = "1"
        return enabled not in ("0", "false", "no", "off", "")

    def _set_scan_progress(self, library_id: int, **fields: Any) -> None:
        """更新扫描进度（当前根/阶段/已处理目录数），供状态页展示。"""
        with self._scan_lock:
            state = self._scan_state.get(int(library_id)) or {}
            progress = dict(state.get("progress") or {})
            progress.update(fields)
            state["progress"] = progress
            self._scan_state[int(library_id)] = state

    def _gy_api_enabled(self) -> bool:
        try:
            enabled = str(self.settings.get(
                "media_scan_api_guangya", "1") or "1").strip().lower()
        except Exception:
            enabled = "1"
        return enabled not in ("0", "false", "no", "off", "")

    async def _scan_coro(self, library_id: int) -> dict:
        """逐根流水线扫描：115 API 根先行，其次挂载根，光鸭 API
        根最后，逐根「快照增量列举→入库」；单根失败只跳过该根
        （条目保留），其他根照常完成；API 根删除须两轮缺失，
        挂载根即时删除；收尾在全部根后统一执行。
        """
        library = self.db.ms_get_library(int(library_id))
        if library is None:
            report = {
                "library_id": int(library_id), "status": "error",
                "errors": [f"媒体库不存在：{library_id}"],
            }
            self._finish_scan(library_id, report, report["errors"][0])
            return report
        started = time.monotonic()
        report: dict[str, Any] = {
            "library_id": int(library_id),
            "library_name": str(library.get("name") or ""),
            "status": "done", "mode": "mount",
            "scanned_files": 0, "movies": 0, "series": 0, "seasons": 0,
            "episodes": 0, "subtitles": 0, "deleted": 0,
            "missing_pending": 0, "images": 0,
            "roots_scanned": [], "roots_skipped": [], "errors": [],
            "duration_sec": 0.0,
        }
        try:
            from .guangya_scan import (
                GuangyaScanError,
                detect_guangya_prefix,
                list_guangya_library,
            )
            from .p115_scan import (
                P115ScanError,
                detect_p115_prefix,
                list_p115_library,
            )

            roots = [str(r).rstrip("/")
                     for r in Database.ms_library_roots(library)]
            if not roots:
                roots = [str(library.get("path") or "").rstrip("/")]
            gy_enabled = self._gy_api_enabled()
            gy_prefixes = {
                root: (detect_guangya_prefix(root, self.settings)
                       if gy_enabled else None)
                for root in roots}
            p115_enabled = self._p115_api_enabled()
            p115_prefixes = {
                root: (detect_p115_prefix(root, self.settings)
                       if p115_enabled else None)
                for root in roots}

            def _root_kind(root: str) -> str:
                if p115_prefixes.get(root) is not None:
                    return "p115"
                if gy_prefixes.get(root) is not None:
                    return "guangya"
                return "mount"

            # 115 API 根先行，其次挂载根，光鸭 API 根最后
            ordered_roots = (
                [r for r in roots if _root_kind(r) == "p115"]
                + [r for r in roots if _root_kind(r) == "mount"]
                + [r for r in roots if _root_kind(r) == "guangya"])
            meta_cache = scanner_mod._MetaCache(self.meta_client())
            existing_index = (
                self.db.ms_library_item_index(int(library_id))
                if any(gy_prefixes.values())
                or any(p115_prefixes.values()) else {})
            mount_scanned: list[str] = []
            api_scanned: list[str] = []
            seen_paths: list[str] = []
            playable_ids: list[int] = []
            subtitle_mapping: dict[int, list[dict]] = {}
            series_id_set: set[int] = set()
            season_id_set: set[int] = set()
            client = None

            def _progress(root: str, phase: str, count: int) -> None:
                self._set_scan_progress(
                    library_id, root=root, phase=phase, dirs_done=count)

            for index, root in enumerate(ordered_roots):
                self._set_scan_progress(
                    library_id, root=root, phase="listing", dirs_done=0,
                    roots_done=index, roots_total=len(ordered_roots))
                listing = None
                kind = _root_kind(root)
                if kind == "p115":
                    root_library = dict(library)
                    root_library["path"] = root
                    try:
                        listing = await list_p115_library(
                            self._p115_client(), root_library,
                            p115_prefixes[root],
                            settings=self.settings,
                            snapshot_store=self._p115_snapshot_store(),
                            on_progress=lambda done, _req, r=root:
                                _progress(r, "listing", done))
                    except P115ScanError as exc:
                        logger.warning(
                            "115 根 API 列表失败，本轮跳过该根：%s（%s）",
                            root, exc)
                        report["roots_skipped"].append(root)
                        report["errors"].append(
                            f"根扫描失败已跳过（该根条目保留）：{root}")
                        continue
                elif kind == "guangya":
                    if client is None:
                        client = self._guangya_client()
                    root_library = dict(library)
                    root_library["path"] = root
                    try:
                        listing = await list_guangya_library(
                            client, root_library, gy_prefixes[root],
                            settings=self.settings,
                            snapshot_store=self._snapshot_store(),
                            on_progress=lambda done, _req, r=root:
                                _progress(r, "listing", done))
                    except GuangyaScanError as exc:
                        logger.warning(
                            "光鸭根 API 列表失败，本轮跳过该根：%s（%s）",
                            root, exc)
                        report["roots_skipped"].append(root)
                        report["errors"].append(
                            f"根扫描失败已跳过（该根条目保留）：{root}")
                        continue
                result = await scanner_mod.scan_root_async(
                    self.db, library, self.data_dir, root,
                    listing=listing,
                    tmdb_client=self.meta_client(),
                    download_images=self.download_images(),
                    image_downloader=self.image_downloader,
                    image_size_mode=self.image_size_mode(),
                    image_webp=self.image_webp(),
                    meta_cache=meta_cache,
                    existing_index=existing_index,
                    on_progress=_progress)
                if result.get("status") == "skipped":
                    report["roots_skipped"].append(root)
                    report["errors"].append(str(result.get("error") or root))
                    continue
                if listing is not None:
                    api_scanned.append(root)
                    report["api_dirs"] = int(
                        report.get("api_dirs") or 0) + int(
                        getattr(listing, "dir_count", 0) or 0)
                    report["api_requests"] = int(
                        report.get("api_requests") or 0) + int(
                        getattr(listing, "request_count", 0) or 0)
                    report["api_cache_hits"] = int(
                        report.get("api_cache_hits") or 0) + int(
                        getattr(listing, "cache_hits", 0) or 0)
                else:
                    mount_scanned.append(root)
                seen_paths.extend(result.get("seen_paths") or [])
                playable_ids.extend(result.get("playable_ids") or [])
                subtitle_mapping.update(
                    result.get("subtitle_mapping") or {})
                report["scanned_files"] += int(
                    result.get("scanned_files") or 0)
                series_id_set.update(result.get("series_ids") or [])
                season_id_set.update(result.get("season_ids") or [])
                for key in ("movies", "episodes", "images", "subtitles"):
                    report[key] += int(result.get(key) or 0)
            report["series"] = len(series_id_set)
            report["seasons"] = len(season_id_set)
            report["roots_scanned"] = mount_scanned + api_scanned
            if api_scanned and mount_scanned:
                report["mode"] = "mixed"
            elif api_scanned:
                report["mode"] = "api"
            if not report["roots_scanned"]:
                report["status"] = "error"
                if not report["errors"]:
                    report["errors"].append("媒体库全部根路径不可达")
                report["duration_sec"] = round(
                    time.monotonic() - started, 3)
                self._finish_scan(
                    library_id, report, report["errors"][0])
                return report
            self._set_scan_progress(
                library_id, root="", phase="deleting",
                dirs_done=len(seen_paths),
                roots_done=len(ordered_roots),
                roots_total=len(ordered_roots))
            deleted, pending = scanner_mod.finalize_scan_deletions(
                self.db, int(library_id), seen_paths, mount_scanned,
                api_scanned, subtitle_mapping, playable_ids)
            report["deleted"] = deleted
            report["missing_pending"] = pending
            report["duration_sec"] = round(time.monotonic() - started, 3)
            self._finish_scan(library_id, report)
            return report
        except asyncio.CancelledError:
            self._finish_scan(library_id, None, "扫描已取消")
            raise
        except Exception as exc:
            logger.exception("媒体库扫描失败：%s", library_id)
            report = {
                "library_id": int(library_id), "status": "error",
                "errors": [f"扫描失败：{type(exc).__name__}: {exc}"],
            }
            self._finish_scan(library_id, report, report["errors"][0])
            return report

    async def _scan_runner(self, library_id: int) -> dict:
        """扫描执行器：跑一轮扫描；期间有 pending 标记则结束后补跑一次。

        调用前须已 _begin_scan 成功。手动/通知/定时扫描共用此执行器，
        同一库同一时刻至多一个 runner，保证扫描互斥。
        """
        library_id = int(library_id)
        report = await self._scan_coro(library_id)
        while True:
            with self._scan_lock:
                state = self._scan_state.get(library_id) or {}
                if not state.get("pending"):
                    return report
                state["pending"] = False
                state.update({
                    "status": "running",
                    "started_at": now_iso(),
                    "finished_at": "",
                    "error": "",
                })
                self._scan_state[library_id] = state
            report = await self._scan_coro(library_id)

    def scan_library(self, library_id: int) -> dict:
        """同步扫描单个媒体库；扫描进行中则标记 pending 并返回 already_running。"""
        library_id = int(library_id)
        if not self._begin_scan(library_id):
            self._mark_pending(library_id)
            return {"library_id": library_id, "status": "already_running",
                    "pending": True}
        coro = self._scan_runner(library_id)
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            return asyncio.run(coro)
        import concurrent.futures

        with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
            return pool.submit(asyncio.run, coro).result()

    async def scan_library_async(self, library_id: int) -> dict:
        """后台触发扫描，立即返回状态；扫描进行中标记 pending（结束后补跑）。"""
        library_id = int(library_id)
        if not self._begin_scan(library_id):
            self._mark_pending(library_id)
            return {"library_id": library_id, "status": "already_running",
                    "pending": True}
        task = asyncio.create_task(self._scan_runner(library_id))
        self._scan_tasks[library_id] = task

        def _cleanup(done: asyncio.Task, lid: int = library_id) -> None:
            if self._scan_tasks.get(lid) is done:
                self._scan_tasks.pop(lid, None)

        task.add_done_callback(_cleanup)
        return {"library_id": library_id, "status": "started"}

    async def request_scan(
        self, library_id: int, source: str = "notify"
    ) -> dict:
        """刷新通知/定时调度共用的扫描触发入口（pending 合并语义）。"""
        result = await self.scan_library_async(int(library_id))
        result["source"] = source
        return result

    async def request_scan_all(self, source: str = "notify") -> list[dict]:
        """触发全部媒体库增量扫描（各库独立 pending 合并）。"""
        results = []
        for library in self.db.ms_list_libraries():
            results.append(
                await self.request_scan(int(library["id"]), source=source))
        return results

    def libraries_for_paths(self, paths: Any) -> list[int]:
        """按路径前缀匹配所属媒体库 id；无命中返回空列表。"""
        normalized = [
            p for p in (_normalize_scan_path(p) for p in (paths or [])) if p
        ]
        if not normalized:
            return []
        matched: list[int] = []
        for library in self.db.ms_list_libraries():
            roots = [
                _normalize_scan_path(r)
                for r in Database.ms_library_roots(library)]
            roots = [r for r in roots if r]
            if not roots:
                continue
            for path in normalized:
                if any(path == root
                       or path.startswith(root.rstrip("/") + "/")
                       for root in roots):
                    matched.append(int(library["id"]))
                    break
        return matched

    def notify_media_updated(self, paths: Any) -> list[int]:
        """Media/Updated 通知入口：命中库防抖合并触发，未命中扫全部。

        返回本次将扫描的媒体库 id 列表。防抖窗口内重复通知只合并，
        窗口结束时统一触发一次扫描（扫描中则走 pending 补跑）。
        """
        targets = self.libraries_for_paths(paths)
        if not targets:
            targets = [int(lib["id"]) for lib in self.db.ms_list_libraries()]
        # 光鸭快照失效：目录内新增文件不改变目录签名，TTL 内扫描
        # 会漏新集；归档通知携带确切路径，按剧/影目录名失效快照，
        # 使紧随的扫描强制重列对应目录。
        try:
            show_names = _show_dir_names_from_paths(paths)
            if show_names:
                store = self._snapshot_store()
                removed = store.invalidate_show_dirs(show_names)
                if removed:
                    store.save()
        except Exception:
            logger.exception("光鸭快照失效失败（扫描仍按 TTL 兜底）")
        for library_id in targets:
            self._schedule_debounced_scan(library_id)
        return targets

    def _schedule_debounced_scan(self, library_id: int) -> None:
        library_id = int(library_id)
        existing = self._debounce_tasks.get(library_id)
        if existing is not None and not existing.done():
            return  # 防抖窗口已打开：本次通知合并进同一次触发
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            self.scan_library(library_id)
            return

        async def _fire(lid: int = library_id) -> None:
            try:
                await asyncio.sleep(
                    max(0.0, float(self.media_updated_debounce_sec)))
                await self.request_scan(lid, source="notify")
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("防抖扫描触发失败：%s", lid)
            finally:
                if self._debounce_tasks.get(lid) is asyncio.current_task():
                    self._debounce_tasks.pop(lid, None)

        self._debounce_tasks[library_id] = asyncio.create_task(_fire())

    async def _scan_and_wait(self, library_id: int) -> dict:
        """触发扫描并等待其完成（含 pending 补跑），返回最终报告。"""
        library_id = int(library_id)
        while True:
            with self._scan_lock:
                state = self._scan_state.get(library_id) or {}
                running = state.get("status") == "running"
                task = self._scan_tasks.get(library_id)
            if running:
                # 已有扫描在跑：标记 pending，确保本轮结束后有一轮新鲜扫描
                self._mark_pending(library_id)
                if task is not None:
                    try:
                        await task
                    except asyncio.CancelledError:
                        raise
                    except Exception:
                        pass
                    break
                await asyncio.sleep(0.05)  # 同步扫描在其他线程：轮询等待
                continue
            await self.scan_library_async(library_id)
            task = self._scan_tasks.get(library_id)
            if task is None:
                continue  # 与同步扫描竞态：回到循环重新判定
            try:
                await task
            except asyncio.CancelledError:
                raise
            except Exception:
                pass
            break
        with self._scan_lock:
            state = dict(self._scan_state.get(library_id) or {})
        return state.get("report") or {
            "library_id": library_id, "status": state.get("status", "done"),
        }

    # -- 定时增量扫描 --------------------------------------------------------
    def auto_scan_hours(self) -> int:
        """定时扫描间隔（小时）；设置值不在可选集内时回落默认 6（0=关）。"""
        hours = sget_int(
            self.settings, "media_auto_scan_hours", AUTO_SCAN_DEFAULT_HOURS)
        return hours if hours in AUTO_SCAN_HOURS_CHOICES \
            else AUTO_SCAN_DEFAULT_HOURS

    def _auto_scan_interval_sec(self) -> float:
        if self.auto_scan_interval_sec is not None:
            return max(0.0, float(self.auto_scan_interval_sec))
        return float(self.auto_scan_hours()) * 3600.0

    def auto_scan_status(self) -> dict:
        """调度状态（设置面板展示）：间隔/下次运行/上次时间与结果。"""
        last_result: dict = {}
        raw = sget(self.settings, "media_auto_scan_last_result", "")
        if raw:
            try:
                parsed = json.loads(raw)
                if isinstance(parsed, dict):
                    last_result = parsed
            except (TypeError, ValueError):
                last_result = {}
        return {
            "hours": self.auto_scan_hours(),
            "next_at": sget(self.settings, "media_auto_scan_next_at", ""),
            "last_at": sget(self.settings, "media_auto_scan_last_at", ""),
            "last_result": last_result,
        }

    def _record_auto_scan_result(self, result: dict) -> None:
        sset(self.settings, "media_auto_scan_last_at", now_iso())
        sset(self.settings, "media_auto_scan_last_result",
             json.dumps(result, ensure_ascii=False))

    async def run_auto_scan_once(self) -> dict:
        """执行一轮定时增量扫描：串行扫全部库，负载过高时跳过。

        结果（扫描库数/新增条目数/跳过原因）写入 settings 供面板展示。
        """
        if not self.enabled():
            result = {"libraries": 0, "added": 0, "skipped": "disabled"}
            self._record_auto_scan_result(result)
            return result
        if not self.license_allowed():
            result = {"libraries": 0, "added": 0, "skipped": "license"}
            self._record_auto_scan_result(result)
            return result
        load = _loadavg1()
        if load > AUTO_SCAN_LOAD_LIMIT:
            logger.info("定时扫描跳过：系统负载 %.2f > %.1f",
                        load, AUTO_SCAN_LOAD_LIMIT)
            result = {"libraries": 0, "added": 0, "skipped": "load",
                      "load": round(load, 2)}
            self._record_auto_scan_result(result)
            return result
        libraries = self.db.ms_list_libraries()
        added = 0
        for library in libraries:
            library_id = int(library["id"])
            before = self.db.ms_count_items(library_id=library_id)
            report = await self._scan_and_wait(library_id)
            after = self.db.ms_count_items(library_id=library_id)
            deleted = int((report or {}).get("deleted") or 0)
            # after = before + 新增 - 删除 -> 新增 = after - before + 删除
            added += max(0, after - before + deleted)
        result = {"libraries": len(libraries), "added": added,
                  "skipped": "", "load": round(load, 2)}
        self._record_auto_scan_result(result)
        logger.info("定时扫描完成：%d 个库，新增 %d 条",
                    len(libraries), added)
        return result

    @staticmethod
    def _parse_auto_scan_ts(raw: Any) -> float | None:
        """解析持久化的 ISO 时间为 epoch 秒；空/非法返回 None。"""
        text = str(raw or "").strip()
        if not text:
            return None
        try:
            parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
        except ValueError:
            return None
        if parsed.tzinfo is None:
            parsed = parsed.replace(tzinfo=timezone.utc)
        return parsed.timestamp()

    def _auto_scan_due_ts(self, interval: float, now_ts: float,
                          *, respect_persisted: bool) -> float:
        """算下一次定时扫描的到期时刻（epoch 秒）。

        启动（respect_persisted=True）：读持久化 media_auto_scan_next_at，
        已过期则立即补跑（返回过去时刻）；但旧版本每次启动把 next_at
        无条件推后一个间隔，持久值可能被推到远超「上次运行+间隔」，
        故以 last_at+interval（无 last_at 时 now+interval）封顶取早者，
        保证重启不再把扫描无限推后。无持久值时按 last_at+interval，
        两者皆无（从未跑过）才排 now+interval。
        间隔变更（respect_persisted=False）：按新间隔从上次运行重算，
        上次已超新间隔则立即补跑。
        """
        last_ts = self._parse_auto_scan_ts(
            sget(self.settings, "media_auto_scan_last_at", ""))
        if respect_persisted:
            persisted = self._parse_auto_scan_ts(
                sget(self.settings, "media_auto_scan_next_at", ""))
            if persisted is not None:
                cap = (last_ts + interval) if last_ts is not None \
                    else (now_ts + interval)
                return min(persisted, cap)
        if last_ts is not None:
            return last_ts + interval
        return now_ts + interval

    def _persist_auto_scan_next(self, next_at_ts: float) -> None:
        sset(self.settings, "media_auto_scan_next_at",
             datetime.fromtimestamp(
                 next_at_ts, tz=timezone.utc).isoformat())

    async def _auto_scan_loop(self) -> None:
        """定时扫描调度循环：按间隔触发，设置变更在 30 秒内感知。

        启动先读持久化 next_at：未到期按原计划等（重启不推后），
        已过期立即补跑一轮（负载门控在 run_auto_scan_once 内不变）；
        跑完后下一次 = 完成时刻+间隔并持久化。
        """
        next_at_ts: float | None = None
        last_interval: float | None = None
        while True:
            try:
                interval = self._auto_scan_interval_sec()
                if interval <= 0:
                    if next_at_ts is not None:
                        next_at_ts = None
                        last_interval = None
                        sset(self.settings, "media_auto_scan_next_at", "")
                    await asyncio.sleep(30)
                    continue
                if next_at_ts is None:
                    # 启动（或刚从关闭切到开启）：尊重持久化计划/补跑过期
                    next_at_ts = self._auto_scan_due_ts(
                        interval, time.time(), respect_persisted=True)
                    self._persist_auto_scan_next(next_at_ts)
                elif interval != last_interval:
                    next_at_ts = self._auto_scan_due_ts(
                        interval, time.time(), respect_persisted=False)
                    self._persist_auto_scan_next(next_at_ts)
                last_interval = interval
                remaining = next_at_ts - time.time()
                if remaining > 0:
                    await asyncio.sleep(min(30.0, remaining))
                    continue
                # 先把内存中的下一次推到一个间隔后：本轮抛异常时不
                # 30 秒后立刻重试同一轮；持久化仍等跑完再写，进程
                # 中途退出则旧 next_at 已过期、重启补跑。
                next_at_ts = time.time() + interval
                await self.run_auto_scan_once()
                next_at_ts = time.time() + interval
                self._persist_auto_scan_next(next_at_ts)
            except asyncio.CancelledError:
                raise
            except Exception:
                logger.exception("定时扫描调度异常")
                await asyncio.sleep(30)

    def scan_status(self) -> dict:
        with self._scan_lock:
            libraries = {
                str(lid): dict(state)
                for lid, state in sorted(self._scan_state.items())
            }
        running = any(
            state.get("status") == "running" for state in libraries.values())
        last_report = None
        for state in libraries.values():
            if state.get("report"):
                last_report = state["report"]
        return {
            "running": running,
            "libraries": libraries,
            "last_report": last_report,
            "listening": self.listening,
            "port": self.port,
            "enabled": self.enabled(),
            "auto_scan": self.auto_scan_status(),
            "people_backfill": self.people_backfill_status(),
            "media_probe": self.media_probe_status(),
        }

    # -- 演职员回填 ----------------------------------------------------------
    def people_backfill_status(self) -> dict:
        try:
            stats = self.db.ms_people_stats()
        except Exception:
            stats = {"works": 0, "fetched": 0, "pending": 0,
                     "people": 0, "links": 0}
        return {
            **stats,
            "running": bool(self._people_backfill_state.get("running")),
            "last_run_at": self._people_backfill_state.get("last_run_at", ""),
            "last_result": dict(
                self._people_backfill_state.get("last_result") or {}),
        }

    async def run_people_backfill_once(
        self, max_items: int = 200
    ) -> dict:
        """回填一轮：逐个拉 credits 写人物+链接，成功标记已拉取。

        断点续跑靠 ms_items.people_fetched_at（重启后从未标记处
        继续）；单条失败跳过（不标记，下轮重试）；条与条之间
        按 people_backfill_interval_sec 限速。返回本轮统计。
        """
        from .tmdb_meta import store_people

        result = {"processed": 0, "fetched": 0, "failed": 0, "links": 0}
        client = self.meta_client()
        if client is None:
            result["error"] = "TMDB 未配置"
            return result
        images_dir = self.data_dir / "media-images"
        after_id = 0
        while result["processed"] < max(1, int(max_items)):
            batch = self.db.ms_people_backfill_candidates(
                limit=min(50, max_items - result["processed"]),
                after_id=after_id)
            if not batch:
                break
            for row in batch:
                after_id = int(row["id"])
                result["processed"] += 1
                media_type = "tv" if str(row.get("type")) == "series" \
                    else "movie"
                try:
                    meta = await (
                        client.tv_meta(int(row["tmdb_id"]))
                        if media_type == "tv"
                        else client.movie_meta(int(row["tmdb_id"])))
                except Exception:
                    meta = None
                if meta is None or not meta.people_fetched:
                    # TMDB 详情 404（旧导入的失效 id）：终局标记，
                    # 避免每轮回填无限重试同一批条目
                    is_missing_fn = getattr(client, "is_missing", None)
                    missing = False
                    if callable(is_missing_fn):
                        try:
                            missing = bool(await is_missing_fn(
                                media_type, int(row["tmdb_id"])))
                        except Exception:
                            missing = False
                    if missing:
                        self.db.ms_mark_people_fetched(int(row["id"]))
                        result["fetched"] += 1
                        result["missing"] = result.get("missing", 0) + 1
                    else:
                        result["failed"] += 1
                else:
                    result["links"] += await store_people(
                        self.db, int(row["id"]), meta.people, images_dir,
                        downloader=self.image_downloader,
                        download=self.download_images(),
                        image_size_mode=self.image_size_mode(),
                        webp=self.image_webp())
                    self.db.ms_mark_people_fetched(int(row["id"]))
                    result["fetched"] += 1
                if self.people_backfill_interval_sec > 0:
                    await asyncio.sleep(self.people_backfill_interval_sec)
        return result

    async def _people_backfill_loop(self) -> None:
        self._people_backfill_state["running"] = True
        try:
            while True:
                result = await self.run_people_backfill_once(max_items=200)
                self._people_backfill_state["last_run_at"] = (
                    datetime.now(timezone.utc).isoformat(timespec="seconds"))
                self._people_backfill_state["last_result"] = result
                stats = self.db.ms_people_stats()
                if stats["pending"] <= 0:
                    # 全部回填完后低频复查（新入库条目由扫描直接写入）
                    await asyncio.sleep(3600)
                elif result["processed"] == 0 or result["fetched"] == 0:
                    # TMDB 不可用/整轮失败：退避后重试，避免空转打接口
                    await asyncio.sleep(600)
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("演职员回填循环异常")
        finally:
            self._people_backfill_state["running"] = False

    def start_people_backfill(self) -> bool:
        """启动后台回填（已在跑返回 False）。"""
        if self._people_backfill_task is not None \
                and not self._people_backfill_task.done():
            return False
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            return False
        self._people_backfill_task = asyncio.ensure_future(
            self._people_backfill_loop())
        return True

    # -- 播放解析 ------------------------------------------------------------
    def _playback_deps(self) -> tuple[Any, dict[str, Any]]:
        """直链缓存与网盘驱动：优先复用播放运行时，否则自建。"""
        playback = self.playback_runtime
        if playback is not None:
            cache = getattr(playback, "url_cache", None)
            drives = getattr(playback, "drives", None)
            if cache is not None and drives is not None:
                return cache, drives
        if self._own_cache is None:
            from ..playback.cache import DirectUrlCache
            from ..playback.drives.guangya_drive import GuangyaDrive
            from ..playback.drives.p115_drive import P115Drive

            expire = float(sget_int(self.settings, "url_cache_expire", 86400) or 86400)
            self._own_cache = DirectUrlCache(self.db, default_expire=expire)
            self._own_drives = {
                "115": P115Drive(self.settings),
                "guangya": GuangyaDrive(self.settings, db=self.db),
            }
        return self._own_cache, self._own_drives or {}

    def _invalidate_p115_snapshot_for(self, item_path: str) -> None:
        """115 取链失败时失效条目所在目录的扫描快照（静默失败）。"""
        try:
            from .guangya_scan import cloud_rel_path
            from .p115_scan import detect_p115_prefix, p115_api_base

            prefix = detect_p115_prefix(item_path, self.settings)
            if prefix is None:
                return
            parent = str(Path(item_path).parent)
            rel = cloud_rel_path(parent, prefix)
            base = p115_api_base(prefix, self.settings)
            api_dir = "/".join(s for s in (base, rel) if s)
            store = self._p115_snapshot_store()
            store.invalidate_path(api_dir)
            store.save()
        except Exception:
            logger.debug("115 快照失效失败（忽略）", exc_info=True)

    def _item_source(self, item: dict) -> str:
        path = str(item.get("path") or "")
        source = str(item.get("source_path") or "")
        if is_strm_path(path):
            return read_strm_source(path) or source
        return source or path

    async def resolve_stream(self, item: dict, client_ua: str = "",
                             priority: int = PRIORITY_PLAYBACK,
                             prefetch: bool = False) -> StreamDecision:
        """统一播放解析（Emby stream 与网页 stream 共用）。

        本地文件 -> file（Range 直出）；STRM http 源 -> 302；
        STRM 本地源 -> 映射直链 302；直链失败且源本地可读 -> file；
        否则 502。
        """
        if str(item.get("type") or "") not in ("movie", "episode"):
            return StreamDecision(
                kind="error", status=400, error="该条目不可播放")
        path = str(item.get("path") or "")
        source = self._item_source(item)
        if not is_strm_path(path):
            if path and Path(path).is_file():
                return StreamDecision(kind="file", path=path)
            if source and Path(source).is_file():
                return StreamDecision(kind="file", path=source)
        if is_http_url(source):
            return StreamDecision(kind="redirect", url=source, drive="http")
        if source or str(item.get("cloud_file_id") or ""):
            cache, drives = self._playback_deps()
            decision = await resolve_source_direct_url(
                source,
                mappings_json_for_db(self.db),
                effective_ua(self.settings, client_ua),
                item_name=str(item.get("name") or ""),
                cache=cache, drives=drives,
                cloud_file_id=str(item.get("cloud_file_id") or ""),
                priority=priority, prefetch=prefetch)
            if decision.action == "redirect":
                return StreamDecision(
                    kind="redirect", url=decision.url,
                    drive=decision.drive, cloud_path=decision.cloud_path,
                    prefetch_hit=bool(
                        getattr(decision, "prefetch_hit", False)),
                    cache_hit=bool(getattr(decision, "cache_hit", False)),
                    cache_path=str(getattr(decision, "cache_path", "") or ""))
            if decision.drive == "115":
                # 115 取链失败：清所在目录快照，下轮扫描重列自愈
                self._invalidate_p115_snapshot_for(path)
            if Path(source).is_file():
                return StreamDecision(kind="file", path=source)
            return StreamDecision(
                kind="error", status=502,
                error=decision.error or "直链解析失败",
                drive=decision.drive, cloud_path=decision.cloud_path)
        if path and Path(path).is_file():
            return StreamDecision(kind="file", path=path)
        return StreamDecision(kind="error", status=502, error="媒体源不可用")

    # -- 直链预解析（起播提速） ------------------------------------------------
    def _prefetch_next_enabled(self) -> bool:
        raw = sget(self.settings, "prefetch_next_episode", "1")
        return raw.strip().lower() not in ("0", "false", "no", "off", "")

    def next_episode_item(self, item: dict) -> dict | None:
        """同剧下一集（跨季）：本季后续集优先，否则下一季首集。

        多版本感知：同集双源只算一集，返回下一组的主条目
        （预取/网页下一集不重复指向同集副版本）。
        """
        if str(item.get("type") or "") != "episode":
            return None
        season_id = item.get("parent_id")
        if not season_id:
            return None
        current_no = int(item.get("episode_no") or 0)
        siblings = [e for e in self.db.ms_children(int(season_id))
                    if str(e.get("type") or "") == "episode"]
        later = [
            e for e in siblings
            if int(e.get("episode_no") or 0) > current_no]
        if later:
            later.sort(key=lambda e: (
                int(e.get("episode_no") or 0), int(e.get("id") or 0)))
            return self._group_primary(later[0])
        season = self.db.ms_get_item(int(season_id))
        if season is None or not season.get("parent_id"):
            return None
        seasons = [s for s in self.db.ms_children(int(season["parent_id"]))
                   if str(s.get("type") or "") == "season"]
        current_season_no = int(season.get("season_no") or 0)
        seasons.sort(key=lambda s: int(s.get("season_no") or 0))
        for candidate in seasons:
            if int(candidate.get("season_no") or 0) <= current_season_no:
                continue
            episodes = [e for e in self.db.ms_children(int(candidate["id"]))
                        if str(e.get("type") or "") == "episode"]
            if episodes:
                episodes.sort(key=lambda e: (
                    int(e.get("episode_no") or 0), int(e.get("id") or 0)))
                return self._group_primary(episodes[0])
        return None

    def _group_primary(self, item: dict) -> dict:
        """条目所属多版本组主条目行（解析失败返回自身）。"""
        try:
            group = self.db.ms_version_group(int(item["id"]))
            if group:
                return group[0]
        except Exception:
            logger.exception("多版本主条目解析失败 item=%s", item.get("id"))
        return item

    def prefetch_playback(self, item: dict, client_ua: str = "",
                          include_current: bool = True) -> bool:
        """PlaybackInfo 后台预解析：本集直链入缓存 + 预取下一集。

        不阻塞 PlaybackInfo 返回；预解析失败静默（stream 请求时
        再走正常解析）。同一条目并发只预解析一次。
        ``include_current=False`` 供 stream 请求触发（本集已在
        播放，只需把下一集的预取窗口重置到起播时刻）。
        """
        item_id = int(item.get("id") or 0)
        if not item_id or str(item.get("type") or "") not in ("movie", "episode"):
            return False
        if item_id in self._prefetching:
            return False
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            return False
        self._prefetching.add(item_id)
        task = asyncio.ensure_future(
            self._prefetch(item, client_ua, include_current))
        self._prefetch_tasks.add(task)
        task.add_done_callback(self._prefetch_tasks.discard)
        return True

    async def _prefetch(self, item: dict, client_ua: str,
                        include_current: bool = True) -> None:
        item_id = int(item.get("id") or 0)
        try:
            # 本集预解析走播放通道（与 stream 同键 single-flight 合并）；
            # 下一集预取走批处理通道，不抢本集起播。
            if include_current:
                await self._prefetch_one(item, client_ua, PRIORITY_PLAYBACK)
            if self._prefetch_next_enabled():
                nxt = self.next_episode_item(item)
                if nxt is not None:
                    marked = await self._prefetch_one(
                        nxt, client_ua, PRIORITY_BATCH)
                    if marked is not None:
                        self._schedule_prefetch_refresh(
                            nxt, client_ua, marked[0], marked[1])
        except Exception:
            logger.debug("直链预解析失败：条目 %d", item_id, exc_info=True)
        finally:
            self._prefetching.discard(item_id)

    async def _prefetch_one(self, item: dict, client_ua: str,
                            priority: int = PRIORITY_PLAYBACK
                            ) -> tuple[str, str] | None:
        """预取一条并标记；返回 (drive, cache_path) 供续命排程。"""
        decision = await self.resolve_stream(
            item, client_ua, priority, prefetch=True)
        if decision.kind != "redirect" or not decision.drive \
                or decision.drive == "http":
            return None
        cache, _drives = self._playback_deps()
        # 标记键必须与实际缓存键一致：优先用决策回传的 cache_path
        # （id 分支失败回落路径分支时按 cloud_file_id 猜键会猜错）。
        mark_path = decision.cache_path
        if not mark_path:
            cloud_file_id = str(item.get("cloud_file_id") or "")
            if cloud_file_id and decision.drive == "guangya":
                mark_path = f"id:{cloud_file_id}"
            elif cloud_file_id and decision.drive == "115":
                mark_path = f"pc:{cloud_file_id}"
            else:
                mark_path = decision.cloud_path
        cache.mark_prefetched(
            decision.drive, mark_path, effective_ua(self.settings, client_ua))
        return decision.drive, mark_path

    def _schedule_prefetch_refresh(self, item: dict, client_ua: str,
                                   drive: str, mark_path: str) -> None:
        """短 TTL 链（光鸭约 10 分钟缓存）下一集预取的续命排程。

        下一集通常在本集播完后才播，预取窗口若只在起播时开一次，
        链在用户到达下一集前必然过期。条目仍处于预热标记状态时，
        在过期前 2 分钟重新取链续命，直到被播放消费或续命上限。
        """
        item_id = int(item.get("id") or 0)
        if not item_id or item_id in self._prefetch_refreshing:
            return
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            return
        self._prefetch_refreshing.add(item_id)
        task = asyncio.ensure_future(
            self._prefetch_refresh_loop(item, client_ua, drive, mark_path))
        self._prefetch_tasks.add(task)
        task.add_done_callback(self._prefetch_tasks.discard)

    async def _prefetch_refresh_loop(self, item: dict, client_ua: str,
                                     drive: str, mark_path: str) -> None:
        item_id = int(item.get("id") or 0)
        ua = effective_ua(self.settings, client_ua)
        try:
            for _ in range(24):
                cache, _drives = self._playback_deps()
                if not cache.is_prefetched(drive, mark_path, ua):
                    return  # 已被播放消费
                remaining = cache.ttl_remaining(drive, mark_path, ua)
                if remaining is None:
                    return
                if remaining >= 3600:
                    return  # 长 TTL 链无需续命
                await asyncio.sleep(max(1.0, remaining - 120.0))
                if not cache.is_prefetched(drive, mark_path, ua):
                    return  # 已被播放消费
                cache.expire_entry(drive, mark_path, ua)
                marked = await self._prefetch_one(
                    item, client_ua, PRIORITY_BATCH)
                if marked is None:
                    return
                drive, mark_path = marked
        except Exception:
            logger.debug("预热续命失败：条目 %d", item_id, exc_info=True)
        finally:
            self._prefetch_refreshing.discard(item_id)

    # -- 播放状态 ------------------------------------------------------------
    def apply_playback_event(
        self, user_id: int, item_id: int, event: str,
        position_ticks: int | None = None,
    ) -> dict:
        """播放事件 -> playstate 更新（Emby Sessions 与网页进度共用）。

        playing/progress 存位置；stopped 时位置 >= 90% 时长判定看完
        （无时长信息时按 position>0 判定），看完后 play_count+1 且
        位置清零；未看完保留位置供续播。多版本：上报任一版本 id
        均落到组主条目，进度全组共享。
        """
        primary_id = int(item_id)
        try:
            resolved = self.db.ms_version_primary_id(int(item_id))
            if resolved:
                primary_id = int(resolved)
        except Exception:
            logger.exception("多版本主条目解析失败 item=%s", item_id)
        item = self.db.ms_get_item(primary_id) or {}
        runtime = int(item.get("runtime_ticks") or 0)
        current = self.db.ms_get_playstate(int(user_id), primary_id) or {}
        position = (
            int(position_ticks) if position_ticks is not None
            else int(current.get("position_ticks") or 0))
        event = str(event or "").strip().lower()
        if event in ("playing", "progress", "start"):
            return self.db.ms_upsert_playstate(
                int(user_id), primary_id, position_ticks=position,
                last_played_at=now_iso())
        if event in ("stopped", "stop", "ended"):
            if runtime > 0:
                finished = position >= int(runtime * 0.9)
            else:
                finished = position > 0
            if finished:
                return self.db.ms_upsert_playstate(
                    int(user_id), primary_id, position_ticks=0,
                    play_count=int(current.get("play_count") or 0) + 1,
                    played=True, last_played_at=now_iso())
            return self.db.ms_upsert_playstate(
                int(user_id), primary_id, position_ticks=position,
                last_played_at=now_iso())
        return self.db.ms_upsert_playstate(
            int(user_id), primary_id, position_ticks=position,
            last_played_at=now_iso())

    def default_media_user(self) -> dict | None:
        users = self.db.ms_list_users()
        return users[0] if users else None

    # -- 图片 ----------------------------------------------------------------
    def image_file(self, item: dict, image_type: str) -> Path | None:
        """条目图片文件定位（含季/剧回退）；无图返回 None。"""
        image_type = str(image_type or "").strip().lower()
        if image_type not in ("primary", "backdrop"):
            return None
        candidates: list[str] = []
        if image_type == "primary":
            candidates = [
                str(item.get("poster_path") or ""),
                str(item.get("season_poster_path") or ""),
                str(item.get("series_poster_path") or ""),
            ]
        else:
            candidates = [
                str(item.get("backdrop_path") or ""),
                str(item.get("series_backdrop_path") or ""),
            ]
        # 查询未附带关联字段时按父级链补查
        if not any(candidates):
            parent_id = item.get("parent_id")
            depth = 0
            while parent_id and depth < 3:
                parent = self.db.ms_get_item(int(parent_id))
                if parent is None:
                    break
                rel = (str(parent.get("poster_path") or "")
                       if image_type == "primary"
                       else str(parent.get("backdrop_path") or ""))
                if rel:
                    candidates.append(rel)
                    break
                parent_id = parent.get("parent_id")
                depth += 1
        for rel in candidates:
            if not rel:
                continue
            path = self.data_dir / rel
            if path.is_file():
                return path
        return None

    # 网页海报墙尺寸档位：原图海报 w500 均约 160KB，移动端
    # 4 列网格实际只需约 185px 宽；按需生成 WebP 变体并缓存，
    # 首屏图片字节可降至约 1/6。原图宽度不大于档位时直用原图。
    IMAGE_VARIANT_WIDTHS = (185, 342, 780)

    def image_variant(self, path: Path, width: int) -> Path:
        """返回指定宽度的图片变体路径（生成并缓存）；失败回原图。"""
        if width not in self.IMAGE_VARIANT_WIDTHS:
            return path
        try:
            variant_dir = path.parent / "variants"
            variant = variant_dir / f"{path.stem}__w{width}.webp"
            if variant.is_file() and \
                    variant.stat().st_mtime >= path.stat().st_mtime:
                # LRU touch：节流更新 mtime 使其≈最近使用（每日
                # 变体淘汰按 mtime 最旧先删）；每小时至多写一次
                try:
                    if time.time() - variant.stat().st_mtime > 3600:
                        os.utime(variant, None)
                except OSError:
                    pass
                return variant
            from PIL import Image

            with Image.open(path) as im:
                if im.width <= width:
                    return path
                ratio = width / im.width
                resized = im.convert("RGB").resize(
                    (width, max(1, round(im.height * ratio))),
                    Image.LANCZOS)
            variant_dir.mkdir(parents=True, exist_ok=True)
            tmp = variant.with_suffix(".tmp.webp")
            resized.save(tmp, "WEBP", quality=80)
            tmp.replace(variant)
            return variant
        except Exception:
            return path

    # -- 媒体库封面（2x2 蒙太奇） ------------------------------------------
    COVER_WIDTH = 800
    COVER_HEIGHT = 450
    COVER_MAX_AGE_SEC = 24 * 3600

    def _library_cover_path(self, library_id: int) -> Path:
        return (self.data_dir / "media-images" / "libraries"
                / f"{int(library_id)}.webp")

    def _library_poster_files(
            self, library_id: int, limit: int = 4) -> list[Path]:
        """库内最近入库且有 poster 文件的 movie/series 海报路径。"""
        rows = self.db.query_all(
            "SELECT poster_path FROM ms_items WHERE library_id=? "
            "AND type IN ('movie', 'series') AND poster_path<>'' "
            "ORDER BY added_at DESC, id DESC LIMIT 24",
            (int(library_id),))
        files: list[Path] = []
        for row in rows:
            path = self.data_dir / str(row["poster_path"])
            if path.is_file():
                files.append(path)
            if len(files) >= limit:
                break
        return files

    def _library_cover_stale(self, library_id: int, path: Path) -> bool:
        """封面过期判定：文件缺失/超 24h/库 generation 已变化。

        generation 是进程内计数器，重启后归零：本进程尚无条目写入
        （current==0）时与落盘旧值的差异不代表条目变化过，只按
        文件年龄判定——否则每次重启全部库封面都被误判过期并在
        首击窗口内并发重生成（PIL 蒙太奇抢 0.4 核 CPU）。
        本进程发生写入后（current>0）恢复代际比对，24h 年龄
        上限兜底跨重启的极端碰撞。
        """
        try:
            stat = path.stat()
        except OSError:
            return True
        if time.time() - stat.st_mtime > self.COVER_MAX_AGE_SEC:
            return True
        gen_file = path.with_suffix(".gen")
        try:
            stored = gen_file.read_text(encoding="utf-8").strip()
        except OSError:
            return True
        try:
            current = int(self.db.ms_items_generation())
        except Exception:
            return False
        if current == 0:
            return False
        return stored != str(current)

    def generate_library_cover(self, library_id: int) -> Path | None:
        """同步生成库封面：4 张海报 2x2 蒙太奇，不足 4 张单图裁切。

        输出 800x450 WebP（无 WebP 支持时 JPEG 同名 .webp 路径
        仍写 JPEG 字节由端点按内容下发——实际改写 .jpg 并清理旧
        .webp）。库内无海报返回 None；失败只记日志。
        """
        posters = self._library_poster_files(library_id, limit=4)
        if not posters:
            return None
        try:
            from PIL import Image

            def _crop_fill(img: Any, width: int, height: int) -> Any:
                img = img.convert("RGB")
                scale = max(width / img.width, height / img.height)
                resized = img.resize(
                    (max(1, round(img.width * scale)),
                     max(1, round(img.height * scale))),
                    Image.LANCZOS)
                left = (resized.width - width) // 2
                top = (resized.height - height) // 2
                return resized.crop(
                    (left, top, left + width, top + height))

            canvas = Image.new(
                "RGB", (self.COVER_WIDTH, self.COVER_HEIGHT), (24, 24, 28))
            if len(posters) >= 4:
                cell_w, cell_h = self.COVER_WIDTH // 2, self.COVER_HEIGHT // 2
                for index, poster in enumerate(posters[:4]):
                    with Image.open(poster) as img:
                        cell = _crop_fill(img, cell_w, cell_h)
                    canvas.paste(
                        cell, ((index % 2) * cell_w, (index // 2) * cell_h))
            else:
                with Image.open(posters[0]) as img:
                    canvas = _crop_fill(
                        img, self.COVER_WIDTH, self.COVER_HEIGHT)
            dest = self._library_cover_path(library_id)
            dest.parent.mkdir(parents=True, exist_ok=True)
            # 临时名带线程号：后台生成与端点同步生成并发时不互踩
            tmp = dest.with_suffix(f".{threading.get_ident()}.tmp")
            from .tmdb_meta import webp_supported

            if webp_supported():
                canvas.save(tmp, format="WEBP", quality=82, method=4)
            else:
                dest = dest.with_suffix(".jpg")
                tmp = dest.with_suffix(f".{threading.get_ident()}.tmp")
                canvas.save(tmp, format="JPEG", quality=85)
            tmp.replace(dest)
            try:
                dest.with_suffix(".gen").write_text(
                    str(self.db.ms_items_generation()), encoding="utf-8")
            except Exception:
                pass
            return dest
        except Exception:
            logger.exception("媒体库封面生成失败 library=%s", library_id)
            return None

    def _schedule_library_cover(self, library_id: int) -> None:
        """后台线程生成封面（同库并发只跑一次，失败静默）。"""
        lid = int(library_id)
        with self._cover_lock:
            if lid in self._cover_generating:
                return
            self._cover_generating.add(lid)

        def _run() -> None:
            try:
                self.generate_library_cover(lid)
            finally:
                with self._cover_lock:
                    self._cover_generating.discard(lid)

        threading.Thread(
            target=_run, name=f"library-cover-{lid}", daemon=True).start()

    def library_cover_file(
            self, library_id: int, generate: bool = True) -> Path | None:
        """库封面文件：已有直接返回（过期后台重生成）；
        缺失时同步生成（图片端点用），无海报返回 None。"""
        dest = self._library_cover_path(library_id)
        if not dest.is_file():
            jpg = dest.with_suffix(".jpg")
            if jpg.is_file():
                dest = jpg
        if dest.is_file():
            if self._library_cover_stale(library_id, dest):
                self._schedule_library_cover(library_id)
            return dest
        if not generate:
            self._schedule_library_cover(library_id)
            return None
        return self.generate_library_cover(library_id)

    def library_cover_tag(self, library_id: int) -> str:
        """库封面 DTO tag：已有封面用 mtime 派生；未生成但库内有
        海报时给占位 tag（播放器取图时端点同步生成）并后台生成；
        无海报返回空串（DTO 不带 tag）。"""
        dest = self._library_cover_path(library_id)
        if not dest.is_file():
            jpg = dest.with_suffix(".jpg")
            if jpg.is_file():
                dest = jpg
        if dest.is_file():
            if self._library_cover_stale(library_id, dest):
                self._schedule_library_cover(library_id)
            return f"{dest.stat().st_mtime_ns:x}"[:16]
        if self._library_poster_files(library_id, limit=1):
            self._schedule_library_cover(library_id)
            try:
                generation = self.db.ms_items_generation()
            except Exception:
                generation = 0
            return f"cover-{int(library_id)}-{generation}"
        return ""

    def library_image_file(self, library_id: int) -> Path | None:
        cover = self.library_cover_file(library_id)
        if cover is not None:
            return cover
        rows = self.db.query_all(
            "SELECT poster_path FROM ms_items WHERE library_id=? "
            "AND poster_path<>'' ORDER BY added_at DESC, id DESC LIMIT 1",
            (int(library_id),))
        if not rows:
            return None
        path = self.data_dir / str(rows[0]["poster_path"])
        return path if path.is_file() else None

    # -- 时长/媒体流懒探测 -----------------------------------------------------
    def media_probe_enabled(self) -> bool:
        return sget_bool(self.settings, "media_probe_enabled", True)

    def _streams_probe_due(self, media_info: dict | None) -> bool:
        """无真实流且失败标记已满 7 天（或从未探测）时才需探测。"""
        if media_info and media_info.get("streams"):
            return False
        probed_at = str((media_info or {}).get("probed_at") or "")
        if not probed_at:
            return True
        try:
            probed = datetime.fromisoformat(
                probed_at.replace("Z", "+00:00"))
            if probed.tzinfo is None:
                probed = probed.replace(tzinfo=timezone.utc)
        except ValueError:
            return True
        return (datetime.now(timezone.utc) - probed).total_seconds() \
            >= MEDIA_PROBE_RETRY_SEC

    def _schedule_probe(self, item_id: int) -> bool:
        if item_id in self._probing:
            return False
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            return False
        self._probing.add(item_id)
        task = asyncio.ensure_future(self._probe(item_id))
        # 保持强引用，避免任务在完成前被 GC 回收（asyncio 已知坑）
        self._probe_tasks.add(task)
        task.add_done_callback(self._probe_tasks.discard)
        return True

    def maybe_probe(self, item: dict) -> bool:
        """PlaybackInfo 触发的后台探测（时长 + 媒体流，不阻塞返回）。

        时长为 0 未探测过、或无真实媒体流时安排一次 ffprobe
        （同一次探测同时补时长与流）；无 ffprobe 时跳过不打标记。
        """
        item_id = int(item.get("id") or 0)
        if not item_id or str(item.get("type") or "") not in (
                "movie", "episode"):
            return False
        if not self.ffprobe_path:
            return False
        needs_runtime = False
        if int(item.get("runtime_ticks") or 0) <= 0:
            probed_at = str(item.get("runtime_probed_at") or "")
            updated_at = str(item.get("updated_at") or "")
            needs_runtime = not (probed_at and probed_at >= updated_at)
        needs_streams = self.media_probe_enabled() and \
            self._streams_probe_due(
                self.db.ms_get_media_streams(item_id))
        if not needs_runtime and not needs_streams:
            return False
        return self._schedule_probe(item_id)

    def maybe_probe_media_streams(
        self, item: dict, media_info: dict | None = None
    ) -> bool:
        """详情/PlaybackInfo 命中无真实流条目时后台探测（不阻塞）。"""
        item_id = int(item.get("id") or 0)
        if not item_id or str(item.get("type") or "") not in (
                "movie", "episode"):
            return False
        if not self.ffprobe_path or not self.media_probe_enabled():
            return False
        if media_info is None:
            media_info = self.db.ms_get_media_streams(item_id)
        if not self._streams_probe_due(media_info):
            return False
        return self._schedule_probe(item_id)

    async def _probe(self, item_id: int) -> None:
        if self._probe_sem is None:
            self._probe_sem = asyncio.Semaphore(1)
        try:
            async with self._probe_sem:
                item = self.db.ms_get_item(item_id)
                if item is None:
                    return
                needs_runtime = int(item.get("runtime_ticks") or 0) <= 0
                media_info = self.db.ms_get_media_streams(item_id)
                needs_streams = self.media_probe_enabled() and \
                    self._streams_probe_due(media_info)
                if not needs_runtime and not needs_streams:
                    return
                target = await self._probe_target(item)
                media = await self._ffprobe_media(target) if target else None
                if media and media.get("streams"):
                    if needs_streams:
                        self.db.ms_set_media_streams(
                            item_id, media["streams"],
                            size_bytes=media.get("size_bytes"),
                            container=str(media.get("container") or ""),
                            bitrate=media.get("bitrate"),
                            probed_at=now_iso(), source="ffprobe")
                    ticks = int(media.get("duration_ticks") or 0)
                    if needs_runtime:
                        self.db.ms_update_item_runtime(
                            item_id, ticks, now_iso())
                    if ticks:
                        logger.info(
                            "媒体探测完成：条目 %d -> %d ticks，%d 条流",
                            item_id, ticks, len(media["streams"]))
                    return
                # 探测失败：时长能取则取（无流但有时长），媒体流打
                # 失败标记（7 天后重试）
                if needs_runtime:
                    ticks = int((media or {}).get("duration_ticks") or 0)
                    self.db.ms_update_item_runtime(item_id, ticks, now_iso())
                if needs_streams:
                    self.db.ms_mark_media_streams_probe_failed(item_id)
        except Exception:
            logger.debug("媒体探测失败：条目 %d", item_id, exc_info=True)
            try:
                item = self.db.ms_get_item(item_id)
                if item is not None and int(
                        item.get("runtime_ticks") or 0) <= 0:
                    self.db.ms_update_item_runtime(item_id, 0, now_iso())
                if self.media_probe_enabled():
                    self.db.ms_mark_media_streams_probe_failed(item_id)
            except Exception:
                pass
        finally:
            self._probing.discard(item_id)

    async def _probe_target(self, item: dict) -> str:
        source = self._item_source(item)
        if source and Path(source).is_file():
            return source
        path = str(item.get("path") or "")
        if path and Path(path).is_file() and not is_strm_path(path):
            return path
        if is_http_url(source):
            return source
        if source or str(item.get("cloud_file_id") or ""):
            cache, drives = self._playback_deps()
            decision = await resolve_source_direct_url(
                source, mappings_json_for_db(self.db),
                effective_ua(self.settings, ""),
                item_name=str(item.get("name") or ""),
                cache=cache, drives=drives,
                cloud_file_id=str(item.get("cloud_file_id") or ""),
                priority=PRIORITY_BATCH)
            if decision.action == "redirect":
                return decision.url
        return ""

    async def _ffprobe_media(self, target: str) -> dict | None:
        """ffprobe 读流+格式（只读头部，20 秒超时）；失败返回 None。"""
        from .media_streams import streams_from_ffprobe

        if not self.ffprobe_path or not target:
            return None
        try:
            proc = await asyncio.create_subprocess_exec(
                self.ffprobe_path, "-v", "error",
                "-show_streams", "-show_format", "-of", "json", target,
                stdout=asyncio.subprocess.PIPE,
                stderr=asyncio.subprocess.DEVNULL)
            stdout, _stderr = await asyncio.wait_for(
                proc.communicate(), timeout=PROBE_TIMEOUT_SEC)
        except Exception:
            return None
        try:
            data = json.loads(stdout.decode("utf-8", errors="ignore") or "{}")
        except (TypeError, ValueError):
            return None
        media = streams_from_ffprobe(data)
        return media if isinstance(data, dict) and data else None


    # -- 媒体流探测回填 --------------------------------------------------------
    def media_probe_status(self) -> dict:
        try:
            stats = self.db.ms_media_streams_stats()
        except Exception:
            stats = {"playable": 0, "with_streams": 0,
                     "pending": 0, "failed": 0}
        return {
            **stats,
            "enabled": self.media_probe_enabled(),
            "ffprobe": bool(self.ffprobe_path),
            "running": bool(self._media_probe_backfill_state.get("running")),
            "last_run_at": self._media_probe_backfill_state.get(
                "last_run_at", ""),
            "last_result": dict(
                self._media_probe_backfill_state.get("last_result") or {}),
        }

    async def run_media_probe_backfill_once(
        self, max_items: int = 20
    ) -> dict:
        """回填一轮：单并发逐个探测无真实流条目，负载高时跳过。

        断点靠 ms_media_streams（成功落流、失败打标记 7 天重试）；
        直链解析走批处理优先级通道，不抢播放起播。
        """
        result = {"processed": 0, "probed": 0, "failed": 0, "skipped": 0}
        if not self.media_probe_enabled():
            result["error"] = "media_probe_enabled 关闭"
            return result
        if not self.ffprobe_path:
            result["error"] = "ffprobe 未安装"
            return result
        if _loadavg1() > AUTO_SCAN_LOAD_LIMIT:
            result["skipped"] = 1
            result["error"] = "负载过高跳过本轮"
            return result
        candidates = self.db.ms_items_missing_streams(
            limit=max(1, int(max_items)))
        for item in candidates:
            if _loadavg1() > AUTO_SCAN_LOAD_LIMIT:
                result["skipped"] += 1
                break
            item_id = int(item["id"])
            result["processed"] += 1
            await self._probe(item_id)
            info = self.db.ms_get_media_streams(item_id)
            if info and info.get("streams"):
                result["probed"] += 1
            else:
                result["failed"] += 1
            if self.media_probe_backfill_interval_sec > 0:
                await asyncio.sleep(self.media_probe_backfill_interval_sec)
        return result

    async def _media_probe_backfill_loop(self) -> None:
        self._media_probe_backfill_state["running"] = True
        try:
            while True:
                result = await self.run_media_probe_backfill_once(
                    max_items=20)
                self._media_probe_backfill_state["last_run_at"] = (
                    datetime.now(timezone.utc).isoformat(timespec="seconds"))
                self._media_probe_backfill_state["last_result"] = result
                if result["processed"] == 0:
                    # 无待探测（或 ffprobe/开关未就绪）：低频复查
                    await asyncio.sleep(3600)
                elif result["probed"] == 0:
                    await asyncio.sleep(600)
                else:
                    await asyncio.sleep(30)
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("媒体流探测回填循环异常")
        finally:
            self._media_probe_backfill_state["running"] = False

    def start_media_probe_backfill(self) -> bool:
        """启动媒体流探测回填（已在跑返回 False）。"""
        if self._media_probe_backfill_task is not None \
                and not self._media_probe_backfill_task.done():
            return False
        try:
            asyncio.get_running_loop()
        except RuntimeError:
            return False
        self._media_probe_backfill_task = asyncio.ensure_future(
            self._media_probe_backfill_loop())
        return True

    # -- Emby 数据导入 ---------------------------------------------------------
    def emby_import_report(
        self, emby_db_path: str, metadata_dir: str | None = None,
        auth_db_path: str | None = None,
    ) -> dict:
        from .emby_import import inspect_emby_library

        return inspect_emby_library(
            emby_db_path, metadata_dir=metadata_dir, auth_db_path=auth_db_path)

    def import_emby(
        self, emby_db_path: str, metadata_dir: str | None = None,
        target_user: str | None = None, dry_run: bool = False,
        auth_db_path: str | None = None,
    ) -> dict:
        from .emby_import import import_emby_library

        return import_emby_library(
            self.db, self.settings, self.data_dir, emby_db_path,
            metadata_dir=metadata_dir, target_user=target_user,
            dry_run=dry_run, tmdb_client=self.meta_client(),
            auth_db_path=auth_db_path,
            image_downloader=self.image_downloader,
            download_images=self.download_images(),
            image_size_mode=self.image_size_mode(),
            image_webp=self.image_webp())


def build_runtime(
    db: Database, settings: Any, data_dir: str | Path,
    license_manager: Any = None, playback_runtime: Any = None,
    tmdb_client: Any = None, image_downloader: Any = None,
    download_images: bool | None = None,
    image_size_mode: str | None = None,
) -> MediaServerRuntime:
    return MediaServerRuntime(
        db, settings, data_dir, license_manager=license_manager,
        playback_runtime=playback_runtime, tmdb_client=tmdb_client,
        image_downloader=image_downloader, download_images=download_images,
        image_size_mode=image_size_mode)
