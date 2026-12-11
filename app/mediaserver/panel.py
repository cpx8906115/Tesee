"""媒体服务端单独面板（/media-server，管理员登录后可见）。

与设置中心「媒体服务端」一节互补：设置页管配置项，本面板管日常
运维——概览计数、媒体库扫描与根目录、演职员回填、媒体用户与
API Key、播放活动、图片维护。写操作与设置中心一致走主应用
AuthMiddleware 管理员会话守卫（本应用无独立 CSRF 令牌机制，
表单同源 POST 与设置中心同口径）。

轮询接口 /media-server/api/status 只读内存扫描状态与 30 秒缓存
计数，不触发重查询；图片目录统计 60 秒缓存（后台线程刷新）。
"""

from __future__ import annotations

import asyncio
import logging
import os
import threading
import time
from pathlib import Path
from typing import Any
from urllib.parse import urlencode

from fastapi import APIRouter, Request
from fastapi.responses import JSONResponse, RedirectResponse

logger = logging.getLogger("mymedia.mediaserver.panel")

router = APIRouter()

_TICKS_PER_SEC = 10_000_000

# 图片目录统计缓存（60 秒）：面板请求不触发全目录遍历，过期时
# 后台线程刷新、本次先回旧值。
_image_dir_cache: dict[str, Any] = {"at": 0.0, "data": None}
_image_dir_lock = threading.Lock()
_image_dir_refreshing = False

# 根目录覆盖警告缓存：按 (library_id, 条目代际) 60 秒
_coverage_cache: dict[tuple, tuple[float, dict]] = {}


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
            redia_runtime=getattr(state, "redia", None))
        state.mediaserver = runtime
        return runtime
    except Exception:
        logger.exception("媒体服务端运行时构建失败")
        return None


def _redirect(msg: str | None = None, err: str | None = None,
              anchor: str = "") -> RedirectResponse:
    qs: dict[str, str] = {}
    if msg:
        qs["msg"] = msg
    if err:
        qs["err"] = err
    url = "/media-server" + (("?" + urlencode(qs)) if qs else "")
    if anchor:
        url += f"#{anchor}"
    return RedirectResponse(url, status_code=303)


def _render(request: Request, name: str, **ctx: Any):
    templates = request.app.state.templates
    from ..status import ui_status_context

    base: dict[str, Any] = {
        "username": "",
        "current_path": request.url.path,
        "msg": request.query_params.get("msg", ""),
        "err": request.query_params.get("err", ""),
        "ui_status": ui_status_context(request),
    }
    try:
        from ..main import _username

        base["username"] = _username(request)
    except Exception:
        pass
    base.update(ctx)
    return templates.TemplateResponse(request, name, base)


def _coverage(db: Any, library_id: int) -> dict:
    key = (int(library_id), db.ms_items_generation())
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
    """media-images 目录大小/文件数（60 秒缓存，后台刷新）。"""
    global _image_dir_refreshing
    images_dir = Path(str(data_dir)) / "media-images"
    now = time.monotonic()
    with _image_dir_lock:
        cached = _image_dir_cache.get("data")
        fresh = cached is not None and now - _image_dir_cache["at"] < 60.0
        need_refresh = not fresh and not _image_dir_refreshing
        if need_refresh:
            _image_dir_refreshing = True

    def _compute() -> dict[str, Any]:
        total_files = 0
        total_bytes = 0
        if images_dir.is_dir():
            for root, _dirs, files in os.walk(images_dir):
                for name in files:
                    try:
                        total_bytes += (Path(root) / name).stat().st_size
                        total_files += 1
                    except OSError:
                        continue
        return {"files": total_files, "bytes": total_bytes,
                "exists": images_dir.is_dir()}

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
                "people_backfill": {}}
    try:
        return runtime.scan_status()
    except Exception:
        logger.exception("扫描状态读取失败")
        return {"running": False, "libraries": {}, "listening": False,
                "port": getattr(runtime, "port", None), "enabled": False,
                "auto_scan": {}, "people_backfill": {}}


