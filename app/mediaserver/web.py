"""媒体服务端网页端 JSON API（供主应用 include，走主应用登录守卫）。

路由：/media/api/home、/media/api/libraries/{id}、/media/api/items/{id}、
/media/api/items/{id}/image/{type}、/media/stream/{id}、
POST /media/api/items/{id}/progress。

运行时句柄取 ``app.state.mediaserver``（集成层构建后挂载）；未挂载时
按 app.state.db/settings/data_dir 现场构建并缓存，保证路由独立可用。
网页端播放状态使用「默认媒体用户」（第一个 ms_users），无用户时
进度接口返回 409 提示先建用户。本模块不做鉴权——主应用的登录
守卫（AuthMiddleware）统一拦截。
"""

from __future__ import annotations

import asyncio
import logging
import re
import time
from pathlib import Path
from typing import Any

from fastapi import APIRouter, Request
from fastapi.responses import FileResponse, JSONResponse, RedirectResponse, Response

from .dto import image_media_type, parse_genres, user_data

logger = logging.getLogger("mymedia.mediaserver.web")

router = APIRouter()

# 列表响应短时缓存：键含端点参数与条目代际（db.ms_items_generation），
# 扫描/条目写操作 bump 代际即失效；TTL 30 秒兜底。
_LIST_CACHE_TTL = 30.0
_list_cache: dict[tuple, tuple[float, Any]] = {}


def _list_cache_get(key: tuple) -> Any | None:
    hit = _list_cache.get(key)
    if hit is None:
        return None
    if time.monotonic() - hit[0] > _LIST_CACHE_TTL:
        _list_cache.pop(key, None)
        return None
    return hit[1]


def _list_cache_put(key: tuple, payload: Any) -> None:
    if len(_list_cache) > 128:
        _list_cache.clear()
    _list_cache[key] = (time.monotonic(), payload)


# ---------------------------------------------------------------------------
# 启动预热与跨重启快照（缓存初始化）：主应用预热时预建首屏列表响应，
# 并可把已建响应导出落盘、重启时按条目代际校验后回填，避免首击冷建。
# ---------------------------------------------------------------------------

async def _await_warm(request: Request) -> None:
    """首击有界等待：启动预热未完成时至多等 300ms，超时直接走正常路径。

    预热事件由主应用 lifespan 挂在 app.state.warm_done_event；无事件
    （独立挂载/测试）时立即返回。等待不取消预热本身。
    """
    event = getattr(request.app.state, "warm_done_event", None)
    if event is None or event.is_set():
        return
    try:
        await asyncio.wait_for(event.wait(), timeout=0.3)
    except TimeoutError:
        pass


def _home_payload(db: Any, user_id: int | None) -> dict[str, Any]:
    """媒体首页响应组装（libraries/resume/recent），处理器与预热共用。"""
    libraries = []
    for library in db.ms_list_libraries():
        lid = int(library["id"])
        libraries.append({
            "id": lid,
            "name": str(library.get("name") or ""),
            "path": str(library.get("path") or ""),
            "lib_type": str(library.get("lib_type") or "mixed"),
            "item_count": db.ms_count_items(library_id=lid),
            "top_count": db.ms_library_top_count(lid),
            "poster_url": f"/media/api/libraries/{lid}/image",
        })
    resume = (
        [_web_item(item) for item in db.ms_resume(
            user_id, limit=20, grouped=True)]
        if user_id else [])
    recent_rows, recent_total, recent_versions = db.ms_recent_aggregated(
        start=0, limit=24, user_id=user_id)
    recent_media = _multi_media_map(db, recent_versions)
    recent = [
        _web_item(item, versions=recent_versions.get(int(item["id"])),
                  db=db, media_map=recent_media)
        for item in recent_rows]
    return {"libraries": libraries, "resume": resume,
            "recent": recent, "recent_total": recent_total}


