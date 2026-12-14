"""媒体服务端单独面板（/media-server，管理员登录后可见）。

与设置中心「媒体服务端」一节互补：设置页管配置项，本面板管日常
运维——概览计数、媒体库扫描与根目录、演职员回填、媒体用户与
API Key、播放活动、图片维护。扫描端点：POST .../libraries/{id}/scan
（force_full=1 强制全量须同时 confirm=1 防误触，缺确认不启动）、
.../scan/cancel 取消、.../scan/pause|resume|retry 暂停/恢复/重试、
.../scan/subtree {path} 局部扫描、POST .../items/{id}/scan 单条目
局部扫描、scan-all / scan-all/cancel 为全库版；按库计划
POST .../libraries/{id}/scan-schedule {schedule}（''=跟随全局、
off、6h/24h、03:30 每日），本地监听 POST .../libraries/{id}/watch
{enabled}（仅本地根）。状态接口 libraries[] 含 scan_force_full/
scan_cancel_requested/scan_pending_force_full/scan_paused/
scan_last_params/scan_schedule/watch_enabled/watching。
写操作与设置中心一致走主应用
AuthMiddleware 管理员会话守卫（本应用无独立 CSRF 令牌机制，
表单同源 POST 与设置中心同口径）。

轮询接口 /media-server/api/status：重计数部分 30 秒 SWR 缓存
（结构代际判定，过期/代际变化先回旧值、后台单飞刷新），扫描
进度等内存态每请求实时叠加，不触发同步重查询；图片目录统计
10 分钟缓存（后台线程刷新，A2 优化：15.7 万文件全 walk 不再
每分钟跑）。
"""

from __future__ import annotations

import asyncio
import logging
import os
import threading
import time
from pathlib import Path
from typing import Any

from fastapi import APIRouter, File, Request, UploadFile
from fastapi.responses import JSONResponse, RedirectResponse
from ..web_util import redirect_to, render_page

logger = logging.getLogger("mymedia.mediaserver.panel")

router = APIRouter()

# 上屏中文标签（内部值 movies/idle/mixed 等不直接展示）
LIB_TYPE_LABELS = {"movies": "电影", "tvshows": "剧集", "mixed": "混合",
                   "homevideos": "家庭视频",
                   "movie": "电影", "tv": "剧集"}
SCAN_STATUS_LABELS = {"idle": "空闲", "running": "扫描中", "queued": "排队中",
                      "pending": "排队中", "error": "出错", "failed": "失败",
                      "done": "已完成", "completed": "已完成",
                      "paused": "已暂停",
                      "cancelled": "已取消", "cancelling": "取消中"}
SCAN_PHASE_LABELS = {"listing": "列目录", "scanning": "扫描中",
                     "upsert": "入库",
                     "deleting": "清理失效条目", "indexing": "建索引"}


# 图片目录统计缓存（10 分钟，A2 优化原 60 秒）：面板请求不触发
# 全目录遍历，过期时后台线程刷新、本次先回旧值。图片增删后
# 统计至多滞后 10 分钟（删孤儿等写操作会主动失效，见下方端点）。
IMAGE_DIR_CACHE_TTL_SEC = 600.0
_image_dir_cache: dict[str, Any] = {"at": 0.0, "data": None}
_image_dir_lock = threading.Lock()
_image_dir_refreshing = False

# 根目录覆盖警告缓存：按 (library_id, 结构代际) 60 秒。覆盖只
# 依赖条目与根目录（结构写），播放进度写（items 代际）不再冲掉它。
_coverage_cache: dict[tuple, tuple[float, dict]] = {}

# status 重计数 SWR 缓存（A2 优化）：counts/各库计数与覆盖/
# people/playback/image_dir 的聚合查询在扫描与播放进度持续写
# 代际时恒冷（NAS 220-513ms/轮询）。改为 30 秒新鲜窗 + 结构
# 代际判定：过期或代际变化先回旧值并后台单飞刷新，旧值年龄
# 超过 SWR 上限才同步重算。扫描进度等内存态不入缓存、每请求
# 实时叠加，轮询进度不冻结。
STATUS_CACHE_TTL_SEC = 30.0
STATUS_SWR_TTL_SEC = 300.0
_status_cache: dict[str, Any] = {
    "at": 0.0, "gen": None, "data": None, "db": None, "data_dir": ""}
_status_cache_lock = threading.Lock()
_status_compute_lock = threading.Lock()
_status_refreshing = False


def _db(request: Request) -> Any:
    return request.app.state.db


def _settings(request: Request) -> Any:
    return request.app.state.settings


def _runtime(request: Request) -> Any:
    state = request.app.state
    runtime = getattr(state, "mediaserver", None) or getattr(
        state, "media_server", None)
    if runtime is not None:
        return runtime
    try:
        from .runtime import build_runtime

        runtime = build_runtime(
            state.db, state.settings, getattr(state, "data_dir", "./data"),
            license_manager=getattr(state, "license_manager", None),
            playback_runtime=getattr(state, "playback", None))
        state.mediaserver = runtime
        return runtime
    except Exception:
        logger.exception("媒体服务端运行时构建失败")
        return None


def _redirect(msg: str | None = None, err: str | None = None,
              anchor: str = "") -> RedirectResponse:
    return redirect_to("/media-server", msg, err, anchor=anchor or None)


def _render(request: Request, name: str, **ctx: Any):
    username = ""
    try:
        from ..main import _username

        username = _username(request)
    except Exception:
        pass
    return render_page(request, name, username=username, **ctx)


def _structure_generation(db: Any) -> int:
    fn = getattr(db, "ms_structure_generation", None) or getattr(
        db, "ms_items_generation", None)
    try:
        return int(fn()) if callable(fn) else 0
    except Exception:
        return 0


def _coverage(db: Any, library_id: int) -> dict:
    key = (int(library_id), _structure_generation(db))
    hit = _coverage_cache.get(key)
    if hit is not None and time.monotonic() - hit[0] < 60.0:
        return hit[1]
    try:
        data = db.ms_library_root_coverage(int(library_id))
    except Exception:
        data = {"roots": [], "total": 0, "uncovered": 0,
                "uncovered_samples": []}
    if len(_coverage_cache) > 64:
        _coverage_cache.clear()
    _coverage_cache[key] = (time.monotonic(), data)
    return data