def _libraries_view(request: Request, runtime: Any,
                    scan: dict[str, Any]) -> list[dict[str, Any]]:
    db = _db(request)
    scan_libs = scan.get("libraries") or {}
    out: list[dict[str, Any]] = []
    for lib in db.ms_list_libraries():
        lid = int(lib["id"])
        roots = db.ms_library_roots(lib)
        coverage = _coverage(db, lid)
        state = scan_libs.get(str(lid)) or {}
        out.append({
            "id": lid,
            "name": str(lib.get("name") or ""),
            "lib_type": str(lib.get("lib_type") or "mixed"),
            "roots": roots,
            "roots_text": "\n".join(roots),
            "item_count": db.ms_count_items(library_id=lid),
            "uncovered": int(coverage.get("uncovered") or 0),
            "scan_status": str(state.get("status") or "idle"),
            "scan_started_at": str(state.get("started_at") or ""),
            "scan_finished_at": str(state.get("finished_at") or ""),
            "scan_error": str(state.get("error") or ""),
            "scan_pending": bool(state.get("pending")),
            "progress": state.get("progress") or {},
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


def _status_payload(request: Request) -> dict[str, Any]:
    runtime = _runtime(request)
    db = _db(request)
    scan = _scan_view(runtime)
    counts = db.ms_item_counts()
    people = scan.get("people_backfill") or {}
    if not people:
        try:
            people = db.ms_people_stats()
        except Exception:
            people = {}
    return {
        "counts": {
            "movie": int(counts.get("movie") or 0),
            "series": int(counts.get("series") or 0),
            "season": int(counts.get("season") or 0),
            "episode": int(counts.get("episode") or 0),
            "person": int(counts.get("person") or 0),
        },
        "libraries": _libraries_view(request, runtime, scan),
        "scan_running": bool(scan.get("running")),
        "listening": bool(scan.get("listening")),
        "port": scan.get("port"),
        "enabled": bool(scan.get("enabled")),
        "auto_scan": scan.get("auto_scan") or {},
        "people": people,
        "playback": db.ms_playback_stats(),
        "image_dir": _image_dir_stats(
            getattr(request.app.state, "data_dir", "./data")),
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

    # 库类型/图片明细/Emby 导入/对照校验视图（与原设置页小节同口径，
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
        **extra,
    )


@router.get("/media-server/api/status")
async def media_server_status(request: Request):
    """面板轮询接口：内存扫描状态 + 缓存计数，不触发重查询。"""
    return JSONResponse(
        _status_payload(request),
        headers={"Cache-Control": "private, no-cache"})


@router.post("/media-server/libraries/{library_id}/scan")
async def panel_library_scan(request: Request, library_id: int):
    runtime = _runtime(request)
    if runtime is None:
        return _redirect(err="媒体服务端运行时未就绪，无法扫描",
                         anchor="libraries")
    try:
        result = runtime.scan_library_async(library_id)
        if asyncio.iscoroutine(result):
            result = await result
    except Exception as exc:
        logger.exception("面板触发扫描失败")
        return _redirect(err=f"扫描启动失败：{exc}", anchor="libraries")
    if isinstance(result, dict) and result.get("status") == "already_running":
        return _redirect(msg="该库正在扫描中，已排队补跑一次",
                         anchor="libraries")
    return _redirect(msg="扫描已启动，进度见下方（自动刷新）",
                     anchor="libraries")


@router.post("/media-server/scan-all")
async def panel_scan_all(request: Request):
    runtime = _runtime(request)
    if runtime is None:
        return _redirect(err="媒体服务端运行时未就绪，无法扫描",
                         anchor="libraries")
    try:
        await runtime.request_scan_all(source="panel")
    except Exception as exc:
        logger.exception("面板触发全库扫描失败")
        return _redirect(err=f"扫描启动失败：{exc}", anchor="libraries")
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
    return _redirect(
        msg="根目录已保存，请点「立即扫描」按新根目录增量扫描",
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