def _library_payload(db: Any, library: dict, *, start: int, limit: int,
                     sort: str, search: str | None,
                     type_filter: str, types: list | None,
                     user_id: int | None) -> dict[str, Any]:
    """单库列表响应组装，处理器与预热共用。"""
    items, total, version_map = db.ms_query_items_grouped(
        library_id=int(library["id"]), recursive=bool(search),
        types=types, search=search, sort=sort, start=start, limit=limit,
        user_id=user_id)
    media_map = _multi_media_map(db, version_map)
    return {
        "library": {
            "id": int(library["id"]),
            "name": str(library.get("name") or ""),
            "path": str(library.get("path") or ""),
            "lib_type": str(library.get("lib_type") or "mixed"),
        },
        "items": [
            _web_item(item, versions=version_map.get(int(item["id"])),
                      db=db, media_map=media_map)
            for item in items],
        "total": total,
        "start": start,
        "limit": limit,
    }


def warm_list_cache(db: Any, user_id: int | None = None) -> dict[str, float]:
    """预建首页与各库首屏列表响应并填入短时缓存（同步，调用方放线程池）。

    返回各步耗时毫秒（供启动日志/预热报告）；单步失败跳过不中断。
    """
    timings: dict[str, float] = {}
    generation = db.ms_items_generation()
    started = time.monotonic()
    try:
        _list_cache_put(("home", user_id, generation),
                        _home_payload(db, user_id))
    except Exception:
        logger.exception("媒体首页列表预热失败（不影响服务）")
    timings["web_home_ms"] = round((time.monotonic() - started) * 1000, 1)
    started = time.monotonic()
    try:
        for library in db.ms_list_libraries():
            lid = int(library["id"])
            key = ("library", lid, 0, 60, "SortName", "", "", user_id,
                   generation)
            if _list_cache_get(key) is None:
                _list_cache_put(key, _library_payload(
                    db, library, start=0, limit=60, sort="SortName",
                    search=None, type_filter="", types=None,
                    user_id=user_id))
    except Exception:
        logger.exception("媒体库首屏列表预热失败（不影响服务）")
    timings["web_libraries_ms"] = round(
        (time.monotonic() - started) * 1000, 1)
    return timings


def export_list_cache() -> list[tuple[tuple, Any]]:
    """导出首屏列表缓存条目（home/各库第一页）供落盘快照。

    只导出无搜索词的第一页条目；键末尾的代际元素在导入时按当前
    代际重写，调用方负责跨重启数据一致性校验（指纹）后才导入。
    """
    out: list[tuple[tuple, Any]] = []
    for key, (_ts, payload) in list(_list_cache.items()):
        if not isinstance(key, tuple) or not key:
            continue
        if key[0] == "home" and len(key) == 3:
            out.append((key, payload))
        elif (key[0] == "library" and len(key) == 9
              and key[2] == 0 and not key[5] and not key[6]):
            out.append((key, payload))
    return out


def import_list_cache(entries: Any, generation: int) -> int:
    """回填落盘快照导出的列表缓存（代际元素重写为当前代际）。

    返回实际回填条数；条目形态不符时跳过（不抛错）。
    """
    imported = 0
    for entry in entries or []:
        try:
            key, payload = entry
            if not isinstance(key, tuple) or not key:
                continue
            if key[0] == "home" and len(key) == 3:
                new_key = (key[0], key[1], int(generation))
            elif key[0] == "library" and len(key) == 9:
                new_key = key[:8] + (int(generation),)
            else:
                continue
            if not isinstance(payload, dict):
                continue
            _list_cache_put(new_key, payload)
            imported += 1
        except Exception:
            continue
    return imported


def _cached_json(payload: Any, hit: bool) -> JSONResponse:
    return JSONResponse(payload, headers={
        "Cache-Control": "private, max-age=30",
        "X-Cache": "HIT" if hit else "MISS",
    })


def _image_response(request: Request, path: Path) -> Any:
    """图片响应：ETag（mtime+size）+ 7 天长缓存，条件请求回 304。"""
    try:
        stat = path.stat()
    except OSError:
        return _error(404, "image_not_found", "无此图片")
    etag = f'"{stat.st_mtime_ns}-{stat.st_size}"'
    headers = {
        "Cache-Control": "public, max-age=604800",
        "ETag": etag,
    }
    if request.headers.get("if-none-match") == etag:
        return Response(status_code=304, headers=headers)
    return FileResponse(
        path, media_type=image_media_type(path), headers=headers)