def _image_dir_stats(data_dir: Any) -> dict[str, Any]:
    """media-images 目录大小/文件数（10 分钟缓存，后台刷新）。"""
    global _image_dir_refreshing
    images_dir = Path(str(data_dir)) / "media-images"
    now = time.monotonic()
    with _image_dir_lock:
        cached = _image_dir_cache.get("data")
        fresh = cached is not None and \
            now - _image_dir_cache["at"] < IMAGE_DIR_CACHE_TTL_SEC
        need_refresh = not fresh and not _image_dir_refreshing
        if need_refresh:
            _image_dir_refreshing = True

    def _compute() -> dict[str, Any]:
        # scandir 迭代（dirent 类型缓存 + entry.stat）替代
        # os.walk + Path.stat：15.7 万文件少一层路径拼接开销。
        total_files = 0
        total_bytes = 0
        exists = images_dir.is_dir()
        if exists:
            stack = [str(images_dir)]
            while stack:
                current = stack.pop()
                try:
                    entries = os.scandir(current)
                except OSError:
                    continue
                with entries:
                    for entry in entries:
                        try:
                            if entry.is_dir(follow_symlinks=False):
                                stack.append(entry.path)
                            elif entry.is_symlink() and entry.is_dir():
                                continue  # 符号链接目录不 descend/不计数（同 os.walk）
                            else:
                                total_bytes += entry.stat().st_size
                                total_files += 1
                        except OSError:
                            continue
        return {"files": total_files, "bytes": total_bytes,
                "exists": exists}

    if need_refresh:
        def _refresh() -> None:
            global _image_dir_refreshing
            try:
                data = _compute()
                with _image_dir_lock:
                    _image_dir_cache["at"] = time.monotonic()
                    _image_dir_cache["data"] = data
            except Exception:
                logger.exception("图片目录统计失败")
            finally:
                with _image_dir_lock:
                    _image_dir_refreshing = False

        # 一律后台刷新：面板/轮询请求不被全目录遍历阻塞，
        # 首次无缓存时先回占位，数秒后轮询自动补齐。
        threading.Thread(target=_refresh, daemon=True).start()
    from .image_maint import human_bytes

    data = cached or {"files": 0, "bytes": 0, "exists": False}
    return {**data, "bytes_text": human_bytes(int(data.get("bytes") or 0))}


def _scan_view(runtime: Any) -> dict[str, Any]:
    if runtime is None:
        return {"running": False, "libraries": {}, "listening": False,
                "port": None, "enabled": False, "auto_scan": {},
                "watch": {}, "people_backfill": {}}
    try:
        return runtime.scan_status()
    except Exception:
        logger.exception("扫描状态读取失败")
        return {"running": False, "libraries": {}, "listening": False,
                "port": getattr(runtime, "port", None), "enabled": False,
                "auto_scan": {}, "watch": {}, "people_backfill": {}}


def _libraries_base(db: Any) -> list[dict[str, Any]]:
    """各库静态部分（名称/根目录/计数/覆盖）：入 SWR 缓存。"""
    out: list[dict[str, Any]] = []
    for lib in db.ms_list_libraries():
        lid = int(lib["id"])
        roots = db.ms_library_roots(lib)
        coverage = _coverage(db, lid)
        lib_type = str(lib.get("lib_type") or "mixed")
        out.append({
            "id": lid,
            "name": str(lib.get("name") or ""),
            "lib_type": lib_type,
            "lib_type_label": LIB_TYPE_LABELS.get(lib_type, lib_type),
            "roots": roots,
            "roots_text": "\n".join(roots),
            "item_count": db.ms_count_items(library_id=lid),
            "image_policy": db.ms_library_image_policy(lib)
            if hasattr(db, "ms_library_image_policy") else {},
            "scan_schedule": str(lib.get("scan_schedule") or ""),
            "watch_enabled": bool(int(lib.get("watch_enabled") or 0)),
            "uncovered": int(coverage.get("uncovered") or 0),
        })
    return out


def _libraries_view(request: Request, runtime: Any,
                    scan: dict[str, Any],
                    base: list[dict[str, Any]] | None = None,
                    ) -> list[dict[str, Any]]:
    """静态基底 + 实时扫描态叠加（扫描进度不入缓存）。"""
    if base is None:
        base = _libraries_base(_db(request))
    scan_libs = scan.get("libraries") or {}
    watch_libs = scan.get("watch") or {}
    schedule_libs = (scan.get("auto_scan") or {}).get("libraries") or {}
    # 自定义封面状态每请求实时叠加（不入 SWR 缓存，上传/删除后
    # 面板立即反映）；运行时无此方法（测试假件）时视为无自定义。
    cover_getter = getattr(runtime, "custom_library_cover_file", None)
    out: list[dict[str, Any]] = []
    for entry in base:
        state = scan_libs.get(str(entry["id"])) or {}
        scan_status = str(state.get("status") or "idle")
        progress = dict(state.get("progress") or {})
        if progress.get("phase"):
            progress["phase_label"] = SCAN_PHASE_LABELS.get(
                str(progress["phase"]), str(progress["phase"]))
        cancel_requested = bool(state.get("cancel_requested"))
        status_label = SCAN_STATUS_LABELS.get(scan_status, scan_status)
        if scan_status == "running" and cancel_requested:
            status_label = SCAN_STATUS_LABELS["cancelling"]
        watch = watch_libs.get(str(entry["id"])) or {}
        schedule = schedule_libs.get(str(entry["id"])) or {}
        out.append({
            **entry,
            "scan_status": scan_status,
            "scan_status_label": status_label,
            "scan_started_at": str(state.get("started_at") or ""),
            "scan_finished_at": str(state.get("finished_at") or ""),
            "scan_error": str(state.get("error") or ""),
            "scan_pending": bool(state.get("pending")),
            "scan_force_full": bool(state.get("force_full")),
            "scan_pending_force_full": bool(
                state.get("pending_force_full")),
            "scan_cancel_requested": cancel_requested,
            "scan_paused": bool(state.get("paused")
                                or scan_status == "paused"),
            "scan_pause_requested": bool(
                state.get("pause_requested")),
            "scan_subtree": str(state.get("subtree") or ""),
            "scan_last_params": dict(state.get("last_params") or {}),
            "scan_schedule": str(
                schedule.get("schedule")
                if schedule.get("schedule") is not None
                else entry.get("scan_schedule") or ""),
            "scan_schedule_kind": str(schedule.get("kind") or ""),
            "scan_next_at": str(schedule.get("next_at") or ""),
            "scan_last_at": str(schedule.get("last_at") or ""),
            "watch_enabled": bool(
                watch.get("enabled")
                if watch.get("enabled") is not None
                else entry.get("watch_enabled")),
            "watching": bool(watch.get("watching")),
            "watch_roots": list(watch.get("roots") or []),
            "watch_backend": str(watch.get("backend") or ""),
            "progress": progress,
            "custom_cover": bool(
                callable(cover_getter)
                and cover_getter(int(entry["id"])) is not None),
        })
    return out


def _activity_view(db: Any) -> dict[str, Any]:
    rows = []
    for row in db.ms_playback_activity(limit=20):
        runtime_ticks = int(row.get("runtime_ticks") or 0)
        position = int(row.get("position_ticks") or 0)
        pct = (int(position * 100 / runtime_ticks)
               if runtime_ticks > 0 and position > 0 else 0)
        rows.append({
            "user_name": str(row.get("user_name") or ""),
            "item_id": int(row.get("item_id") or 0),
            "item_name": str(row.get("item_name") or ""),
            "item_type": str(row.get("item_type") or ""),
            "progress_pct": max(0, min(100, pct)),
            "played": bool(int(row.get("played") or 0)),
            "play_count": int(row.get("play_count") or 0),
            "last_played_at": str(row.get("last_played_at") or ""),
        })
    return {"recent": rows, "stats": db.ms_playback_stats()}


