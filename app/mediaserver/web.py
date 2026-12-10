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

import logging
from typing import Any

from fastapi import APIRouter, Request
from fastapi.responses import FileResponse, JSONResponse, RedirectResponse

from .dto import image_media_type, parse_genres, user_data

logger = logging.getLogger("mymedia.mediaserver.web")

router = APIRouter()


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
        redia_runtime=getattr(state, "redia", None))
    state.mediaserver = runtime
    return runtime


def _error(status: int, code: str, message: str = "") -> JSONResponse:
    return JSONResponse(
        {"error": code, "message": message or code}, status_code=status)


def _web_item(item: dict, user_id: int | None = None,
              playstate: dict | None = None) -> dict:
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
    if item.get("community_rating") is not None:
        out["community_rating"] = float(item["community_rating"])
    if item.get("official_rating"):
        out["official_rating"] = str(item["official_rating"])
    return out


def _default_user_id(runtime: Any) -> int | None:
    user = runtime.default_media_user()
    return int(user["id"]) if user else None


@router.get("/media/api/home")
async def media_home(request: Request) -> Any:
    runtime = _runtime(request)
    db = runtime.db
    user_id = _default_user_id(runtime)
    libraries = []
    for library in db.ms_list_libraries():
        lid = int(library["id"])
        _top, top_total = db.ms_query_items(library_id=lid, limit=0)
        libraries.append({
            "id": lid,
            "name": str(library.get("name") or ""),
            "path": str(library.get("path") or ""),
            "lib_type": str(library.get("lib_type") or "mixed"),
            "item_count": db.ms_count_items(library_id=lid),
            "top_count": top_total,
            "poster_url": f"/media/api/libraries/{lid}/image",
        })
    resume = (
        [_web_item(item) for item in db.ms_resume(user_id, limit=20)]
        if user_id else [])
    recent = [
        _web_item(item) for item in db.ms_recent(limit=20, user_id=user_id)]
    return {"libraries": libraries, "resume": resume, "recent": recent}


@router.get("/media/api/libraries/{library_id}/image")
async def media_library_image(request: Request, library_id: int) -> Any:
    runtime = _runtime(request)
    path = runtime.library_image_file(library_id)
    if path is None:
        return _error(404, "image_not_found", "无此图片")
    return FileResponse(path, media_type=image_media_type(path))


@router.get("/media/api/libraries/{library_id}")
async def media_library_items(request: Request, library_id: int) -> Any:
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
    items, total = db.ms_query_items(
        library_id=library_id, recursive=bool(search), types=types,
        search=search, sort=sort, start=start, limit=limit,
        user_id=_default_user_id(runtime))
    return {
        "library": {
            "id": int(library["id"]),
            "name": str(library.get("name") or ""),
            "path": str(library.get("path") or ""),
            "lib_type": str(library.get("lib_type") or "mixed"),
        },
        "items": [_web_item(item) for item in items],
        "total": total,
        "start": start,
        "limit": limit,
    }


@router.get("/media/api/items/{item_id}")
async def media_item_detail(request: Request, item_id: int) -> Any:
    runtime = _runtime(request)
    db = runtime.db
    rows, _total = db.ms_query_items(
        ids=[item_id], limit=1, user_id=_default_user_id(runtime))
    if not rows:
        return _error(404, "item_not_found", "条目不存在")
    item = rows[0]
    result: dict[str, Any] = {"item": _web_item(item)}
    user_id = _default_user_id(runtime)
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
        seasons = []
        for season in db.ms_children(item_id, user_id=user_id):
            if str(season.get("type")) != "season":
                continue
            episodes = db.ms_children(int(season["id"]), user_id=user_id)
            season_dict = _web_item(season)
            season_dict["episodes"] = [_web_item(ep) for ep in episodes]
            seasons.append(season_dict)
        seasons.sort(key=lambda s: int(s.get("season_no") or 0))
        result["seasons"] = seasons
    elif item_type == "season":
        episodes = db.ms_children(item_id, user_id=user_id)
        result["episodes"] = [_web_item(ep) for ep in episodes]
    elif item_type == "episode":
        siblings = []
        if item.get("series_id"):
            all_eps, _t = db.ms_query_items(
                parent_id=int(item["series_id"]), recursive=True,
                types=["episode"], limit=None, user_id=user_id)
            all_eps.sort(key=lambda e: (
                int(e.get("season_no") or 0), int(e.get("episode_no") or 0)))
            siblings = all_eps
            for idx, ep in enumerate(siblings):
                if int(ep["id"]) == item_id and idx + 1 < len(siblings):
                    result["next_episode"] = _web_item(siblings[idx + 1])
                    break
        result["episodes"] = [_web_item(ep) for ep in siblings]
    if item_type in ("movie", "episode"):
        # 打开详情即后台预解析直链（+下一集），点播放时直接命中缓存
        runtime.prefetch_playback(
            item, request.headers.get("user-agent", ""))
        result["subtitles"] = [
            {
                "index": 2 + offset,
                "language": str(sub.get("language") or ""),
                "codec": str(sub.get("codec") or ""),
                "url": (
                    f"/media/api/items/{item_id}/subtitles/{2 + offset}"),
            }
            for offset, sub in enumerate(db.ms_list_subtitles(item_id))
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
    if items:
        enriched, _t = db.ms_query_items(
            ids=[int(r["id"]) for r in items], limit=len(items),
            user_id=_default_user_id(runtime))
        by_id = {int(r["id"]): r for r in enriched}
        items = [by_id.get(int(r["id"]), r) for r in items]
    return {
        "person": _web_item(person),
        "items": [_web_item(item) for item in items],
        "total": len(items),
    }


@router.get("/media/api/items/{item_id}/image/{image_type}")
async def media_item_image(
    request: Request, item_id: int, image_type: str
) -> Any:
    runtime = _runtime(request)
    rows, _total = runtime.db.ms_query_items(ids=[item_id], limit=1)
    if not rows:
        return _error(404, "item_not_found", "条目不存在")
    path = runtime.image_file(rows[0], image_type)
    if path is None:
        return _error(404, "image_not_found", "无此图片")
    return FileResponse(
        path, media_type=image_media_type(path),
        headers={"Cache-Control": "public, max-age=86400"})


@router.get("/media/api/items/{item_id}/subtitles/{index}")
async def media_item_subtitle(
    request: Request, item_id: int, index: int
) -> Any:
    runtime = _runtime(request)
    subtitles = runtime.db.ms_list_subtitles(item_id)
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
    item = runtime.db.ms_get_item(item_id)
    if item is None:
        return _error(404, "item_not_found", "条目不存在")
    decision = await runtime.resolve_stream(
        item, request.headers.get("user-agent", ""))
    if decision.kind == "file":
        return FileResponse(decision.path)
    if decision.kind == "redirect":
        return RedirectResponse(
            decision.url, status_code=302,
            headers={"Cache-Control": "no-store"})
    return _error(
        decision.status or 502, "stream_unavailable",
        decision.error or "播放源不可用")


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