def _runtime(request: Request) -> Any:
    state = request.app.state
    runtime = getattr(state, "mediaserver", None) or getattr(
        state, "media_server", None)
    if runtime is not None:
        return runtime
    from .runtime import build_runtime

    runtime = build_runtime(
        state.db, state.settings, getattr(state, "data_dir", "./data"),
        license_manager=getattr(state, "license_manager", None),
        playback_runtime=getattr(state, "playback", None))
    state.mediaserver = runtime
    return runtime


def _error(status: int, code: str, message: str = "") -> JSONResponse:
    return JSONResponse(
        {"error": code, "message": message or code}, status_code=status)


def _multi_media_map(db: Any, version_map: dict | None) -> dict[int, dict]:
    """多版本成员媒体流整页预取（供 _web_item 复用，免逐组查询）。"""
    member_ids = [
        int(member["id"])
        for members in (version_map or {}).values() if len(members) > 1
        for member in members]
    if not member_ids:
        return {}
    try:
        return db.ms_get_media_streams_batch(member_ids)
    except Exception:
        return {}


def _web_item(item: dict, user_id: int | None = None,
              playstate: dict | None = None,
              versions: list[dict] | None = None,
              db: Any = None,
              media_map: dict[int, dict] | None = None) -> dict:
    item_id = int(item.get("id") or 0)
    item_type = str(item.get("type") or "movie")
    data = user_data(item, playstate)
    out: dict[str, Any] = {
        "id": item_id,
        "name": str(item.get("name") or ""),
        "type": item_type,
        "year": int(item["year"]) if item.get("year") else None,
        "overview": str(item.get("overview") or ""),
        "genres": parse_genres(item),
        "tmdb_id": int(item["tmdb_id"]) if item.get("tmdb_id") else None,
        "runtime_ticks": int(item.get("runtime_ticks") or 0),
        "season_no": item.get("season_no"),
        "episode_no": item.get("episode_no"),
        "series_id": int(item["series_id"]) if item.get("series_id") else None,
        "series_name": str(item.get("series_name") or ""),
        "season_name": str(item.get("season_name") or ""),
        "parent_id": int(item["parent_id"]) if item.get("parent_id") else None,
        "library_id": int(item["library_id"]) if item.get("library_id") else None,
        "child_count": int(item.get("child_count") or 0),
        "recursive_item_count": int(item.get("recursive_item_count") or 0),
        "poster_url": (
            f"/media/api/items/{item_id}/image/Primary"
            if item.get("poster_path") or item.get("series_poster_path")
            else ""),
        "backdrop_url": (
            f"/media/api/items/{item_id}/image/Backdrop"
            if item.get("backdrop_path") or item.get("series_backdrop_path")
            else ""),
        "playable": item_type in ("movie", "episode"),
        "stream_url": (
            f"/media/stream/{item_id}"
            if item_type in ("movie", "episode") else ""),
        "playstate": {
            "position_ticks": data["PlaybackPositionTicks"],
            "play_count": data["PlayCount"],
            "played": data["Played"],
            "favorite": data["IsFavorite"],
            "played_percentage": data["PlayedPercentage"],
            "last_played_at": data.get("LastPlayedDate", ""),
        },
    }
    if item.get("recent_label"):
        out["recent_label"] = str(item["recent_label"])
    if item.get("community_rating") is not None:
        out["community_rating"] = float(item["community_rating"])
    if item.get("official_rating"):
        out["official_rating"] = str(item["official_rating"])
    # 多版本：同集/同片双源只出一张卡，versions 供播放页选版本
    members = versions or []
    out["version_count"] = len(members) if members else 1
    if len(members) > 1:
        from . import versions as versions_mod

        if media_map is None:
            media_map = {}
            if db is not None:
                try:
                    media_map = db.ms_get_media_streams_batch(
                        [int(m["id"]) for m in members])
                except Exception:
                    media_map = {}
        out["versions"] = [
            {
                "id": int(m["id"]),
                "name": versions_mod.version_name(
                    m, media_map.get(int(m["id"])), multi=True),
                "stream_url": (
                    f"/media/stream/{item_id}"
                    f"?media_source_id={int(m['id'])}"),
            }
            for m in members]
    else:
        out["versions"] = []
    return out