def _status_heavy_compute(db: Any, data_dir: Any) -> dict[str, Any]:
    """status 重计数部分（聚合查询）：SWR 缓存的计算函数。"""
    counts = db.ms_item_counts()
    try:
        people = db.ms_people_stats()
    except Exception:
        people = {}
    try:
        metadata = db.ms_metadata_backfill_stats()
    except Exception:
        metadata = {}
    return {
        "counts": {
            "movie": int(counts.get("movie") or 0),
            "series": int(counts.get("series") or 0),
            "season": int(counts.get("season") or 0),
            "episode": int(counts.get("episode") or 0),
            "folder": int(counts.get("folder") or 0),
            "video": int(counts.get("video") or 0),
            "person": int(counts.get("person") or 0),
            "boxset": int(counts.get("boxset") or 0),
        },
        "libraries_base": _libraries_base(db),
        "people": people,
        "metadata": metadata,
        "playback": db.ms_playback_stats(),
        "image_dir": _image_dir_stats(data_dir),
    }


def _invalidate_status_cache() -> None:
    """写操作（改根目录/删孤儿图）后主动失效，下个请求同步重算。"""
    with _status_cache_lock:
        _status_cache.update(
            {"at": 0.0, "gen": None, "data": None, "db": None,
             "data_dir": ""})


def _status_heavy_cached(db: Any, data_dir: Any) -> dict[str, Any]:
    """30 秒 SWR + 结构代际：新鲜直接回；过期/代际变化回旧值并
    后台单飞刷新；无旧值或旧值超 SWR 上限才同步重算（单飞）。"""
    global _status_refreshing
    data_dir_key = str(data_dir)
    generation = _structure_generation(db)
    now = time.monotonic()
    with _status_cache_lock:
        hit = _status_cache.get("data")
        same = _status_cache.get("db") is db and \
            _status_cache.get("data_dir") == data_dir_key
        age = now - float(_status_cache.get("at") or 0.0)
        if hit is not None and same:
            if age < STATUS_CACHE_TTL_SEC and \
                    _status_cache.get("gen") == generation:
                return hit
            if age < STATUS_SWR_TTL_SEC:
                need_refresh = not _status_refreshing
                if need_refresh:
                    _status_refreshing = True
                stale = hit
            else:
                stale = None
                need_refresh = False
        else:
            stale = None
            need_refresh = False
    if stale is not None:
        if need_refresh:
            def _refresh() -> None:
                global _status_refreshing
                try:
                    data = _status_heavy_compute(db, data_dir)
                    with _status_cache_lock:
                        # 代际记计算前的值：计算期间有新写时下个
                        # 请求再触发一轮 SWR，不误报新鲜。
                        _status_cache.update({
                            "at": time.monotonic(), "gen": generation,
                            "data": data, "db": db,
                            "data_dir": data_dir_key})
                except Exception:
                    logger.exception("status 缓存后台刷新失败")
                finally:
                    with _status_cache_lock:
                        _status_refreshing = False

            threading.Thread(
                target=_refresh, name="panel-status-refresh",
                daemon=True).start()
        return stale
    # 冷算单飞：并发冷请求只算一份，其余等结果后走缓存路径。
    with _status_compute_lock:
        with _status_cache_lock:
            hit = _status_cache.get("data")
            if hit is not None and _status_cache.get("db") is db and \
                    _status_cache.get("data_dir") == data_dir_key and \
                    time.monotonic() - float(
                        _status_cache.get("at") or 0.0) < STATUS_SWR_TTL_SEC:
                return hit
        data = _status_heavy_compute(db, data_dir)
        with _status_cache_lock:
            _status_cache.update({
                "at": time.monotonic(), "gen": generation, "data": data,
                "db": db, "data_dir": data_dir_key})
        return data


def _status_payload(request: Request) -> dict[str, Any]:
    runtime = _runtime(request)
    db = _db(request)
    scan = _scan_view(runtime)
    heavy = _status_heavy_cached(
        db, getattr(request.app.state, "data_dir", "./data"))
    # 演职员回填进度是内存态：有则实时覆盖缓存里的 DB 统计。
    people = scan.get("people_backfill") or dict(heavy.get("people") or {})
    metadata = scan.get("metadata_backfill") or dict(
        heavy.get("metadata") or {})
    return {
        "counts": dict(heavy.get("counts") or {}),
        "libraries": _libraries_view(
            request, runtime, scan, base=heavy.get("libraries_base")),
        "scan_running": bool(scan.get("running")),
        "listening": bool(scan.get("listening")),
        "port": scan.get("port"),
        "enabled": bool(scan.get("enabled")),
        "auto_scan": scan.get("auto_scan") or {},
        "watch": scan.get("watch") or {},
        "people": people,
        "metadata": metadata,
        "playback": dict(heavy.get("playback") or {}),
        "image_dir": dict(heavy.get("image_dir") or {}),
    }


@router.get("/media-server")
async def media_server_panel(request: Request):
    db = _db(request)
    settings = _settings(request)
    runtime = _runtime(request)
    status = _status_payload(request)
    users = []
    for user in db.ms_users_with_activity():
        users.append({
            "id": int(user["id"]),
            "name": str(user.get("name") or ""),
            "is_admin": bool(int(user.get("is_admin") or 0)),
            "has_password": bool(str(user.get("password_hash") or "")),
            "created_at": str(user.get("created_at") or ""),
            "last_seen": str(user.get("last_seen") or ""),
            "playstate_count": int(user.get("playstate_count") or 0),
        })
    api_keys = [{
        "id": int(k["id"]),
        "name": str(k.get("name") or ""),
        "created_at": str(k.get("created_at") or ""),
        "last_used_at": str(k.get("last_used_at") or ""),
    } for k in db.ms_list_api_keys()]
    new_key = getattr(request.app.state, "ms_new_api_key", None)
    if new_key:
        request.app.state.ms_new_api_key = None
    from .image_maint import human_bytes, load_image_stats_cache
    from .tmdb_meta import webp_supported

    # 库类型/图片明细/Emby 导入视图（与原设置页小节同口径，
    # 管理功能统一收归本面板）
    try:
        from ..settings_center import media_panel_extra_view

        extra = media_panel_extra_view(request, settings)
    except Exception:
        logger.exception("媒体面板附加视图构建失败")
        extra = {}
    image_stats = load_image_stats_cache(settings)
    webp_prog = {}
    try:
        webp_prog = settings.get_json("image_webp_progress", None) or {}
    except Exception:
        webp_prog = {}
    if not isinstance(webp_prog, dict):
        webp_prog = {}
    return _render(
        request, "media_server_panel.html",
        status=status,
        counts=status["counts"],
        libraries=status["libraries"],
        users=users,
        api_keys=api_keys,
        new_api_key=new_key,
        activity=_activity_view(db),
        image_stats=image_stats,
        image_stats_bytes_text=human_bytes(
            int(image_stats.get("total_bytes") or 0)) if image_stats else "",
        image_orphan_bytes_text=human_bytes(
            int(image_stats.get("orphan_bytes") or 0)) if image_stats else "",
        webp_supported=webp_supported(),
        webp_progress=webp_prog,
        webp_running=bool(webp_prog.get("running")),
        webp_reclaimed_text=human_bytes(
            int(webp_prog.get("bytes_reclaimed") or 0)),
        runtime_ready=runtime is not None,
        pending_items=_pending_items(db),
        **extra,
    )


@router.get("/media-server/api/status")
async def media_server_status(request: Request):
    """面板轮询接口：内存扫描状态 + 缓存计数，不触发重查询。"""
    return JSONResponse(
        _status_payload(request),
        headers={"Cache-Control": "private, no-cache"})


_TRUTHY = {"1", "true", "yes", "on", "confirm"}


def _param_truthy(request: Request, form: Any, name: str) -> bool:
    """表单/查询参数布尔判定（force_full/confirm 防误触用）。"""
    value = form.get(name) if form is not None else None
    if value is None:
        value = request.query_params.get(name)
    return str(value or "").strip().lower() in _TRUTHY


async def _force_full_request(request: Request) -> tuple[bool, bool]:
    """解析 (force_full, confirmed)：强制全量须显式 confirm。"""
    try:
        form = await request.form()
    except Exception:
        form = None
    return (_param_truthy(request, form, "force_full"),
            _param_truthy(request, form, "confirm"))


async def _call_scan_async(runtime: Any, library_id: int,
                           force_full: bool) -> Any:
    """触发单库扫描；旧运行时假件无 force_full 参数时兼容调用。"""
    try:
        result = runtime.scan_library_async(
            library_id, force_full=force_full)
    except TypeError:
        if force_full:
            raise
        result = runtime.scan_library_async(library_id)
    if asyncio.iscoroutine(result):
        result = await result
    return result


@router.post("/media-server/libraries/{library_id}/scan")
async def panel_library_scan(request: Request, library_id: int):
    """触发单库扫描；force_full=1 须同时 confirm=1（防误触）。

    强制全量绕过目录增量快照全量校验（限速沿用客户端节流）；
    扫描中请求则排队补跑（force_full 升级补跑轮），取消中
    则不排队、如实提示。
    """
    runtime = _runtime(request)
    if runtime is None:
        return _redirect(err="媒体服务端运行时未就绪，无法扫描",
                         anchor="libraries")
    force_full, confirmed = await _force_full_request(request)
    if force_full and not confirmed:
        return _redirect(
            err="强制全量扫描绕过增量快照、耗时较长，"
                "需确认参数 confirm=1，未启动",
            anchor="libraries")
    try:
        result = await _call_scan_async(runtime, library_id, force_full)
    except Exception as exc:
        logger.exception("面板触发扫描失败")
        return _redirect(err=f"扫描启动失败：{exc}", anchor="libraries")
    if isinstance(result, dict) and result.get("status") == "cancelling":
        return _redirect(msg="该库扫描正在取消中，未排队补跑",
                         anchor="libraries")
    if isinstance(result, dict) and result.get("status") == "already_running":
        if result.get("pending_force_full"):
            return _redirect(
                msg="该库正在扫描中，已排队补跑一次强制全量扫描",
                anchor="libraries")
        return _redirect(msg="该库正在扫描中，已排队补跑一次",
                         anchor="libraries")
    if force_full:
        return _redirect(
            msg="强制全量扫描已启动（绕过增量快照，限速不变），"
                "进度见下方（自动刷新）",
            anchor="libraries")
    return _redirect(msg="扫描已启动，进度见下方（自动刷新）",
                     anchor="libraries")


@router.post("/media-server/libraries/{library_id}/scan/cancel")
async def panel_library_scan_cancel(request: Request, library_id: int):
    """取消正在跑的单库扫描；未在扫描如实提示不伪造成功。"""
    runtime = _runtime(request)
    cancel = getattr(runtime, "cancel_scan", None) \
        if runtime is not None else None
    if not callable(cancel):
        return _redirect(err="媒体服务端运行时未就绪，无法取消扫描",
                         anchor="libraries")
    try:
        result = cancel(library_id)
        if asyncio.iscoroutine(result):
            result = await result
    except Exception as exc:
        logger.exception("面板取消扫描失败")
        return _redirect(err=f"取消扫描失败：{exc}", anchor="libraries")
    if isinstance(result, dict) and result.get("status") == "cancelling":
        return _redirect(
            msg="已请求取消扫描，停稳后状态显示「已取消」"
                "（已入库条目保留，不做删除清理）",
            anchor="libraries")
    return _redirect(msg="该库当前没有正在运行的扫描，无需取消",
                     anchor="libraries")



async def _request_payload(request: Request) -> tuple[dict, bool]:
    """解析 JSON 或表单 payload，返回 (dict, is_json)。"""
    content_type = str(request.headers.get("content-type") or "")
    if "application/json" in content_type:
        try:
            body = await request.json()
        except Exception:
            body = None
        return (body if isinstance(body, dict) else {}), True
    try:
        form = await request.form()
        return {k: form.get(k) for k in form.keys()}, False
    except Exception:
        return {}, False


def _scan_result_response(result: Any, is_json: bool,
                          ok_msg: str) -> Any:
    """扫描类端点统一响应：JSON 回结果 dict（not_*=409、
    error=400），表单回面板提示。"""
    data = result if isinstance(result, dict) else {"status": "ok"}
    status = str(data.get("status") or "")
    if is_json:
        code = 200
        if status == "error":
            code = 400
        elif status in ("not_running", "not_paused",
                        "not_retryable"):
            code = 409
        return JSONResponse(data, status_code=code)
    if status == "error":
        return _redirect(
            err=str(data.get("error") or "操作失败"),
            anchor="libraries")
    if status in ("not_running", "not_paused", "not_retryable"):
        return _redirect(msg=ok_msg, anchor="libraries")
    if status == "already_running":
        return _redirect(msg="该库正在扫描中，已排队补跑一次",
                         anchor="libraries")
    if status == "cancelling":
        return _redirect(msg="该库扫描正在取消中，未排队补跑",
                         anchor="libraries")
    return _redirect(msg=ok_msg, anchor="libraries")


async def _call_runtime(request: Request, method: str,
                        *args: Any, **kwargs: Any) -> Any:
    runtime = _runtime(request)
    fn = getattr(runtime, method, None) if runtime is not None else None
    if not callable(fn):
        return None
    result = fn(*args, **kwargs)
    if asyncio.iscoroutine(result):
        result = await result
    return result


@router.post("/media-server/libraries/{library_id}/scan/subtree")
async def panel_library_scan_subtree(request: Request, library_id: int):
    """局部子树扫描：{path}（或 subtree）须在库根之下。

    只扫该子树、删除判定限定子树（云盘根列举同样限定）；
    扫描中则排队补跑。JSON 请求回结果 dict，表单回面板。
    """
    payload, is_json = await _request_payload(request)
    path = str(payload.get("path") or payload.get("subtree")
               or "").strip()
    if not path:
        result = {"library_id": library_id, "status": "error",
                  "error": "缺少子树路径 path"}
        return _scan_result_response(result, is_json, "")
    if _db(request).ms_get_library(library_id) is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体库不存在"}
        return _scan_result_response(result, is_json, "")
    try:
        result = await _call_runtime(
            request, "scan_library_async", library_id,
            subtree=path, source="panel")
    except TypeError:
        result = None
    except Exception as exc:
        logger.exception("面板触发局部扫描失败")
        result = {"library_id": library_id, "status": "error",
                  "error": f"局部扫描启动失败：{exc}"}
    if result is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体服务端运行时未就绪，无法扫描"}
    return _scan_result_response(
        result, is_json, "局部扫描已启动，进度见下方（自动刷新）")