def _default_user_id(runtime: Any) -> int | None:
    user = runtime.default_media_user()
    return int(user["id"]) if user else None


@router.get("/media/api/home")
async def media_home(request: Request) -> Any:
    await _await_warm(request)
    runtime = _runtime(request)
    db = runtime.db
    user_id = _default_user_id(runtime)
    cache_key = ("home", user_id, db.ms_items_generation())
    cached = _list_cache_get(cache_key)
    if cached is not None:
        return _cached_json(cached, hit=True)
    payload = _home_payload(db, user_id)
    _list_cache_put(cache_key, payload)
    return _cached_json(payload, hit=False)


@router.get("/media/api/recent")
async def media_recent(request: Request) -> Any:
    """最近添加聚合分页（首页无限滚动）：剧集/电影各一张卡。"""
    runtime = _runtime(request)
    db = runtime.db
    user_id = _default_user_id(runtime)
    query = {k.lower(): v for k, v in request.query_params.items()}
    try:
        start = max(0, int(query.get("start", 0) or 0))
    except ValueError:
        start = 0
    try:
        limit = int(query.get("limit", 24) or 24)
    except ValueError:
        limit = 24
    limit = max(1, min(limit, 200))

    def _load() -> dict[str, Any]:
        rows, total, versions = db.ms_recent_aggregated(
            start=start, limit=limit, user_id=user_id)
        media_map = _multi_media_map(db, versions)
        return {
            "items": [
                _web_item(item, versions=versions.get(int(item["id"])),
                          db=db, media_map=media_map)
                for item in rows],
            "total": total, "start": start, "limit": limit,
        }

    return await asyncio.to_thread(_load)


@router.get("/media/api/libraries/{library_id}/image")
async def media_library_image(request: Request, library_id: int) -> Any:
    runtime = _runtime(request)
    path = runtime.library_image_file(library_id)
    if path is None:
        return _error(404, "image_not_found", "无此图片")
    return _image_response(request, Path(path))


@router.get("/media/api/libraries/{library_id}")
async def media_library_items(request: Request, library_id: int) -> Any:
    await _await_warm(request)
    runtime = _runtime(request)
    db = runtime.db
    library = db.ms_get_library(library_id)
    if library is None:
        return _error(404, "library_not_found", "媒体库不存在")
    query = {k.lower(): v for k, v in request.query_params.items()}
    try:
        start = max(0, int(query.get("start", 0) or 0))
    except ValueError:
        start = 0
    try:
        limit = int(query.get("limit", 60) or 60)
    except ValueError:
        limit = 60
    limit = max(1, min(limit, 500))
    sort_map = {
        "sort_name": "SortName", "name": "SortName",
        "date_created": "DateCreated", "added": "DateCreated",
        "year": "ProductionYear",
    }
    sort = sort_map.get(query.get("sort", "sort_name").lower(), "SortName")
    search = query.get("search") or None
    type_filter = query.get("type") or ""
    types = [type_filter] if type_filter in (
        "movie", "series", "season", "episode") else None
    user_id = _default_user_id(runtime)
    cache_key = (
        "library", library_id, start, limit, sort, search or "",
        type_filter, user_id, db.ms_items_generation())
    cached = _list_cache_get(cache_key)
    if cached is not None:
        return _cached_json(cached, hit=True)
    payload = _library_payload(
        db, library, start=start, limit=limit, sort=sort, search=search,
        type_filter=type_filter, types=types, user_id=user_id)
    _list_cache_put(cache_key, payload)
    return _cached_json(payload, hit=False)