@router.post("/media-server/items/{item_id}/scan")
async def panel_item_scan(request: Request, item_id: int):
    """单条目局部扫描（剧/季/文件夹扫自身目录，其余扫所在
    目录）；条目不存在回 error。"""
    _payload, is_json = await _request_payload(request)
    try:
        result = await _call_runtime(
            request, "scan_item", item_id, source="panel")
    except TypeError:
        result = None
    except Exception as exc:
        logger.exception("面板触发条目扫描失败")
        result = {"item_id": item_id, "status": "error",
                  "error": f"条目扫描启动失败：{exc}"}
    if result is None:
        result = {"item_id": item_id, "status": "error",
                  "error": "媒体服务端运行时未就绪，无法扫描"}
    return _scan_result_response(
        result, is_json, "条目局部扫描已启动，进度见下方（自动刷新）")


@router.post("/media-server/libraries/{library_id}/scan/pause")
async def panel_library_scan_pause(request: Request, library_id: int):
    """暂停正在跑的扫描（协作式，进度保留，取消仍可用）。"""
    _payload, is_json = await _request_payload(request)
    result = await _call_runtime(request, "pause_scan", library_id)
    if result is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体服务端运行时未就绪，无法暂停"}
    return _scan_result_response(
        result, is_json, "扫描已暂停（进度保留，可恢复或取消）"
        if isinstance(result, dict)
        and result.get("status") == "paused"
        else "该库当前没有正在运行的扫描，无需暂停")


@router.post("/media-server/libraries/{library_id}/scan/resume")
async def panel_library_scan_resume(request: Request, library_id: int):
    """恢复暂停中的扫描。"""
    _payload, is_json = await _request_payload(request)
    result = await _call_runtime(request, "resume_scan", library_id)
    if result is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体服务端运行时未就绪，无法恢复"}
    return _scan_result_response(
        result, is_json, "扫描已恢复"
        if isinstance(result, dict)
        and result.get("status") == "resumed"
        else "该库扫描未处于暂停状态，无需恢复")


@router.post("/media-server/libraries/{library_id}/scan/retry")
async def panel_library_scan_retry(request: Request, library_id: int):
    """按上次参数重跑失败/取消的扫描（无可重试回 409）。"""
    _payload, is_json = await _request_payload(request)
    result = await _call_runtime(request, "retry_scan", library_id)
    if result is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体服务端运行时未就绪，无法重试"}
    return _scan_result_response(
        result, is_json, "已按上次参数重新启动扫描"
        if isinstance(result, dict)
        and result.get("status") in ("started", "already_running")
        else "没有可重试的失败/取消扫描")


@router.post("/media-server/libraries/{library_id}/scan-schedule")
async def panel_library_scan_schedule(
        request: Request, library_id: int):
    """设置按库扫描计划：{schedule}（表单字段同名）。

    格式：''=跟随全局、off=关闭、6h/24h/30m=固定间隔、
    03:30=每日本地时刻。非法格式回 error（JSON 400）。
    """
    payload, is_json = await _request_payload(request)
    schedule = payload.get("schedule", payload.get("scan_schedule"))
    if schedule is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "缺少 schedule 字段"}
        return _scan_result_response(result, is_json, "")
    try:
        result = await _call_runtime(
            request, "set_library_scan_schedule", library_id,
            str(schedule))
    except ValueError as exc:
        result = {"library_id": library_id, "status": "error",
                  "error": str(exc)}
    except LookupError:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体库不存在"}
    except Exception as exc:
        logger.exception("面板保存扫描计划失败")
        result = {"library_id": library_id, "status": "error",
                  "error": f"保存失败：{exc}"}
    if result is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体服务端运行时未就绪"}
    if isinstance(result, dict) and result.get("status") != "error":
        result = {"status": "ok", **result}
        _invalidate_status_cache()
    return _scan_result_response(result, is_json, "扫描计划已保存")


@router.post("/media-server/libraries/{library_id}/watch")
async def panel_library_watch(request: Request, library_id: int):
    """本地监听开关：{enabled}（仅本地根，云盘根跳过）。"""
    payload, is_json = await _request_payload(request)
    if "enabled" not in payload:
        result = {"library_id": library_id, "status": "error",
                  "error": "缺少 enabled 字段"}
        return _scan_result_response(result, is_json, "")
    raw = payload.get("enabled")
    enabled = raw is True or str(raw).strip().lower() in (
        "1", "true", "yes", "on")
    try:
        result = await _call_runtime(
            request, "set_library_watch", library_id, enabled)
    except LookupError:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体库不存在"}
    except Exception as exc:
        logger.exception("面板保存监听开关失败")
        result = {"library_id": library_id, "status": "error",
                  "error": f"保存失败：{exc}"}
    if result is None:
        result = {"library_id": library_id, "status": "error",
                  "error": "媒体服务端运行时未就绪"}
    if isinstance(result, dict) and result.get("status") != "error":
        result = {"status": "ok", **result}
        _invalidate_status_cache()
    return _scan_result_response(
        result, is_json,
        "本地监听已开启（文件变化自动局部扫描）" if enabled
        else "本地监听已关闭")


@router.post("/media-server/scan-all")
async def panel_scan_all(request: Request):
    """触发全库扫描；force_full=1 须同时 confirm=1（防误触）。"""
    runtime = _runtime(request)
    if runtime is None:
        return _redirect(err="媒体服务端运行时未就绪，无法扫描",
                         anchor="libraries")
    force_full, confirmed = await _force_full_request(request)
    if force_full and not confirmed:
        return _redirect(
            err="强制全量扫描绕过增量快照、耗时较长，"
                "需确认参数 confirm=1，未启动",
            anchor="libraries")
    try:
        try:
            await runtime.request_scan_all(
                source="panel", force_full=force_full)
        except TypeError:
            if force_full:
                raise
            await runtime.request_scan_all(source="panel")
    except Exception as exc:
        logger.exception("面板触发全库扫描失败")
        return _redirect(err=f"扫描启动失败：{exc}", anchor="libraries")
    if force_full:
        return _redirect(
            msg="全部媒体库强制全量扫描已启动（绕过增量快照，"
                "限速不变），进度见下方（自动刷新）",
            anchor="libraries")
    return _redirect(msg="全部媒体库扫描已启动，进度见下方（自动刷新）",
                     anchor="libraries")


@router.post("/media-server/libraries/{library_id}/roots")
async def panel_library_roots(request: Request, library_id: int):
    form = await request.form()
    roots: list[str] = []
    for line in str(form.get("root_paths") or "").splitlines():
        root = line.strip().rstrip("/")
        if root and root not in roots:
            roots.append(root)
    if not roots:
        return _redirect(err="根目录不能为空（每行一个）", anchor="libraries")
    for root in roots:
        if not root.startswith("/"):
            return _redirect(err=f"根路径须为绝对路径：{root}",
                             anchor="libraries")
    db = _db(request)
    if db.ms_get_library(library_id) is None:
        return _redirect(err="媒体库不存在", anchor="libraries")
    try:
        db.ms_update_library(
            library_id, {"root_paths": roots, "path": roots[0]})
    except Exception as exc:
        logger.exception("面板保存根目录失败")
        return _redirect(err=f"保存失败：{exc}", anchor="libraries")
    _coverage_cache.clear()
    _invalidate_status_cache()
    runtime = _runtime(request)
    refresh = getattr(runtime, "refresh_watchers", None) \
        if runtime is not None else None
    if callable(refresh):
        try:
            refresh()
        except Exception:
            logger.exception("根目录变更后刷新监听失败")
    return _redirect(
        msg="根目录已保存，请点「立即扫描」按新根目录增量扫描",
        anchor="libraries")


@router.post("/media-server/libraries/{library_id}/image-policy")
async def panel_library_image_policy(request: Request, library_id: int):
    """保存按库图像策略（JSON 或表单，返回归一化策略）。

    JSON: {"image_policy": {"primary": {"enabled": true,
    "source": "both"}, ...}} 或直接传策略 dict；表单字段同
    建库表单 image_policy_<type>_enabled/_source。
    """
    db = _db(request)
    if db.ms_get_library(library_id) is None:
        return JSONResponse(
            {"error": "library_not_found"}, status_code=404)
    policy: Any = None
    content_type = str(request.headers.get("content-type") or "")
    if "application/json" in content_type:
        try:
            body = await request.json()
        except Exception:
            body = None
        if isinstance(body, dict):
            policy = body.get("image_policy", body)
    else:
        form = await request.form()
        from ..settings_center import MS_IMAGE_POLICY_TYPES

        policy = {}
        for kind, _label in MS_IMAGE_POLICY_TYPES:
            policy[kind] = {
                "enabled": str(
                    form.get(f"image_policy_{kind}_enabled") or ""
                ).strip().lower() in ("1", "true", "yes", "on"),
                "source": str(
                    form.get(f"image_policy_{kind}_source") or "both"),
            }
    normalized = db.ms_set_library_image_policy(library_id, policy)
    _invalidate_status_cache()
    return JSONResponse(
        {"library_id": int(library_id), "image_policy": normalized})


@router.post("/media-server/libraries/{library_id}/cover")
async def panel_library_cover_upload(
        request: Request, library_id: int,
        cover: UploadFile | None = File(None)):
    """上传自定义库封面（管理员会话守卫同面板其他写操作）。

    类型/大小校验与落盘在 runtime.save_custom_library_cover；
    这里只做库存在性与有界读取（至多上限+1 字节，不整吞大文件）。
    """
    if _db(request).ms_get_library(library_id) is None:
        return _redirect(err="媒体库不存在", anchor="libraries")
    runtime = _runtime(request)
    saver = getattr(runtime, "save_custom_library_cover", None) \
        if runtime is not None else None
    if not callable(saver):
        return _redirect(err="媒体服务端运行时未就绪，无法上传封面",
                         anchor="libraries")
    if cover is None or not cover.filename:
        return _redirect(err="未选择封面图片", anchor="libraries")
    max_bytes = int(getattr(
        runtime, "CUSTOM_COVER_MAX_BYTES", 10 * 1024 * 1024))
    try:
        data = await cover.read(max_bytes + 1)
        await asyncio.to_thread(saver, library_id, data)
    except ValueError as exc:
        return _redirect(err=str(exc), anchor="libraries")
    except Exception:
        logger.exception("面板上传库封面失败 library=%s", library_id)
        return _redirect(err="封面上传失败，请稍后重试",
                         anchor="libraries")
    return _redirect(msg="自定义封面已保存（优先于自动拼贴）",
                     anchor="libraries")


@router.post("/media-server/libraries/{library_id}/cover/delete")
async def panel_library_cover_delete(request: Request, library_id: int):
    """删除自定义库封面，恢复自动拼贴。"""
    if _db(request).ms_get_library(library_id) is None:
        return _redirect(err="媒体库不存在", anchor="libraries")
    runtime = _runtime(request)
    deleter = getattr(runtime, "delete_custom_library_cover", None) \
        if runtime is not None else None
    if not callable(deleter):
        return _redirect(err="媒体服务端运行时未就绪，无法删除封面",
                         anchor="libraries")
    try:
        removed = await asyncio.to_thread(deleter, library_id)
    except Exception:
        logger.exception("面板删除库封面失败 library=%s", library_id)
        return _redirect(err="删除封面失败，请稍后重试",
                         anchor="libraries")
    return _redirect(
        msg="自定义封面已删除，已恢复自动拼贴" if removed
        else "该库没有自定义封面",
        anchor="libraries")


@router.post("/media-server/people-backfill")
async def panel_people_backfill(request: Request):
    runtime = _runtime(request)
    starter = getattr(runtime, "start_people_backfill", None) \
        if runtime is not None else None
    if not callable(starter):
        return _redirect(err="媒体服务端运行时未就绪，无法启动回填",
                         anchor="people")
    try:
        started = starter()
    except Exception as exc:
        logger.exception("面板启动演职员回填失败")
        return _redirect(err=f"启动失败：{exc}", anchor="people")
    return _redirect(
        msg="演职员回填已启动，进度自动刷新" if started
        else "演职员回填正在运行中", anchor="people")


@router.post("/media-server/users")
async def panel_user_create(request: Request):
    from ..settings_center import hash_password

    form = await request.form()
    name = str(form.get("name") or "").strip()
    password = str(form.get("password") or "")
    if not name:
        return _redirect(err="媒体用户名不能为空", anchor="users")
    if len(password) < 4:
        return _redirect(err="媒体用户密码至少 4 位", anchor="users")
    try:
        password_hash = await asyncio.to_thread(hash_password, password)
        _db(request).ms_create_user(
            {"name": name, "password_hash": password_hash})
    except Exception as exc:
        logger.exception("面板创建媒体用户失败")
        return _redirect(err=f"创建失败：{exc}", anchor="users")
    return _redirect(msg="媒体用户已添加", anchor="users")


@router.post("/media-server/users/{user_id}/password")
async def panel_user_password(request: Request, user_id: int):
    from ..settings_center import hash_password

    form = await request.form()
    password = str(form.get("password") or "")
    if len(password) < 4:
        return _redirect(err="新密码至少 4 位", anchor="users")
    db = _db(request)
    if db.ms_get_user(user_id) is None:
        return _redirect(err="媒体用户不存在", anchor="users")
    try:
        password_hash = await asyncio.to_thread(hash_password, password)
        db.ms_update_user(user_id, {"password_hash": password_hash})
    except Exception as exc:
        logger.exception("面板媒体用户改密失败")
        return _redirect(err=f"改密失败：{exc}", anchor="users")
    return _redirect(msg="媒体用户密码已更新", anchor="users")


@router.post("/media-server/users/{user_id}/delete")
async def panel_user_delete(request: Request, user_id: int):
    db = _db(request)
    users = db.ms_list_users()
    if len(users) <= 1:
        return _redirect(
            err="不能删除最后一个媒体用户（播放器将无法登录）",
            anchor="users")
    if db.ms_get_user(user_id) is None:
        return _redirect(err="媒体用户不存在", anchor="users")
    try:
        db.ms_delete_user(user_id)
    except Exception as exc:
        logger.exception("面板删除媒体用户失败")
        return _redirect(err=f"删除失败：{exc}", anchor="users")
    return _redirect(msg="媒体用户已删除", anchor="users")


@router.post("/media-server/api-keys")
async def panel_api_key_create(request: Request):
    form = await request.form()
    name = str(form.get("name") or "").strip()
    if not name:
        return _redirect(err="API Key 名称不能为空", anchor="users")
    try:
        _key_id, raw_key = _db(request).ms_create_api_key(name)
    except Exception as exc:
        logger.exception("面板生成 API Key 失败")
        return _redirect(err=f"生成失败：{exc}", anchor="users")
    # 明文只暂存内存供下一次面板渲染显示一次，绝不落库/写日志/进 URL
    request.app.state.ms_new_api_key = {"name": name, "key": raw_key}
    return _redirect(msg="API Key 已生成，明文仅显示一次，请立即复制保存",
                     anchor="users")