@router.get("/media/api/items/{item_id}")
async def media_item_detail(request: Request, item_id: int) -> Any:
    runtime = _runtime(request)
    db = runtime.db
    user_id = _default_user_id(runtime)
    # 多版本：传组内任一 id 返回主条目详情
    rows, _total, version_map = db.ms_query_items_grouped(
        ids=[item_id], limit=1, user_id=user_id)
    if not rows:
        return _error(404, "item_not_found", "条目不存在")
    item = rows[0]
    item_id = int(item["id"])
    members = version_map.get(item_id) or [item]
    result: dict[str, Any] = {
        "item": _web_item(item, versions=members, db=db)}
    item_type = str(item.get("type") or "")
    if item_type in ("movie", "series", "season", "episode"):
        result["people"] = [
            {
                "id": int(p["person_id"]),
                "name": str(p.get("name") or ""),
                "role": str(p.get("role") or ""),
                "kind": str(p.get("kind") or "Actor"),
                "poster_url": (
                    f"/media/api/items/{int(p['person_id'])}/image/Primary"
                    if p.get("poster_path") else ""),
            }
            for p in db.ms_get_item_people_effective(item_id)
        ]
    if item_type == "series":
        # 季+集两级子级各一次批量查询（旧实现逐季查询，N+1）；
        # 同季号重复季行合并、双源同集按多版本分组只出一行
        season_rows = [
            s for s in db.ms_children(item_id, user_id=user_id)
            if str(s.get("type")) == "season"]
        episodes_by_season = db.ms_children_batch(
            [int(s["id"]) for s in season_rows], user_id=user_id)
        by_season_no: dict[int, list[dict]] = {}
        for season in season_rows:
            by_season_no.setdefault(
                int(season.get("season_no") or 0), []).extend(
                episodes_by_season.get(int(season["id"]), []))
        seasons = []
        seen_season_nos: set[int] = set()
        for season in sorted(
                season_rows,
                key=lambda s: (int(s.get("season_no") or 0),
                               int(s["id"]))):
            season_no = int(season.get("season_no") or 0)
            if season_no in seen_season_nos:
                continue
            seen_season_nos.add(season_no)
            grouped_eps, ep_versions = db.ms_group_item_rows(
                by_season_no.get(season_no, []), user_id=user_id)
            grouped_eps.sort(key=lambda e: (
                int(e.get("episode_no") or 0), int(e["id"])))
            season_dict = _web_item(season)
            ep_media = _multi_media_map(db, ep_versions)
            season_dict["episodes"] = [
                _web_item(ep, versions=ep_versions.get(int(ep["id"])),
                          db=db, media_map=ep_media)
                for ep in grouped_eps]
            seasons.append(season_dict)
        seasons.sort(key=lambda s: int(s.get("season_no") or 0))
        result["seasons"] = seasons
    elif item_type == "season":
        episodes = db.ms_children(item_id, user_id=user_id)
        grouped_eps, ep_versions = db.ms_group_item_rows(
            episodes, user_id=user_id)
        grouped_eps.sort(key=lambda e: (
            int(e.get("episode_no") or 0), int(e["id"])))
        ep_media = _multi_media_map(db, ep_versions)
        result["episodes"] = [
            _web_item(ep, versions=ep_versions.get(int(ep["id"])), db=db,
                      media_map=ep_media)
            for ep in grouped_eps]
    elif item_type == "episode":
        siblings = []
        sibling_versions: dict[int, list[dict]] = {}
        if item.get("series_id"):
            all_eps, _t, sibling_versions = db.ms_query_items_grouped(
                parent_id=int(item["series_id"]), recursive=True,
                types=["episode"], limit=None, user_id=user_id)
            all_eps.sort(key=lambda e: (
                int(e.get("season_no") or e.get("season_no_fb") or 0),
                int(e.get("episode_no") or 0), int(e["id"])))
            siblings = all_eps
            for idx, ep in enumerate(siblings):
                if int(ep["id"]) == item_id and idx + 1 < len(siblings):
                    result["next_episode"] = _web_item(
                        siblings[idx + 1],
                        versions=sibling_versions.get(
                            int(siblings[idx + 1]["id"])), db=db)
                    break
        sibling_media = _multi_media_map(db, sibling_versions)
        result["episodes"] = [
            _web_item(ep, versions=sibling_versions.get(int(ep["id"])),
                      db=db, media_map=sibling_media)
            for ep in siblings]
    if item_type in ("movie", "episode"):
        # 打开详情即后台预解析直链（+下一集），点播放时直接命中缓存
        runtime.prefetch_playback(
            item, request.headers.get("user-agent", ""))
        # 字幕合并组内全部外挂字幕（按路径去重，主版本优先）
        subs_batch = db.ms_list_subtitles_batch(
            [int(m["id"]) for m in members])
        merged_subs: list[dict] = []
        seen_paths: set[str] = set()
        for member in members:
            for sub in subs_batch.get(int(member["id"]), []):
                path = str(sub.get("path") or "")
                if path and path in seen_paths:
                    continue
                if path:
                    seen_paths.add(path)
                merged_subs.append(sub)
        result["subtitles"] = [
            {
                "index": 2 + offset,
                "language": str(sub.get("language") or ""),
                "codec": str(sub.get("codec") or ""),
                "url": (
                    f"/media/api/items/{item_id}/subtitles/{2 + offset}"),
            }
            for offset, sub in enumerate(merged_subs)
        ]
    return result