@router.post("/media-server/api-keys/{key_id}/revoke")
async def panel_api_key_revoke(request: Request, key_id: int):
    try:
        _db(request).ms_revoke_api_key(key_id)
    except Exception as exc:
        logger.exception("面板吊销 API Key 失败")
        return _redirect(err=f"吊销失败：{exc}", anchor="users")
    return _redirect(msg="API Key 已吊销", anchor="users")


@router.post("/media-server/images/scan")
async def panel_images_scan(request: Request):
    from .image_maint import human_bytes, refresh_image_stats_cache

    try:
        stats = await asyncio.to_thread(
            refresh_image_stats_cache, _db(request),
            request.app.state.data_dir, _settings(request))
    except Exception as exc:
        logger.exception("面板孤儿图片扫描失败")
        return _redirect(err=f"扫描失败：{exc}", anchor="images")
    return _redirect(
        msg=f"扫描完成：共 {stats.get('total_files', 0)} 张"
            f"（{human_bytes(int(stats.get('total_bytes') or 0))}），"
            f"孤儿 {stats.get('orphan_files', 0)} 张"
            f"（{human_bytes(int(stats.get('orphan_bytes') or 0))}）",
        anchor="images")


@router.post("/media-server/images/delete-orphans")
async def panel_images_delete_orphans(request: Request):
    from .image_maint import (
        delete_orphans, human_bytes, refresh_image_stats_cache)

    try:
        result = await asyncio.to_thread(
            delete_orphans, _db(request), request.app.state.data_dir)
        await asyncio.to_thread(
            refresh_image_stats_cache, _db(request),
            request.app.state.data_dir, _settings(request))
    except Exception as exc:
        logger.exception("面板孤儿图片删除失败")
        return _redirect(err=f"删除失败：{exc}", anchor="images")
    with _image_dir_lock:
        _image_dir_cache["at"] = 0.0
        _image_dir_cache["data"] = None
    _invalidate_status_cache()
    msg = (f"已删除孤儿图片 {result['deleted']} 张，回收 "
           f"{human_bytes(int(result['bytes_reclaimed']))}；"
           f"删除清单已存 {Path(str(result['manifest'])).name}")
    if result["failed"]:
        msg += f"；{len(result['failed'])} 张删除失败已跳过（见清单）"
    return _redirect(msg=msg, anchor="images")


@router.post("/media-server/images/webp/start")
async def panel_images_webp_start(request: Request):
    from ..settings_center import sset
    from .image_maint import run_webp_batch
    from .tmdb_meta import webp_supported

    settings = _settings(request)
    if not webp_supported():
        return _redirect(err="Pillow 无 WebP 支持，批量转换不可用",
                         anchor="images")
    existing = getattr(request.app.state, "image_webp_task", None)
    if existing is not None and not existing.done():
        return _redirect(msg="WebP 批量转换已在运行", anchor="images")
    sset(settings, "image_webp_stop", "0")

    async def _run() -> None:
        try:
            await asyncio.to_thread(
                run_webp_batch, _db(request),
                request.app.state.data_dir, settings)
        except Exception:
            logger.exception("WebP 批量转换失败")

    request.app.state.image_webp_task = asyncio.create_task(_run())
    return _redirect(msg="WebP 批量转换已启动，进度见图片维护区",
                     anchor="images")


@router.post("/media-server/images/webp/stop")
async def panel_images_webp_stop(request: Request):
    from ..settings_center import sset

    sset(_settings(request), "image_webp_stop", "1")
    return _redirect(msg="已请求停止 WebP 转换（当前文件处理完后停）",
                     anchor="images")


# -- 元数据主权（第 2 批）：编辑/锁定/重新匹配/待确认/合并/NFO ----------
def _pending_items(db: Any, limit: int = 200) -> list[dict]:
    """待确认条目（低置信度或存量启发式），附原因。"""
    from .metadata import pending_reason

    try:
        rows = db.query_all(
            "SELECT * FROM ms_items WHERE type IN ('movie','series') "
            "AND COALESCE(match_confirmed,0)=0 AND ("
            "(match_confidence IS NOT NULL AND match_confidence < 0.8) "
            "OR (match_confidence IS NULL AND "
            "(tmdb_id IS NULL OR tmdb_id=0 OR poster_path=''))) "
            "ORDER BY match_confidence IS NOT NULL, match_confidence, id "
            "LIMIT ?", (int(limit),))
    except Exception:
        logger.debug("待确认查询失败", exc_info=True)
        return []
    import json as _json

    out = []
    for row in rows:
        reason = pending_reason(row)
        if reason:
            try:
                tags = _json.loads(str(row.get("custom_tags_json") or "[]"))
            except (TypeError, ValueError):
                tags = []
            out.append({**row, "pending_reason": reason,
                        "custom_tags_text": ",".join(
                            str(t) for t in tags if str(t))})
    return out


def _form_ids(form: Any, name: str = "item_ids") -> list[int]:
    values = form.getlist(name) if hasattr(form, "getlist") else []
    if not values and form.get(name):
        values = str(form.get(name)).replace(",", " ").split()
    ids: list[int] = []
    for value in values:
        try:
            item_id = int(value)
        except (TypeError, ValueError):
            continue
        if item_id > 0 and item_id not in ids:
            ids.append(item_id)
    return ids


@router.post("/media-server/items/{item_id}/edit")
async def panel_item_edit(request: Request, item_id: int):
    """条目编辑 + 字段锁定（编辑绕过锁定，锁定防扫描覆盖）。"""
    import json as _json

    from .metadata import LOCKABLE_FIELDS, parse_locked

    db = _db(request)
    item = db.ms_get_item(item_id)
    if item is None:
        return _redirect(err="条目不存在", anchor="pending")
    form = await request.form()
    updates: dict[str, Any] = {}
    if form.get("name") is not None and str(form.get("name")).strip():
        updates["name"] = str(form.get("name")).strip()
        updates["sort_name"] = updates["name"]
    for key in ("overview", "official_rating"):
        if form.get(key) is not None:
            updates[key] = str(form.get(key))
    for key in ("year", "tmdb_id"):
        raw = str(form.get(key) or "").strip()
        if raw:
            try:
                updates[key] = int(raw)
            except ValueError:
                return _redirect(err=f"{key} 须为数字", anchor="pending")
    raw_rating = str(form.get("community_rating") or "").strip()
    if raw_rating:
        try:
            updates["community_rating"] = float(raw_rating)
        except ValueError:
            return _redirect(err="评分须为数字", anchor="pending")
    if form.get("custom_tags") is not None:
        updates["custom_tags"] = [
            t.strip() for t in str(form.get("custom_tags")).replace(
                "，", ",").split(",") if t.strip()]
    if form.get("genres") is not None:
        updates["genres"] = [
            g.strip() for g in str(form.get("genres")).replace(
                "，", ",").split(",") if g.strip()]
    locked = parse_locked(form.getlist("locked_fields"))
    text_locked = str(form.get("locked_fields_text") or "")
    if text_locked.strip():
        locked = parse_locked(
            [v.strip() for v in text_locked.replace("，", ",").split(",")])
    updates["locked_fields_json"] = _json.dumps(locked)
    if not db.ms_update_item(item_id, updates):
        return _redirect(err="保存失败", anchor="pending")
    _invalidate_status_cache()
    return _redirect(
        msg=f"已保存「{updates.get('name') or item.get('name')}」"
            f"（锁定 {len(locked)} 个字段）", anchor="pending")