@router.get("/media/api/persons/{person_id}")
async def media_person_detail(request: Request, person_id: int) -> Any:
    runtime = _runtime(request)
    db = runtime.db
    person = db.ms_get_item(person_id)
    if person is None or str(person.get("type")) != "person":
        return _error(404, "person_not_found", "人物不存在")
    items = db.ms_person_items(person_id)
    version_map: dict[int, list[dict]] = {}
    if items:
        enriched, _t = db.ms_query_items(
            ids=[int(r["id"]) for r in items], limit=len(items),
            user_id=_default_user_id(runtime))
        by_id = {int(r["id"]): r for r in enriched}
        items = [by_id.get(int(r["id"]), r) for r in items]
        items, version_map = db.ms_group_item_rows(
            items, user_id=_default_user_id(runtime))
    media_map = _multi_media_map(db, version_map)
    return {
        "person": _web_item(person),
        "items": [
            _web_item(item, versions=version_map.get(int(item["id"])),
                      db=db, media_map=media_map)
            for item in items],
        "total": len(items),
    }


@router.get("/media/api/items/{item_id}/image/{image_type}")
async def media_item_image(
    request: Request, item_id: int, image_type: str
) -> Any:
    runtime = _runtime(request)
    # PK 直查（原 ms_query_items(ids) 每图跑 COUNT+分页+相关子查询全套）
    row = runtime.db.ms_get_item(item_id)
    if not row:
        return _error(404, "item_not_found", "条目不存在")
    path = runtime.image_file(row, image_type)
    if path is None:
        return _error(404, "image_not_found", "无此图片")
    # 网页端尺寸档位：?w=185|342|780 返回缓存的 WebP 变体，
    # 移动端海报墙不再下载 w500 原图；无参数行为不变。
    width_raw = request.query_params.get("w") or ""
    if width_raw.isdigit() and hasattr(runtime, "image_variant"):
        path = runtime.image_variant(Path(path), int(width_raw))
    return _image_response(request, Path(path))


@router.get("/media/api/items/{item_id}/subtitles/{index}")
async def media_item_subtitle(
    request: Request, item_id: int, index: int
) -> Any:
    runtime = _runtime(request)
    db = runtime.db
    # 与详情同口径：组内合并字幕（传副版本 id 也解析到主条目组）
    group = db.ms_version_group(item_id)
    member_ids = [int(m["id"]) for m in group] if group else [item_id]
    batch = db.ms_list_subtitles_batch(member_ids)
    subtitles: list[dict] = []
    seen_paths: set[str] = set()
    for member_id in member_ids:
        for sub in batch.get(member_id, []):
            path = str(sub.get("path") or "")
            if path and path in seen_paths:
                continue
            if path:
                seen_paths.add(path)
            subtitles.append(sub)
    position = index - 2
    if position < 0 or position >= len(subtitles):
        position = index
    if position < 0 or position >= len(subtitles):
        return _error(404, "subtitle_not_found", "字幕不存在")
    from pathlib import Path

    path = Path(str(subtitles[position].get("path") or ""))
    if not path.is_file():
        return _error(404, "subtitle_not_found", "字幕文件不存在")
    return FileResponse(path, media_type="text/plain; charset=utf-8")