@router.post("/media-server/items/{item_id}/rematch")
async def panel_item_rematch(request: Request, item_id: int):
    """重新匹配：指定 TMDB id 或按名称+年份搜索；锁定字段不覆盖。"""
    from .metadata import locked_columns
    from .scanner import match_confidence_for
    from .tmdb_meta import fetch_poster_backdrop

    db = _db(request)
    item = db.ms_get_item(item_id)
    if item is None:
        return _redirect(err="条目不存在", anchor="pending")
    runtime = _runtime(request)
    client = runtime.meta_client() if runtime is not None else None
    if client is None:
        return _redirect(err="TMDB 未配置，无法重新匹配", anchor="pending")
    form = await request.form()
    raw_tmdb = str(form.get("tmdb_id") or "").strip()
    explicit_id = int(raw_tmdb) if raw_tmdb.isdigit() else None
    is_tv = str(item.get("type")) in ("series", "season", "episode")
    try:
        if explicit_id:
            meta = await (client.tv_meta(explicit_id) if is_tv
                          else client.movie_meta(explicit_id))
        elif is_tv:
            meta = await client.search_tv_meta(
                str(item.get("name") or ""), item.get("year"), None)
        else:
            meta = await client.search_movie_meta(
                str(item.get("name") or ""), item.get("year"), None)
    except Exception:
        logger.exception("重新匹配失败 item=%s", item_id)
        return _redirect(err="重新匹配失败（TMDB 请求异常）",
                         anchor="pending")
    if meta is None:
        return _redirect(err="未找到匹配，条目保持不变", anchor="pending")
    images_dir = Path(str(request.app.state.data_dir)) / "media-images"
    poster, backdrop = await fetch_poster_backdrop(
        meta, images_dir, fallback_key=str(item.get("path") or item_id))
    updates: dict[str, Any] = {
        "name": meta.title or item.get("name"),
        "sort_name": meta.title or item.get("name"),
        "year": meta.year, "tmdb_id": meta.tmdb_id,
        "overview": meta.overview, "genres": meta.genres,
        "poster_path": poster, "backdrop_path": backdrop,
    }
    if meta.runtime_minutes:
        updates["runtime_ticks"] = meta.runtime_minutes * 60 * 10_000_000
    locked = locked_columns(item.get("locked_fields_json"))
    updates = {k: v for k, v in updates.items()
               if k not in locked and v not in (None, "", [])}
    if explicit_id:
        updates["match_confirmed"] = 1
    db.ms_update_item(item_id, updates)
    score = 1.0 if explicit_id else match_confidence_for(
        None, meta, str(item.get("name") or ""), item.get("year"))
    if score is not None:
        db.execute(
            "UPDATE ms_items SET match_confidence=? WHERE id=?",
            (float(score), int(item_id)))
    _invalidate_status_cache()
    return _redirect(
        msg=f"已重新匹配为「{meta.title}」"
            f"（TMDB {meta.tmdb_id}，置信度 {score}）", anchor="pending")


@router.post("/media-server/items/confirm")
async def panel_items_confirm(request: Request):
    """待确认批量确认（标记人工确认，不改元数据）。"""
    form = await request.form()
    ids = _form_ids(form)
    if not ids:
        return _redirect(err="未勾选条目", anchor="pending")
    marks = ", ".join("?" for _ in ids)
    count = _db(request).execute(
        f"UPDATE ms_items SET match_confirmed=1 WHERE id IN ({marks})",
        tuple(ids))
    _invalidate_status_cache()
    return _redirect(msg=f"已确认 {count} 条", anchor="pending")


@router.post("/media-server/items/merge")
async def panel_items_merge(request: Request):
    """手动合并为多版本组（同库 movie/episode）。"""
    db = _db(request)
    form = await request.form()
    ids = _form_ids(form)
    if len(ids) < 2:
        return _redirect(err="合并至少勾选 2 条", anchor="pending")
    rows = [db.ms_get_item(i) for i in ids]
    rows = [r for r in rows if r]
    if len(rows) < 2 or len({r.get("library_id") for r in rows}) != 1 \
            or any(str(r.get("type")) not in ("movie", "episode")
                   for r in rows):
        return _redirect(err="只能合并同库的电影/单集条目",
                         anchor="pending")
    key = f"manual:{min(ids)}"
    marks = ", ".join("?" for _ in ids)
    db.execute(
        f"UPDATE ms_items SET manual_group_key=? WHERE id IN ({marks})",
        (key, *ids))
    db._ms_bump_generation()
    _invalidate_status_cache()
    return _redirect(msg=f"已合并 {len(ids)} 条为多版本组",
                     anchor="pending")


@router.post("/media-server/items/split")
async def panel_items_split(request: Request):
    """拆分：清除手动分组与主版本标记，恢复自动分组。"""
    db = _db(request)
    form = await request.form()
    ids = _form_ids(form)
    if not ids:
        return _redirect(err="未勾选条目", anchor="pending")
    marks = ", ".join("?" for _ in ids)
    count = db.execute(
        "UPDATE ms_items SET manual_group_key='', primary_version=0 "
        f"WHERE id IN ({marks})", tuple(ids))
    db._ms_bump_generation()
    _invalidate_status_cache()
    return _redirect(msg=f"已拆分 {count} 条（恢复自动分组）",
                     anchor="pending")


@router.post("/media-server/items/{item_id}/primary")
async def panel_item_primary(request: Request, item_id: int):
    """指定主版本（组内其余清除标记）。"""
    db = _db(request)
    if db.ms_get_item(item_id) is None:
        return _redirect(err="条目不存在", anchor="pending")
    group = db.ms_version_group(item_id)
    member_ids = [int(m["id"]) for m in group] or [item_id]
    marks = ", ".join("?" for _ in member_ids)
    db.execute(
        f"UPDATE ms_items SET primary_version=0 WHERE id IN ({marks})",
        tuple(member_ids))
    db.execute(
        "UPDATE ms_items SET primary_version=1 WHERE id=?", (item_id,))
    db._ms_bump_generation()
    _invalidate_status_cache()
    return _redirect(msg="已指定主版本", anchor="pending")


@router.post("/media-server/items/{item_id}/nfo")
async def panel_item_nfo_write(request: Request, item_id: int):
    """NFO 原子写回：本地根原地，云盘根镜像目录（不回写云盘）。"""
    from .metadata import write_item_nfo

    db = _db(request)
    item = db.ms_get_item(item_id)
    if item is None:
        return _redirect(err="条目不存在", anchor="pending")
    library = db.ms_get_library(int(item.get("library_id") or 0)) or {}
    form = await request.form()
    try:
        result = await asyncio.to_thread(
            write_item_nfo, item, library,
            str(request.app.state.data_dir),
            mirror_only=_param_truthy(request, form, "mirror_only"))
    except Exception as exc:
        logger.exception("NFO 写回失败 item=%s", item_id)
        return _redirect(err=f"NFO 写回失败：{exc}", anchor="pending")
    where = "镜像目录" if result["mirror"] else "媒体目录"
    return _redirect(
        msg=f"NFO 已原子写回{where}：{result['path']}", anchor="pending")