@router.get("/media/stream/{item_id}")
async def media_stream(request: Request, item_id: int) -> Any:
    runtime = _runtime(request)
    db = runtime.db
    item = db.ms_get_item(item_id)
    if item is None:
        return _error(404, "item_not_found", "条目不存在")
    # 多版本：media_source_id 指定版本行，不传用主版本
    target = item
    source_raw = (
        request.query_params.get("media_source_id")
        or request.query_params.get("source") or "")
    group = db.ms_version_group(item_id)
    if source_raw and str(source_raw).isdigit():
        member = next(
            (m for m in group if int(m["id"]) == int(source_raw)), None)
        if member is None and int(source_raw) != item_id:
            return _error(404, "item_not_found", "媒体源不存在")
        target = member or item
    elif group:
        target = group[0]
    started = time.monotonic()
    decision = await runtime.resolve_stream(
        target, request.headers.get("user-agent", ""))
    duration_ms = int((time.monotonic() - started) * 1000)
    _record_web_play(request, runtime, target, decision, duration_ms)
    if decision.kind == "file":
        return FileResponse(decision.path)
    if decision.kind == "redirect":
        # 起播即重置下一集预取窗口（与 Emby stream 同口径）
        runtime.prefetch_playback(
            target, request.headers.get("user-agent", ""),
            include_current=False)
        return RedirectResponse(
            decision.url, status_code=302,
            headers={"Cache-Control": "no-store"})
    return _error(
        decision.status or 502, "stream_unavailable",
        decision.error or "播放源不可用")


def _record_web_play(
        request: Request, runtime: Any, item: dict, decision: Any,
        duration_ms: int) -> None:
    """网页播放落 play_records（与 Emby stream 同口径）。

    成功类仅无 Range 或 Range 起始 0 时记录；失败每次记录；
    落库失败只记日志。
    """
    kind = str(getattr(decision, "kind", "") or "")
    if kind == "redirect":
        result = "redirect"
    elif kind == "file":
        result = "proxy"
    elif int(getattr(decision, "status", 502) or 502) == 502:
        result = "failed"
    else:
        result = "error"
    if result in ("redirect", "proxy"):
        range_header = request.headers.get("range") or ""
        if range_header:
            match = re.search(r"bytes=(\d+)-", range_header)
            if not match or int(match.group(1)) != 0:
                return
    try:
        user = runtime.default_media_user() or {}
        runtime.db.add_play_record(
            server_id=None,
            item_id=str(item.get("id") or ""),
            item_name=str(item.get("name") or ""),
            user_name=str(user.get("name") or ""),
            client=(request.headers.get("user-agent") or "")[:200],
            result=result,
            drive=str(getattr(decision, "drive", "") or ""),
            cloud_path=str(getattr(decision, "cloud_path", "") or ""),
            duration_ms=int(duration_ms),
            error=str(getattr(decision, "error", "") or ""),
            prefetch_hit=1 if getattr(
                decision, "prefetch_hit", False) else 0,
            cache_hit=1 if getattr(
                decision, "cache_hit", False) else 0,
        )
    except Exception:
        logger.exception("播放记录落库失败")


@router.post("/media/api/items/{item_id}/progress")
async def media_item_progress(request: Request, item_id: int) -> Any:
    runtime = _runtime(request)
    user = runtime.default_media_user()
    if user is None:
        return _error(
            409, "no_media_user", "尚未创建媒体用户，请先在设置页创建")
    item = runtime.db.ms_get_item(item_id)
    if item is None:
        return _error(404, "item_not_found", "条目不存在")
    try:
        body = await request.json()
    except Exception:
        body = {}
    if not isinstance(body, dict):
        body = {}
    event = str(body.get("event") or "progress").strip().lower()
    if event not in ("playing", "progress", "stopped"):
        return _error(400, "invalid_event", "event 须为 playing/progress/stopped")
    position = body.get("position_ticks")
    try:
        position_ticks = int(position) if position is not None else None
    except (TypeError, ValueError):
        position_ticks = None
    state = runtime.apply_playback_event(
        int(user["id"]), item_id, event, position_ticks)
    return {
        "ok": True,
        "playstate": {
            "position_ticks": int(state.get("position_ticks") or 0),
            "play_count": int(state.get("play_count") or 0),
            "played": bool(int(state.get("played") or 0)),
            "favorite": bool(int(state.get("favorite") or 0)),
            "last_played_at": str(state.get("last_played_at") or ""),
        },
    }
