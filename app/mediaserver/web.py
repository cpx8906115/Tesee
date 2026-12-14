"""媒体服务端网页端 JSON API（供主应用 include，走主应用登录守卫）。

路由：/media/api/home、/media/api/libraries/{id}（支持 genre 流派
过滤）、/media/api/libraries/{id}/genres（流派 facet）、
/media/api/items/{id}（含多版本 versions（含 audio_tracks/
subtitle_tracks）、chapters 章节标记、浏览器可播性预判
playback（含 mse 降级提示）与本地相似推荐 similar）、
/media/api/items/{id}/image/{type}、
/media/api/items/{id}/embedded-subtitles/{stream_index}
（本地文件内嵌文本字幕 ffmpeg 抽取为 WebVTT，media_source_id
选版本）、/media/stream/{id}
（media_source_id 选版本）、POST /media/api/items/{id}/progress。
流派/相似推荐/可播性均为本地计算，无外部请求。

运行时句柄取 ``app.state.mediaserver``（集成层构建后挂载）；未挂载时
按 app.state.db/settings/data_dir 现场构建并缓存，保证路由独立可用。
网页端播放状态使用「默认媒体用户」（第一个 ms_users），无用户时
进度接口返回 409 提示先建用户。本模块不做鉴权——主应用的登录
守卫（AuthMiddleware）统一拦截。
"""

from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import os
import re
import shutil
import time
from datetime import date
from pathlib import Path
from typing import Any

from fastapi import APIRouter, Request
from fastapi.responses import FileResponse, JSONResponse, RedirectResponse, Response

from .dto import image_media_type, parse_genres, user_data

logger = logging.getLogger("mymedia.mediaserver.web")

router = APIRouter()

# 列表响应缓存（A1/A2）：结构类键（流派/相似/合集）只含结构代际，
# 播放进度（playstate）不污染；含播放状态的列表键含
# (structure, playstate) 组合。fresh TTL 放宽到 120s，过期后
# SWR 窗口 600s 内先回旧值、后台单飞重建；冷建同样单飞。
_LIST_CACHE_TTL = 120.0
_LIST_CACHE_SWR_TTL = 600.0
_list_cache: dict[tuple, tuple[float, Any]] = {}
_list_cache_locks: dict[tuple, Any] = {}
_list_cache_refreshing: set[tuple] = set()


def _structure_generation(db: Any) -> int:
    fn = getattr(db, "ms_structure_generation", None) or getattr(
        db, "ms_items_generation", None)
    return int(fn()) if callable(fn) else 0


def _list_generation(db: Any) -> str:
    """含播放状态列表的组合代际（结构+播放状态）。"""
    playstate_fn = getattr(db, "ms_playstate_generation", None)
    playstate = int(playstate_fn()) if callable(playstate_fn) else 0
    return f"{_structure_generation(db)}:{playstate}"


def _list_cache_get(key: tuple) -> Any | None:
    hit = _list_cache.get(key)
    if hit is None or time.monotonic() - hit[0] > _LIST_CACHE_TTL:
        return None
    return hit[1]


def _list_cache_get_stale(key: tuple) -> Any | None:
    hit = _list_cache.get(key)
    if hit is None or time.monotonic() - hit[0] > _LIST_CACHE_SWR_TTL:
        return None
    return hit[1]


def _list_cache_put(key: tuple, payload: Any) -> None:
    if len(_list_cache) > 256:
        _list_cache.clear()
    _list_cache[key] = (time.monotonic(), payload)


async def _cached_payload(key: tuple, compute: Any) -> tuple[Any, bool]:
    """列表 payload 取用：fresh 命中 / SWR 旧值+后台单飞重建 /
    冷建单飞（to_thread 组装，不阻塞事件循环）。返回 (payload, hit)。"""
    cached = _list_cache_get(key)
    if cached is not None:
        return cached, True
    stale = _list_cache_get_stale(key)
    if stale is not None:
        if key not in _list_cache_refreshing:
            _list_cache_refreshing.add(key)

            async def _refresh() -> None:
                try:
                    _list_cache_put(key, await asyncio.to_thread(compute))
                except Exception:
                    logger.exception("列表缓存 SWR 重建失败（保留旧值）")
                finally:
                    _list_cache_refreshing.discard(key)

            asyncio.create_task(_refresh())
        return stale, True
    lock = _list_cache_locks.get(key)
    if lock is None:
        lock = asyncio.Lock()
        _list_cache_locks[key] = lock
    async with lock:
        cached = _list_cache_get(key) or _list_cache_get_stale(key)
        if cached is not None:
            return cached, True
        payload = await asyncio.to_thread(compute)
        _list_cache_put(key, payload)
        return payload, False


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


def _carousel_items(
        db: Any, user_id: int | None = None,
        today: date | None = None, limit: int = 8) -> list[dict]:
    """首页推荐轮播：日种子确定性挑选 + 智能冷却。

    候选池为有背景图的高分电影/剧集；以日期为种子对每条算
    稳定哈希分（评分加权），同日结果不变、次日轮换；冷却：
    近 7 天内播过的、已播完的降权/排除，避免刚看完又推。
    """
    cache_key = ("carousel", user_id,
                 (today or date.today()).isoformat(), limit,
                 _list_generation(db))
    cached = _list_cache_get(cache_key) or _list_cache_get_stale(cache_key)
    if cached is not None:
        return cached
    pool_fn = getattr(db, "ms_home_carousel_pool", None)
    if not callable(pool_fn):
        return []
    try:
        pool = pool_fn(limit=300, user_id=user_id)
    except TypeError:
        pool = pool_fn(limit=300)
    except Exception:
        return []
    if not pool:
        return []
    # 多版本分组去重（同片双源只出一张）
    try:
        grouped, _vm = db.ms_group_item_rows(pool, user_id=user_id)
    except Exception:
        grouped = pool
    day = (today or date.today()).isoformat()
    scored: list[tuple[float, dict]] = []
    for item in grouped:
        rating = float(item.get("community_rating") or 0)
        votes = int(item.get("vote_count") or 0)
        digest = hashlib.sha256(
            f"{day}:{int(item.get('id') or 0)}".encode()).hexdigest()
        jitter = int(digest[:8], 16) / 0xFFFFFFFF
        score = rating + min(votes, 5000) / 5000.0 + jitter * 2.0
        # 智能冷却：已播完排除，近 7 天播过降权
        if item.get("ps_played"):
            continue
        last_played = str(item.get("ps_last_played_at") or "")
        if last_played[:10] >= _days_ago_iso(7, today):
            score -= 3.0
        scored.append((score, item))
    scored.sort(key=lambda pair: (-pair[0], int(pair[1].get("id") or 0)))
    result = [_web_item(item) for _score, item in scored[:limit]]
    _list_cache_put(cache_key, result)
    return result


def _days_ago_iso(days: int, today: date | None = None) -> str:
    from datetime import timedelta

    return ((today or date.today()) - timedelta(days=days)).isoformat()


def _collections_payload(
        db: Any, start: int = 0, limit: int = 60) -> dict[str, Any]:
    cache_key = ("collections", start, limit, _structure_generation(db))
    cached = _list_cache_get(cache_key) or _list_cache_get_stale(cache_key)
    if cached is not None:
        return cached
    lister = getattr(db, "ms_list_collections", None)
    if not callable(lister):
        return {"items": [], "total": 0, "start": start, "limit": limit}
    rows, total = lister(start=start, limit=limit)
    payload = {
        "items": [_web_item(row) for row in rows],
        "total": total, "start": start, "limit": limit,
    }
    _list_cache_put(cache_key, payload)
    return payload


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
    try:
        carousel = _carousel_items(db, user_id)
    except Exception:
        logger.exception("首页轮播计算失败（降级为空）")
        carousel = []
    try:
        collections = _collections_payload(db, limit=24)["items"]
    except Exception:
        logger.exception("首页合集计算失败（降级为空）")
        collections = []
    return {"libraries": libraries, "resume": resume,
            "recent": recent, "recent_total": recent_total,
            "carousel": carousel, "collections": collections}


def _library_payload(db: Any, library: dict, *, start: int, limit: int,
                     sort: str, search: str | None,
                     type_filter: str, types: list | None,
                     user_id: int | None,
                     genre: str = "") -> dict[str, Any]:
    """单库列表响应组装，处理器与预热共用。genre 非空时按流派过滤。"""
    if genre:
        return _genre_library_payload(
            db, library, genre=genre, start=start, limit=limit,
            sort=sort, search=search, type_filter=type_filter,
            types=types, user_id=user_id)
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
        "genre": "",
    }


def warm_list_cache(db: Any, user_id: int | None = None) -> dict[str, float]:
    """预建首页与各库首屏列表响应并填入短时缓存（同步，调用方放线程池）。

    返回各步耗时毫秒（供启动日志/预热报告）；单步失败跳过不中断。
    """
    timings: dict[str, float] = {}
    generation = _list_generation(db)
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
            key = ("library", lid, 0, 60, "SortName", "", "", "",
                   user_id, generation)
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
        elif (key[0] == "library" and len(key) == 10
              and key[2] == 0 and not key[5] and not key[6]
              and not key[7]):
            out.append((key, payload))
    return out


def import_list_cache(entries: Any, generation: Any) -> int:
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
                new_key = (key[0], key[1], generation)
            elif key[0] == "library" and len(key) == 10:
                new_key = key[:9] + (generation,)
            elif key[0] == "library" and len(key) == 9:
                # 旧版快照键（无 genre 元素）：补空流派后回填
                new_key = key[:7] + ("", key[7], generation)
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


# ---------------------------------------------------------------------------
# 播放前编码预判：按容器/视频/音频编码判断浏览器可播性（本地纯函数）。
# 真实流（ms_media_streams）优先；无真实流时只采信文件名中显式出现的
# 编码标记，解析不到判 unknown，绝不把占位 h264/aac 当作可播依据。
# ---------------------------------------------------------------------------

_CONTAINER_EXTS = {
    "mp4", "m4v", "mov", "mkv", "webm", "avi", "wmv", "asf", "flv",
    "rm", "rmvb", "iso", "vob", "mpg", "mpeg", "ts", "m2ts", "mts",
    "3gp", "ogv", "f4v",
}
_CONTAINER_ALIASES = {
    "matroska": "mkv", "mpegts": "ts", "quicktime": "mov",
    "x-msvideo": "avi", "x-matroska": "mkv", "video/mp4": "mp4",
}
_VIDEO_ALIASES = {
    "avc": "h264", "h.264": "h264", "x264": "h264",
    "h265": "hevc", "h.265": "hevc", "x265": "hevc",
    "mpeg-2": "mpeg2video", "mpeg2": "mpeg2video",
    "mpeg-4": "mpeg4", "divx": "mpeg4", "xvid": "mpeg4",
    "vc-1": "vc1", "wmv3": "vc1", "rv40": "rmvb", "realvideo": "rmvb",
}
_AUDIO_ALIASES = {
    "e-ac-3": "eac3", "ddp": "eac3", "ac-3": "ac3",
    "dts-hd": "dts", "dtshd": "dts", "dts:x": "dts", "dtsx": "dts",
    "true-hd": "truehd", "mp4a": "aac", "pcm_s16le": "pcm",
    "pcm_s24le": "pcm", "lpcm": "pcm",
}
# 浏览器普遍无法直接解的容器/视频编码（直链直出，无转码）
_BLOCKED_CONTAINERS = {
    "avi", "wmv", "asf", "flv", "rm", "rmvb", "iso", "vob",
    "mpg", "mpeg", "ts", "m2ts", "mts", "f4v",
}
_BLOCKED_VIDEO = {"vc1", "mpeg2video", "mpeg4", "rmvb", "flv1", "h263"}
# 音频不支持通常只导致无声，不阻断画面：降为 warn
_WARN_AUDIO = {"dts", "truehd", "pcm", "flac", "mp2", "wmapro", "wma"}
_MIME_BY_CONTAINER = {
    "mp4": "video/mp4", "m4v": "video/mp4", "mov": "video/quicktime",
    "mkv": "video/x-matroska", "webm": "video/webm",
    "avi": "video/x-msvideo", "ts": "video/mp2t", "ogv": "video/ogg",
    "3gp": "video/3gpp",
}
_FILENAME_VIDEO_TOKENS = (
    (r"hevc|h\.?265|x265", "hevc"), (r"avc|h\.?264|x264", "h264"),
    (r"av1", "av1"), (r"vp9", "vp9"), (r"vp8", "vp8"),
    (r"vc-?1", "vc1"), (r"mpeg-?4|divx|xvid", "mpeg4"),
    (r"mpeg-?2", "mpeg2video"),
)
_FILENAME_AUDIO_TOKENS = (
    (r"truehd|true-hd", "truehd"), (r"dts(?:-?hd|:x|x)?", "dts"),
    (r"eac3|e-ac-?3|ddp", "eac3"), (r"ac3|ac-?3", "ac3"),
    (r"aac", "aac"), (r"flac", "flac"), (r"opus", "opus"),
    (r"vorbis", "vorbis"), (r"mp3", "mp3"), (r"pcm|lpcm", "pcm"),
)


def _norm_codec(raw: Any, aliases: dict[str, str]) -> str:
    codec = str(raw or "").strip().lower()
    return aliases.get(codec, codec)


def _container_of(item: dict, media_info: dict | None) -> str:
    """容器判定：真实流 container 优先，其次源文件后缀（.strm 穿透）。

    与 dto.container_of 不同：判定不出返回空串而非默认 mkv，
    避免把未知容器误报为 MKV。
    """
    raw = str((media_info or {}).get("container") or "").strip().lower()
    raw = _CONTAINER_ALIASES.get(raw.lstrip("."), raw.lstrip("."))
    if raw in _CONTAINER_EXTS:
        return raw
    for key in ("source_path", "path"):
        suffix = Path(
            str(item.get(key) or "").split("?")[0]).suffix.lower().lstrip(".")
        if suffix in _CONTAINER_EXTS:
            return suffix
    return ""


def _filename_codecs(item: dict) -> tuple[str, str]:
    """文件名显式编码标记 -> (video, audio)，无标记返回空串。"""
    text = " ".join(
        Path(str(item.get(key) or "").split("?")[0]).name
        for key in ("source_path", "path")).lower()
    found: list[str] = []
    for tokens in (_FILENAME_VIDEO_TOKENS, _FILENAME_AUDIO_TOKENS):
        codec = ""
        for pattern, name in tokens:
            if re.search(rf"(?<![a-z0-9]){pattern}(?![a-z0-9])", text):
                codec = name
                break
        found.append(codec)
    return found[0], found[1]


def _ua_family(user_agent: str) -> str:
    ua = str(user_agent or "").lower()
    if "firefox" in ua or "fxios" in ua:
        return "firefox"
    if any(mark in ua for mark in ("chrome", "chromium", "edg/", "crios")):
        return "chrome"
    if "safari" in ua:
        return "safari"
    return ""


def browser_playability(
        container: str, video_codec: str, audio_codec: str,
        user_agent: str = "", video_range: str = "") -> dict[str, Any]:
    """浏览器可播性预判：level ok/warn/blocked/unknown + 中文提示。

    blocked=大概率黑屏（容器/视频编码浏览器不支持且本站无转码）；
    warn=可能黑屏/无声（HEVC 硬解依赖、MKV 在 Safari、DTS 等）；
    unknown=无真实流且文件名无编码标记，无法预判。

    mse={possible, hint} 为附加降级提示（第 5 批）：MKV 容器或
    HEVC 视频时 possible=True，前端可尝试 MSE/原生降级播放，
    失败改用播放器；其余 possible=False、hint 为空串。
    mse 不改变 level/playable/message 的既有语义。
    """
    container = _CONTAINER_ALIASES.get(
        str(container or "").strip().lower().lstrip("."),
        str(container or "").strip().lower().lstrip("."))
    video = _norm_codec(video_codec, _VIDEO_ALIASES)
    audio = _norm_codec(audio_codec, _AUDIO_ALIASES)
    ua = _ua_family(user_agent)
    blocked: list[str] = []
    warned: list[str] = []
    if container in _BLOCKED_CONTAINERS:
        blocked.append(f"{container.upper()} 容器浏览器不支持直接播放")
    if video in _BLOCKED_VIDEO:
        blocked.append(f"{video.upper()} 视频编码浏览器不支持")
    if container == "mkv":
        if ua == "safari":
            blocked.append("Safari 不支持 MKV 容器")
        else:
            warned.append("MKV 容器在 Safari 等浏览器无法播放"
                          "（Chrome 通常可播）")
    if container == "webm" and ua == "safari":
        warned.append("Safari 对 WebM 支持有限，可能无法播放")
    if container == "mov" and ua in ("chrome", "firefox"):
        warned.append("MOV 容器在当前浏览器可能无法播放")
    if video == "hevc":
        if ua == "firefox":
            blocked.append("Firefox 不支持 HEVC/H.265 视频编码")
        elif ua == "chrome":
            warned.append("HEVC/H.265 依赖浏览器与设备硬解，可能黑屏")
        elif not ua:
            warned.append("HEVC/H.265 在部分浏览器（如 Firefox）"
                          "无法播放，Chrome 依赖设备硬解")
    elif video == "av1":
        if ua == "safari":
            warned.append("Safari 对 AV1 支持有限，可能黑屏")
    elif video in ("vp9", "vp8"):
        if ua == "safari":
            warned.append(f"Safari 对 {video.upper()} 支持有限，可能黑屏")
        elif container in ("mp4", "m4v", "mov"):
            warned.append(f"{video.upper()} 封装在 MP4/MOV 中"
                          "部分浏览器无法播放")
    if audio in _WARN_AUDIO:
        warned.append(f"{audio.upper()} 音频浏览器通常不支持，可能无声")
    elif audio in ("ac3", "eac3") and ua in ("chrome", "firefox", ""):
        warned.append(f"{audio.upper()} 音频在部分浏览器可能无声")
    if str(video_range or "") == "DolbyVision":
        warned.append("杜比视界在浏览器中可能偏色或黑屏")
    spec = " · ".join(
        part for part in (container.upper(), video.upper(),
                          audio.upper()) if part)
    if blocked:
        level, playable = "blocked", False
        message = (
            f"浏览器大概率无法播放：{'；'.join(blocked)}。"
            "本站为直链直出、无转码，继续播放可能黑屏；"
            "建议改用 SenPlayer、Infuse 等播放器连接媒体服务端播放"
            + ("，或在下方选择其他版本。" if warned else "。"))
    elif not container and not video:
        level, playable = "unknown", None
        message = ("未能预判浏览器可播性（无媒体流信息）。"
                   "如播放黑屏或无声，多为编码不受浏览器支持，"
                   "请改用 SenPlayer、Infuse 等播放器连接媒体服务端。")
    elif warned:
        level, playable = "warn", None
        message = (
            f"浏览器可能无法正常播放：{'；'.join(warned)}。"
            "如出现黑屏或无声，请改用 SenPlayer、Infuse 等播放器"
            "连接媒体服务端，或选择其他版本。")
    elif not video:
        level, playable = "unknown", None
        message = (f"容器为 {container.upper()}，但缺少视频编码信息，"
                   "未能预判可播性。如播放黑屏或无声，请改用 "
                   "SenPlayer、Infuse 等播放器连接媒体服务端。")
    else:
        level, playable = "ok", True
        message = f"浏览器可直接播放（{spec}）。"
    mse_possible = container == "mkv" or video == "hevc"
    return {
        "level": level,
        "playable": playable,
        "container": container,
        "video_codec": video,
        "audio_codec": audio,
        "spec": spec,
        "message": message,
        "reasons": blocked + warned,
        "mime_type": _MIME_BY_CONTAINER.get(container, ""),
        "mse": {
            "possible": mse_possible,
            "hint": (
                "可尝试 MSE/原生降级播放；如失败，请改用 "
                "SenPlayer、Infuse 等播放器连接媒体服务端。"
                if mse_possible else ""),
        },
    }


# ---------------------------------------------------------------------------
# 第 5 批播放增强：音轨/内嵌字幕轨载荷、章节标记、内嵌字幕抽取。
# 轨道数据来自真实流（ms_media_streams 的 Emby DTO 风格流数组）；
# 无真实流时音轨仅以文件名显式编码标记兜底单轨（见 _audio_tracks），
# 字幕轨不兜底（文件名无内嵌字幕信息）。外挂字幕不在 subtitle_tracks
# 内，仍走详情 subtitles / /subtitles/{index} 既有通道。
# ---------------------------------------------------------------------------

#: 可抽取为 WebVTT 的文本字幕 codec（ffprobe codec_name 口径）
_TEXT_SUBTITLE_CODECS = {
    "subrip", "srt", "ass", "ssa", "webvtt", "mov_text", "text",
}
#: 图形字幕 codec（无法转文本，抽取端点回 415）
_GRAPHIC_SUBTITLE_CODECS = {
    "pgs", "hdmv_pgs_subtitle", "hdmv", "dvd_subtitle", "dvdsub",
    "dvb_subtitle", "dvbsub", "xsub", "vobsub",
}
_EMBEDDED_SUBTITLE_TIMEOUT_SEC = 60.0
_EMBEDDED_SUBTITLE_MAX_BYTES = 8 * 1024 * 1024


def _stream_index(stream: dict, fallback: int) -> int:
    try:
        return int(stream.get("Index"))
    except (TypeError, ValueError):
        return fallback


def _track_display_title(stream: dict, codec: str, extra: str = "") -> str:
    """轨道展示名：真实流 DisplayTitle 优先，其次标题/语言/编码拼装。"""
    display = str(stream.get("DisplayTitle") or "").strip()
    if display:
        return display
    parts = [
        str(stream.get("Title") or "").strip(),
        str(stream.get("Language") or "").strip(),
        codec.upper(),
        str(extra or "").strip(),
    ]
    seen: list[str] = []
    for part in parts:
        if part and part not in seen:
            seen.append(part)
    return " ".join(seen)


def _audio_tracks(member: dict, streams: list[dict]) -> list[dict]:
    """音轨列表：真实流 Audio 轨按 Index 排序。

    无真实流（streams 为空）时：文件名有显式音频编码标记才给
    单轨兜底（index=1 为名义序号、非保证的 ffmpeg 流索引，
    仅供展示；声道/布局取文件名标记），无标记返回空列表，
    绝不以占位 aac 冒充。已有真实流但无音轨时同样返回空列表
    （真实数据为准，不再兜底）。
    """
    tracks = []
    for position, stream in enumerate(streams):
        if str(stream.get("Type") or "") != "Audio":
            continue
        codec = _norm_codec(stream.get("Codec"), _AUDIO_ALIASES)
        layout = str(stream.get("ChannelLayout") or "")
        try:
            channels = int(stream.get("Channels") or 0) or None
        except (TypeError, ValueError):
            channels = None
        tracks.append({
            "index": _stream_index(stream, position),
            "codec": codec,
            "language": str(stream.get("Language") or ""),
            "title": str(stream.get("Title") or ""),
            "channels": channels,
            "channel_layout": layout,
            "is_default": bool(stream.get("IsDefault")),
            "display_title": _track_display_title(stream, codec, layout),
        })
    if tracks or streams:
        return sorted(tracks, key=lambda t: t["index"])
    _video_codec, audio_codec = _filename_codecs(member)
    if not audio_codec:
        return []
    from .media_streams import parse_filename_streams

    parsed = next(
        (s for s in parse_filename_streams(member)
         if str(s.get("Type") or "") == "Audio"), {})
    layout = str(parsed.get("ChannelLayout") or "")
    try:
        channels = int(parsed.get("Channels") or 0) or None
    except (TypeError, ValueError):
        channels = None
    return [{
        "index": 1,
        "codec": audio_codec,
        "language": "",
        "title": "",
        "channels": channels,
        "channel_layout": layout,
        "is_default": True,
        "display_title": " ".join(
            part for part in (audio_codec.upper(), layout) if part),
    }]


def _subtitle_tracks(primary_id: int, member: dict,
                     streams: list[dict]) -> list[dict]:
    """内嵌字幕轨列表（不含外挂）：真实流 Subtitle 且非 IsExternal。

    text=True 的文本字幕给抽取 url（media_source_id 指向本版本
    成员）；图形/其它非文本字幕 text=False、url 为空串，前端
    据此置灰并提示改用播放器。无真实流返回空列表。
    """
    member_id = int(member["id"])
    tracks = []
    for position, stream in enumerate(streams):
        if str(stream.get("Type") or "") != "Subtitle":
            continue
        if stream.get("IsExternal"):
            continue
        codec = str(stream.get("Codec") or "").strip().lower()
        index = _stream_index(stream, position)
        is_text = codec in _TEXT_SUBTITLE_CODECS
        display = _track_display_title(stream, codec)
        if stream.get("IsForced") and "强制" not in display:
            display = f"{display} 强制".strip()
        tracks.append({
            "index": index,
            "codec": codec,
            "language": str(stream.get("Language") or ""),
            "title": str(stream.get("Title") or ""),
            "is_default": bool(stream.get("IsDefault")),
            "is_forced": bool(stream.get("IsForced")),
            "display_title": display,
            "text": is_text,
            "url": (
                f"/media/api/items/{int(primary_id)}"
                f"/embedded-subtitles/{index}"
                f"?media_source_id={member_id}" if is_text else ""),
        })
    return sorted(tracks, key=lambda t: t["index"])


def _chapters_payload(item: dict) -> list[dict[str, Any]]:
    """章节标记：intro/credits ticks -> 秒；无数据空列表。

    intro 仅有 end 时 start 取 0；仅有 start（或 end<=start）
    时 end_seconds 为 None（前端按「跳过片头至 end」时需判空）。
    credits 只有起点，end_seconds 恒为 None。
    """

    def _seconds(raw: Any) -> float | None:
        try:
            ticks = int(raw)
        except (TypeError, ValueError):
            return None
        if ticks < 0:
            return None
        return round(ticks / 10_000_000, 3)

    chapters: list[dict[str, Any]] = []
    intro_start = _seconds(item.get("intro_start_ticks"))
    intro_end = _seconds(item.get("intro_end_ticks"))
    if intro_start is not None or intro_end is not None:
        start = intro_start if intro_start is not None else 0.0
        chapters.append({
            "type": "intro",
            "start_seconds": start,
            "end_seconds": (
                intro_end if intro_end is not None
                and intro_end > start else None),
            "label": "片头",
        })
    credits_start = _seconds(item.get("credits_start_ticks"))
    if credits_start is not None:
        chapters.append({
            "type": "credits",
            "start_seconds": credits_start,
            "end_seconds": None,
            "label": "片尾",
        })
    return chapters


def _version_payload(primary_id: int, member: dict,
                     media_info: dict | None, *, is_primary: bool,
                     multi: bool, user_agent: str = "") -> dict[str, Any]:
    """单版本载荷：来源标签/容器/编码/分辨率/可播性/直链/音轨/字幕轨。"""
    from . import versions as versions_mod

    streams = [
        s for s in ((media_info or {}).get("streams") or [])
        if isinstance(s, dict)]
    video_stream = next(
        (s for s in streams if str(s.get("Type")) == "Video"
         and s.get("IsDefault")),
        next((s for s in streams if str(s.get("Type")) == "Video"), None))
    audio_stream = next(
        (s for s in streams if str(s.get("Type")) == "Audio"
         and s.get("IsDefault")),
        next((s for s in streams if str(s.get("Type")) == "Audio"), None))
    if video_stream is not None or audio_stream is not None:
        video_codec = str((video_stream or {}).get("Codec") or "")
        audio_codec = str((audio_stream or {}).get("Codec") or "")
        video_range = str((video_stream or {}).get("VideoRangeType") or "")
    else:
        video_codec, audio_codec = _filename_codecs(member)
        video_range = ""
    width = int((video_stream or {}).get("Width") or 0)
    height = int((video_stream or {}).get("Height") or 0)
    if width >= 3800 or height >= 2100:
        resolution = "4K"
    elif height:
        resolution = f"{height}p"
    else:
        resolution = ""
        title = str((video_stream or {}).get("DisplayTitle") or "")
        match = re.match(r"(4K|\d{3,4}p)\b", title)
        if match:
            resolution = match.group(1)
    container = _container_of(member, media_info)
    size_bytes = (media_info or {}).get("size_bytes") \
        or member.get("file_size")
    return {
        "id": int(member["id"]),
        "name": versions_mod.version_name(member, media_info, multi=multi),
        "label": versions_mod.source_label(member, media_info),
        "is_primary": bool(is_primary),
        "container": container,
        "video_codec": _norm_codec(video_codec, _VIDEO_ALIASES),
        "audio_codec": _norm_codec(audio_codec, _AUDIO_ALIASES),
        "resolution": resolution,
        "width": width or None,
        "height": height or None,
        "size_bytes": int(size_bytes) if size_bytes else None,
        "bitrate": int((media_info or {}).get("bitrate") or 0) or None,
        "stream_url": (
            f"/media/stream/{primary_id}"
            f"?media_source_id={int(member['id'])}"),
        "playability": browser_playability(
            container, video_codec, audio_codec,
            user_agent=user_agent, video_range=video_range),
        "audio_tracks": _audio_tracks(member, streams),
        "subtitle_tracks": _subtitle_tracks(primary_id, member, streams),
    }


def _parse_json_list(raw: Any) -> list[str]:
    if isinstance(raw, (list, tuple)):
        return [str(v) for v in raw if str(v).strip()]
    try:
        parsed = json.loads(str(raw or "[]"))
    except (TypeError, ValueError):
        return []
    return [str(v) for v in parsed if str(v).strip()] \
        if isinstance(parsed, list) else []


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
        "logo_url": (
            f"/media/api/items/{item_id}/image/Logo"
            if item.get("logo_path") else ""),
        "thumb_url": (
            f"/media/api/items/{item_id}/image/Thumb"
            if item.get("thumb_path") else ""),
        "playable": item_type in ("movie", "episode", "video"),
        "stream_url": (
            f"/media/stream/{item_id}"
            if item_type in ("movie", "episode", "video") else ""),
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
    # 第 4 批：关键词/自定义标签/票数/合集/人物资料
    out["keywords"] = _parse_json_list(item.get("keywords_json"))
    out["custom_tags"] = _parse_json_list(item.get("custom_tags_json"))
    out["tags"] = out["custom_tags"]
    if item.get("vote_count") is not None:
        out["vote_count"] = int(item["vote_count"])
    if item.get("collection_tmdb_id"):
        out["collection"] = {
            "tmdb_id": int(item["collection_tmdb_id"]),
            "name": str(item.get("collection_name") or ""),
        }
    if item_type == "boxset":
        out["member_count"] = int(item.get("member_count") or 0)
        out["item_count"] = int(item.get("item_count") or 0)
        if item.get("first_year"):
            out["first_year"] = int(item["first_year"])
        if item.get("last_year"):
            out["last_year"] = int(item["last_year"])
    if item_type == "person":
        out["birthday"] = str(item.get("person_birthday") or "")
        out["deathday"] = str(item.get("person_deathday") or "")
        out["place_of_birth"] = str(
            item.get("person_place_of_birth") or "")
        out["department"] = str(item.get("person_department") or "")
    if item.get("person_role"):
        out["person_role"] = str(item["person_role"]).replace(
            ",", " / ")
    if item.get("person_kind"):
        out["person_kind"] = str(item["person_kind"])
    if item.get("official_rating"):
        out["official_rating"] = str(item["official_rating"])
    # 多版本：同集/同片双源只出一张卡，versions 供播放页选版本
    members = versions or []
    out["version_count"] = len(members) if members else 1
    if len(members) > 1:
        if media_map is None:
            media_map = {}
            if db is not None:
                try:
                    media_map = db.ms_get_media_streams_batch(
                        [int(m["id"]) for m in members])
                except Exception:
                    media_map = {}
        out["versions"] = [
            _version_payload(
                item_id, m, media_map.get(int(m["id"])),
                is_primary=(index == 0), multi=True)
            for index, m in enumerate(members)]
    else:
        out["versions"] = []
    return out


def _default_user_id(runtime: Any) -> int | None:
    user = runtime.default_media_user()
    return int(user["id"]) if user else None


# ---------------------------------------------------------------------------
# 流派筛选与本地相似推荐：只读瘦身查询（id/流派/年份等）+ 多版本分组
# 去重，分页/计数按组；无只读查询能力的替身 db 回退 ms_* 分组查询。
# ---------------------------------------------------------------------------

_SLIM_COLUMNS = (
    "i.id, i.library_id, i.parent_id, i.type, i.name, i.sort_name, "
    "i.year, i.tmdb_id, i.genres_json, i.community_rating, i.added_at, "
    "i.path, i.source_path, i.season_no, i.episode_no, "
    "series.id AS series_id, season.season_no AS season_no_fb")
_SLIM_JOINS = (
    "FROM ms_items i "
    "LEFT JOIN ms_items season ON season.id=i.parent_id "
    "AND i.type='episode' "
    "LEFT JOIN ms_items series ON series.id=season.parent_id ")


def _ro_rows(db: Any, sql: str, params: tuple) -> list[dict] | None:
    """只读瘦身查询；db 无此能力或查询失败返回 None 走回退路径。"""
    getter = getattr(db, "query_all_ro_batched", None) \
        or getattr(db, "query_all_ro", None)
    if not callable(getter):
        return None
    try:
        return getter(sql, params)
    except Exception:
        logger.exception("媒体瘦身只读查询失败，回退分组查询")
        return None


def _slim_items(db: Any, *, types: list[str],
                library_id: int | None = None,
                top_level_only: bool = True) -> list[dict] | None:
    marks = ", ".join("?" for _ in types)
    sql = f"SELECT {_SLIM_COLUMNS} {_SLIM_JOINS}WHERE i.type IN ({marks})"
    params: list[Any] = list(types)
    if top_level_only:
        sql += " AND i.parent_id IS NULL"
    if library_id is not None:
        sql += " AND i.library_id=?"
        params.append(int(library_id))
    sql += " ORDER BY i.sort_name COLLATE NOCASE, i.id"
    return _ro_rows(db, sql, tuple(params))


def _group_slim(rows: list[dict]) -> list[dict[str, Any]]:
    """瘦身行按多版本分组：组流派取成员并集，代表行取首现成员。"""
    from . import versions as versions_mod

    groups: list[dict[str, Any]] = []
    index: dict[Any, dict[str, Any]] = {}
    for row in rows:
        key = versions_mod.group_key(row) or ("single", int(row["id"]))
        group = index.get(key)
        if group is None:
            group = {"key": key, "members": [], "genres": [],
                     "rep": row}
            index[key] = group
            groups.append(group)
        group["members"].append(row)
        for genre in parse_genres(row):
            if genre not in group["genres"]:
                group["genres"].append(genre)
    return groups


def _library_genre_groups(db: Any, library_id: int) -> list[dict] | None:
    """本库顶层电影/剧集分组（按条目代际短时缓存），供 facet/筛选共用。"""
    cache_key = ("genre_groups", int(library_id),
                 _structure_generation(db))
    cached = _list_cache_get(cache_key) or _list_cache_get_stale(cache_key)
    if cached is not None:
        return cached
    rows = _slim_items(db, types=["movie", "series"],
                       library_id=int(library_id))
    if rows is None:
        return None
    groups = _group_slim(rows)
    _list_cache_put(cache_key, groups)
    return groups


def _genre_facets(groups: list[dict]) -> list[dict[str, Any]]:
    counts: dict[str, int] = {}
    for group in groups:
        for genre in group["genres"]:
            counts[genre] = counts.get(genre, 0) + 1
    return [{"name": name, "count": count} for name, count in sorted(
        counts.items(), key=lambda kv: (-kv[1], kv[0]))]


def _library_genres(db: Any, library_id: int) -> list[dict[str, Any]]:
    """本库流派 facet（按组计数，降序）；瘦身查询不可用时分组查询兜底。"""
    groups = _library_genre_groups(db, library_id)
    if groups is not None:
        return _genre_facets(groups)
    rows, _total, _vm = db.ms_query_items_grouped(
        library_id=int(library_id), types=["movie", "series"],
        limit=None)
    return _genre_facets(_group_slim(rows))


def _genre_sort_key(sort: str):
    if sort == "DateCreated":
        return lambda g: (str(g["rep"].get("added_at") or ""),
                          int(g["rep"]["id"]))
    if sort == "ProductionYear":
        return lambda g: (int(g["rep"].get("year") or 0),
                          str(g["rep"].get("sort_name") or "").casefold(),
                          int(g["rep"]["id"]))
    return lambda g: (str(g["rep"].get("sort_name")
                          or g["rep"].get("name") or "").casefold(),
                      int(g["rep"]["id"]))


def _genre_library_payload(db: Any, library: dict, *, genre: str,
                           start: int, limit: int, sort: str,
                           search: str | None, type_filter: str,
                           types: list | None,
                           user_id: int | None) -> dict[str, Any]:
    """按流派过滤的单库列表：过滤/分页/计数均在多版本分组后进行。"""
    library_id = int(library["id"])
    if search:
        # 搜索走内存索引相关性排序，结果集小：全量取回后按流派过滤
        rows, _total, version_map_all = db.ms_query_items_grouped(
            library_id=library_id, recursive=True, types=types,
            search=search, sort=sort, start=0, limit=None,
            user_id=user_id)
        matched = [
            row for row in rows
            if genre in {
                g for member in version_map_all.get(int(row["id"]), [row])
                for g in parse_genres(member)}]
        total = len(matched)
        page = matched[start:start + limit]
        version_map = {
            int(row["id"]): version_map_all.get(int(row["id"]), [row])
            for row in page}
        items = page
    else:
        if types:
            rows = _slim_items(
                db, types=types, library_id=library_id,
                top_level_only=types == ["movie", "series"]
                or set(types) <= {"movie", "series"})
            groups = _group_slim(rows) if rows is not None else None
        else:
            groups = _library_genre_groups(db, library_id)
        if groups is None:
            # 回退：分组查询全量后过滤（替身 db 无只读查询时）
            rows, _total, _vm = db.ms_query_items_grouped(
                library_id=library_id, types=types or ["movie", "series"],
                sort=sort, start=0, limit=None, user_id=user_id)
            groups = _group_slim(rows)
        matched_groups = [g for g in groups if genre in g["genres"]]
        matched_groups.sort(key=_genre_sort_key(sort),
                            reverse=(sort == "DateCreated"))
        total = len(matched_groups)
        page_groups = matched_groups[start:start + limit]
        rep_ids = [int(g["rep"]["id"]) for g in page_groups]
        if rep_ids:
            items, _t, version_map = db.ms_query_items_grouped(
                ids=rep_ids, limit=len(rep_ids), user_id=user_id)
        else:
            items, version_map = [], {}
    media_map = _multi_media_map(db, version_map)
    return {
        "library": {
            "id": library_id,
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
        "genre": genre,
        "genres": _library_genres(db, library_id),
    }


def _similar_pool(db: Any, target_type: str) -> list[dict] | None:
    """同类型顶层条目分组池（跨库，按代际短时缓存），供相似推荐。"""
    cache_key = ("similar_pool", target_type, _structure_generation(db))
    cached = _list_cache_get(cache_key) or _list_cache_get_stale(cache_key)
    if cached is not None:
        return cached
    rows = _slim_items(db, types=[target_type])
    if rows is None:
        return None
    groups = _group_slim(rows)
    _list_cache_put(cache_key, groups)
    return groups


def _similar_items(db: Any, item: dict, user_id: int | None,
                   limit: int = 12) -> list[dict[str, Any]]:
    """本地相似推荐：共同流派/演职员/年份接近加权，无外部请求。

    电影推电影、剧集推剧集；季/单集以所属剧集为基准推剧集。
    无共同流派且无共同演职员的不推荐（年份接近 alone 不入选）。
    """
    item_type = str(item.get("type") or "")
    base = item
    if item_type in ("season", "episode"):
        series_id = item.get("series_id")
        if not series_id and item_type == "season":
            series_id = item.get("parent_id")
        if not series_id:
            return []
        base = db.ms_get_item(int(series_id)) or {}
        if str(base.get("type") or "") != "series":
            return []
        item_type = "series"
    if item_type not in ("movie", "series"):
        return []
    base_id = int(base.get("id") or 0)
    base_genres = parse_genres(base)
    base_year = int(base["year"]) if base.get("year") else None
    base_tmdb = int(base["tmdb_id"]) if base.get("tmdb_id") else None
    # 共同演职员：基准条目前 12 位演职员各自的作品（本地链接表）
    shared_people: dict[int, list[str]] = {}
    try:
        people = db.ms_get_item_people_effective(base_id)[:12]
    except Exception:
        people = []
    for person in people:
        person_id = person.get("person_id")
        if not person_id:
            continue
        try:
            works = db.ms_person_items(int(person_id))
        except Exception:
            works = []
        for work in works:
            if str(work.get("type") or "") != item_type:
                continue
            work_id = int(work["id"])
            if work_id == base_id:
                continue
            names = shared_people.setdefault(work_id, [])
            name = str(person.get("name") or "")
            if name and name not in names:
                names.append(name)
    if not base_genres and not shared_people:
        return []
    groups = _similar_pool(db, item_type)
    if groups is None:
        # 回退：仅演职员候选（替身 db 无只读查询时不做全库扫描）
        if not shared_people:
            return []
        rows, _t, _vm = db.ms_query_items_grouped(
            ids=sorted(shared_people), limit=len(shared_people),
            user_id=user_id)
        groups = _group_slim(rows)
    scored: list[tuple[float, dict, list[str], list[str]]] = []
    for group in groups:
        member_ids = {int(m["id"]) for m in group["members"]}
        if base_id in member_ids:
            continue
        rep = group["rep"]
        if base_tmdb and any(
                int(m["tmdb_id"]) == base_tmdb
                for m in group["members"] if m.get("tmdb_id")):
            continue  # 同一作品的另一库副本不算相似
        shared_genres = [g for g in base_genres if g in group["genres"]]
        people_names: list[str] = []
        for member_id in member_ids:
            for name in shared_people.get(member_id, []):
                if name not in people_names:
                    people_names.append(name)
        if not shared_genres and not people_names:
            continue
        score = len(shared_genres) * 3.0 + min(len(people_names), 4) * 4.0
        year = int(rep["year"]) if rep.get("year") else None
        if base_year and year:
            diff = abs(year - base_year)
            score += (2.0 if diff == 0 else 1.5 if diff <= 2
                      else 1.0 if diff <= 5 else 0.5 if diff <= 10 else 0.0)
        rating = rep.get("community_rating")
        if rating is not None:
            score += min(float(rating), 10.0) / 20.0
        scored.append((score, group, shared_genres, people_names))
    scored.sort(key=lambda entry: (
        -entry[0],
        -float(entry[1]["rep"].get("community_rating") or 0),
        str(entry[1]["rep"].get("sort_name")
            or entry[1]["rep"].get("name") or "").casefold()))
    top = scored[:max(1, limit)]
    if not top:
        return []
    rep_ids = [int(entry[1]["rep"]["id"]) for entry in top]
    rows, _t, version_map = db.ms_query_items_grouped(
        ids=rep_ids, limit=len(rep_ids), user_id=user_id)
    by_rep: dict[int, dict] = {}
    # ids 查询返回主条目，可能与代表行不同：按组成员 id 对齐
    member_to_entry: dict[int, tuple] = {}
    for entry in top:
        for member in entry[1]["members"]:
            member_to_entry[int(member["id"])] = entry
    for row in rows:
        entry = member_to_entry.get(int(row["id"]))
        if entry is None:
            group_members = version_map.get(int(row["id"]), [])
            entry = next(
                (member_to_entry[int(m["id"])] for m in group_members
                 if int(m["id"]) in member_to_entry), None)
        if entry is not None:
            by_rep[int(entry[1]["rep"]["id"])] = row
    media_map = _multi_media_map(db, version_map)
    out: list[dict[str, Any]] = []
    for score, group, shared_genres, people_names in top:
        row = by_rep.get(int(group["rep"]["id"]))
        if row is None:
            continue
        card = _web_item(
            row, versions=version_map.get(int(row["id"])),
            db=db, media_map=media_map)
        reasons: list[str] = []
        if shared_genres:
            reasons.append("共同流派：" + "、".join(shared_genres[:3]))
        if people_names:
            reasons.append("共同演职员：" + "、".join(people_names[:3]))
        year = int(row["year"]) if row.get("year") else None
        if base_year and year and abs(year - base_year) <= 5:
            reasons.append(f"年份接近（{year}）")
        card["similar_score"] = round(score, 2)
        card["similar_reasons"] = reasons
        card["shared_genres"] = shared_genres
        card["shared_people"] = people_names
        out.append(card)
    return out


@router.get("/media/api/home")
async def media_home(request: Request) -> Any:
    await _await_warm(request)
    runtime = _runtime(request)
    db = runtime.db
    user_id = _default_user_id(runtime)
    cache_key = ("home", user_id, _list_generation(db))
    payload, hit = await _cached_payload(
        cache_key, lambda: _home_payload(db, user_id))
    return _cached_json(payload, hit=hit)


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


@router.get("/media/api/collections")
async def media_collections(request: Request) -> Any:
    """合集列表（至少一部本地成员），分页。"""
    runtime = _runtime(request)
    db = runtime.db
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
    return await asyncio.to_thread(
        _collections_payload, db, start, limit)


@router.get("/media/api/collections/{collection_id}")
async def media_collection_detail(
        request: Request, collection_id: int) -> Any:
    """合集详情：collection_id 为合集条目 id 或 TMDB 合集 id。"""
    runtime = _runtime(request)
    db = runtime.db
    user_id = _default_user_id(runtime)

    def _load() -> dict[str, Any] | None:
        boxset = db.ms_get_item(collection_id)
        if boxset is None or str(boxset.get("type")) != "boxset":
            # 按 TMDB 合集 id 直查（collection_tmdb_id 同口径）
            getter = getattr(db, "ms_get_boxset_by_tmdb", None)
            boxset = getter(collection_id) if callable(getter) else None
            if boxset is None:
                return None
        members = db.ms_collection_items(int(boxset["tmdb_id"]))
        version_map: dict[int, list[dict]] = {}
        if members:
            enriched, _t = db.ms_query_items(
                ids=[int(r["id"]) for r in members],
                limit=len(members), user_id=user_id)
            by_id = {int(r["id"]): r for r in enriched}
            members = [by_id.get(int(r["id"]), r) for r in members]
            members, version_map = db.ms_group_item_rows(
                members, user_id=user_id)
            members.sort(key=lambda r: (
                int(r.get("year") or 9999),
                str(r.get("sort_name") or ""), int(r["id"])))
        media_map = _multi_media_map(db, version_map)
        collection = _web_item(boxset)
        collection["member_count"] = len(members)
        return {
            "collection": collection,
            "items": [
                _web_item(item,
                          versions=version_map.get(int(item["id"])),
                          db=db, media_map=media_map)
                for item in members],
            "total": len(members),
        }

    payload = await asyncio.to_thread(_load)
    if payload is None:
        return _error(404, "collection_not_found", "合集不存在")
    return payload


@router.post("/media/api/items/{item_id}/tags")
async def media_item_tags(request: Request, item_id: int) -> Any:
    """自定义标签整体替换：JSON {tags:[...]} 或表单 tags 逗号分隔。"""
    runtime = _runtime(request)
    db = runtime.db
    if db.ms_get_item(item_id) is None:
        return _error(404, "item_not_found", "条目不存在")
    tags: list[str] = []
    content_type = request.headers.get("content-type", "")
    if "application/json" in content_type:
        try:
            body = await request.json()
        except Exception:
            body = {}
        raw = body.get("tags") if isinstance(body, dict) else []
        if isinstance(raw, list):
            tags = [str(t) for t in raw]
        elif isinstance(raw, str):
            tags = [t.strip() for t in re.split(r"[,，、]", raw)]
    else:
        form = await request.form()
        raw_tags = form.getlist("tags") if hasattr(
            form, "getlist") else [form.get("tags")]
        for value in raw_tags:
            tags.extend(
                t.strip() for t in re.split(r"[,，、]", str(value or "")))
    saved = db.ms_set_custom_tags(item_id, tags)
    if saved is None:
        return _error(404, "item_not_found", "条目不存在")
    return {"id": item_id, "custom_tags": saved, "tags": saved}


@router.get("/media/api/libraries/{library_id}/image")
async def media_library_image(request: Request, library_id: int) -> Any:
    runtime = _runtime(request)
    path = await asyncio.to_thread(runtime.library_image_file, library_id)
    if path is None:
        return _error(404, "image_not_found", "无此图片")
    return _image_response(request, Path(path))


@router.get("/media/api/libraries/{library_id}/genres")
async def media_library_genres(request: Request, library_id: int) -> Any:
    """本库流派 facet：[{name, count}]，计数按多版本组（本地计算）。"""
    runtime = _runtime(request)
    db = runtime.db
    if db.ms_get_library(library_id) is None:
        return _error(404, "library_not_found", "媒体库不存在")
    genres = await asyncio.to_thread(_library_genres, db, library_id)
    return {"library_id": library_id, "genres": genres}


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
        "movie", "series", "season", "episode", "folder", "video") else None
    genre = str(query.get("genre") or "").strip()[:64]
    user_id = _default_user_id(runtime)
    cache_key = (
        "library", library_id, start, limit, sort, search or "",
        type_filter, genre, user_id, _list_generation(db))
    payload, hit = await _cached_payload(
        cache_key,
        lambda: _library_payload(
            db, library, start=start, limit=limit, sort=sort,
            search=search, type_filter=type_filter, types=types,
            user_id=user_id, genre=genre))
    return _cached_json(payload, hit=hit)


def _item_detail_payload(request: Request, runtime: Any, db: Any,
                         user_id: int | None, item_id: int) -> Any:
    """详情 payload 同步组装（A3：端点经 to_thread 执行）。"""
    # 多版本：传组内任一 id 返回主条目详情
    rows, _total, version_map = db.ms_query_items_grouped(
        ids=[item_id], limit=1, user_id=user_id)
    if not rows:
        return None
    item = rows[0]
    item_id = int(item["id"])
    members = version_map.get(item_id) or [item]
    result: dict[str, Any] = {
        "item": _web_item(item, versions=members, db=db)}
    item_type = str(item.get("type") or "")
    # 多版本全量载荷（单版本也给一份）：播放页选版本 + 编码预判提示
    user_agent = request.headers.get("user-agent", "")
    try:
        member_media = db.ms_get_media_streams_batch(
            [int(m["id"]) for m in members])
    except Exception:
        member_media = {}
    versions_payload = [
        _version_payload(
            item_id, member, member_media.get(int(member["id"])),
            is_primary=(index == 0), multi=len(members) > 1,
            user_agent=user_agent)
        for index, member in enumerate(members)]
    result["versions"] = versions_payload
    result["item"]["versions"] = versions_payload
    result["item"]["version_count"] = len(members)
    if item_type in ("movie", "episode", "video") and versions_payload:
        result["playback"] = versions_payload[0]["playability"]
        result["item"]["playback"] = result["playback"]
    # 章节标记（片头/片尾）：主条目优先，主条目无数据时取组内
    # 首个有标记的成员；无数据恒为空列表（前端判空即可）。
    result["chapters"] = _chapters_payload(item)
    if not result["chapters"]:
        for member in members:
            result["chapters"] = _chapters_payload(member)
            if result["chapters"]:
                break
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
    elif item_type == "folder":
        children = db.ms_children(item_id, user_id=user_id)
        result["children"] = [
            _web_item(child, db=db) for child in children]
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
    if item_type in ("movie", "episode", "video"):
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
    # 合集：成员条目给合集入口（boxset id），合集条目给成员列表
    try:
        if item_type == "boxset" and item.get("tmdb_id"):
            members = db.ms_collection_items(int(item["tmdb_id"]))
            grouped_members, member_versions = db.ms_group_item_rows(
                members, user_id=user_id) if members else ([], {})
            grouped_members.sort(key=lambda r: (
                int(r.get("year") or 9999),
                str(r.get("sort_name") or ""), int(r["id"])))
            result["collection_items"] = [
                _web_item(m, versions=member_versions.get(int(m["id"])),
                          db=db)
                for m in grouped_members]
            result["item"]["member_count"] = len(grouped_members)
        elif item.get("collection_tmdb_id"):
            getter = getattr(db, "ms_get_boxset_by_tmdb", None)
            boxset = getter(int(item["collection_tmdb_id"])) \
                if callable(getter) else None
            if boxset is not None:
                result["collection"] = _web_item(boxset)
                if result["item"].get("collection"):
                    result["item"]["collection"]["id"] = int(
                        boxset["id"])
    except Exception:
        logger.exception("合集详情组装失败（降级）")
    # 本地相似推荐（流派/年份/演职员）：失败只降级为空，不拖垮详情
    try:
        result["similar"] = _similar_items(db, item, user_id)
    except Exception:
        logger.exception("本地相似推荐计算失败（详情降级为空推荐）")
        result["similar"] = []
    return result


@router.get("/media/api/items/{item_id}")
async def media_item_detail(request: Request, item_id: int) -> Any:
    runtime = _runtime(request)
    payload = await asyncio.to_thread(
        _item_detail_payload, request, runtime, runtime.db,
        _default_user_id(runtime), item_id)
    if payload is None:
        return _error(404, "item_not_found", "条目不存在")
    return payload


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
        path = await asyncio.to_thread(
            runtime.image_variant, Path(path), int(width_raw))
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


def _ffmpeg_path() -> str | None:
    """ffmpeg 可执行路径（抽取内嵌字幕用）；缺失返回 None 回 501。"""
    return shutil.which("ffmpeg")


_CLOUD_PATH_MARKERS = ("光鸭云盘", "115open", "cloudnas", "guangya")


def _embedded_subtitle_source(
        member: dict) -> tuple[Path | None, JSONResponse | None]:
    """内嵌字幕抽取的本地源判定：仅本地非 strm 文件。

    STRM/云盘/远程源回 409（如实提示不代理媒体字节）；本地路径
    指向的文件不存在回 404。path 为本地文件时优先用 path，
    否则 source_path 为本地文件时用 source_path（云盘挂载标记
    路径即便可读也按云盘处理，不经挂载代理读取）。
    """
    path = str(member.get("path") or "")
    source = str(member.get("source_path") or "")
    remote_message = "内嵌字幕抽取仅支持本地文件，云盘直连不代理媒体字节"

    def _is_cloud_text(text: str) -> bool:
        lowered = text.lower()
        return any(marker in lowered for marker in _CLOUD_PATH_MARKERS)

    if path.lower().endswith(".strm") or source.lower().endswith(".strm"):
        return None, _error(
            409, "embedded_subtitle_local_only", remote_message)
    if path and not path.lower().startswith(("http://", "https://")) \
            and not _is_cloud_text(path) and Path(path).is_file():
        return Path(path), None
    if source and not source.lower().startswith(("http://", "https://")) \
            and not _is_cloud_text(source) and Path(source).is_file():
        return Path(source), None
    if (path.lower().startswith(("http://", "https://"))
            or source.lower().startswith(("http://", "https://"))
            or str(member.get("cloud_file_id") or "")
            or _is_cloud_text(path) or _is_cloud_text(source)):
        return None, _error(
            409, "embedded_subtitle_local_only", remote_message)
    return None, _error(
        404, "media_file_not_found", "本地媒体文件不存在")


async def _extract_embedded_subtitle(
        ffmpeg: str, media_file: Path, stream_index: int
) -> tuple[bytes | None, JSONResponse | None]:
    """ffmpeg 抽取单条内嵌文本字幕为 WebVTT 字节。

    -map 0:{index} 只映射已校验的字幕轨；60 秒超时、输出上限
    8MB（超限杀进程回 413）。ffmpeg 失败：流不存在回 404，
    其余回 502 并带 ffmpeg 首行错误（截断）。
    """
    proc = await asyncio.create_subprocess_exec(
        ffmpeg, "-v", "error", "-nostdin",
        "-i", str(media_file),
        "-map", f"0:{int(stream_index)}",
        "-f", "webvtt", "-",
        stdout=asyncio.subprocess.PIPE,
        stderr=asyncio.subprocess.PIPE)

    async def _read_stdout() -> bytes:
        chunks: list[bytes] = []
        total = 0
        assert proc.stdout is not None
        while True:
            chunk = await proc.stdout.read(65536)
            if not chunk:
                break
            total += len(chunk)
            if total > _EMBEDDED_SUBTITLE_MAX_BYTES:
                proc.kill()
                raise ValueError("subtitle_too_large")
            chunks.append(chunk)
        return b"".join(chunks)

    async def _read_stderr() -> bytes:
        assert proc.stderr is not None
        data = await proc.stderr.read()
        return data[:65536]

    try:
        stdout, stderr = await asyncio.wait_for(
            asyncio.gather(_read_stdout(), _read_stderr()),
            timeout=_EMBEDDED_SUBTITLE_TIMEOUT_SEC)
        await asyncio.wait_for(proc.wait(), timeout=5)
    except ValueError:
        await proc.wait()
        return None, _error(
            413, "subtitle_too_large", "内嵌字幕抽取结果超过 8MB 上限")
    except TimeoutError:
        proc.kill()
        await proc.wait()
        return None, _error(
            504, "subtitle_extract_timeout",
            "内嵌字幕抽取超时（60 秒），请改用播放器")
    if proc.returncode != 0 or not stdout:
        detail = stderr.decode("utf-8", errors="ignore").strip()
        if "matches no streams" in detail or "Stream map" in detail:
            return None, _error(
                404, "subtitle_not_found", "内嵌字幕轨不存在")
        first_line = detail.splitlines()[0][:200] if detail else ""
        return None, _error(
            502, "subtitle_extract_failed",
            f"内嵌字幕抽取失败{('：' + first_line) if first_line else ''}")
    return stdout, None


@router.get(
    "/media/api/items/{item_id}/embedded-subtitles/{stream_index}")
async def media_item_embedded_subtitle(
        request: Request, item_id: int, stream_index: int) -> Any:
    """内嵌文本字幕抽取为 WebVTT（仅本地非 strm 文件）。

    media_source_id 选多版本成员（不传用主版本）。有真实流
    数据时校验 stream_index 确为该成员的内嵌字幕轨（防任意
    -map）；图形/非文本字幕 415，STRM/云盘/远程源 409，
    ffmpeg 缺失 501。抽取结果按
    data_dir/embedded-subtitles/{member_id}-{index}-{mtime}.vtt
    原子写缓存，命中直接回缓存文件。
    """
    runtime = _runtime(request)
    db = runtime.db
    group = db.ms_version_group(item_id)
    if not group:
        return _error(404, "item_not_found", "条目不存在")
    member = group[0]
    source_raw = request.query_params.get("media_source_id") or ""
    if source_raw:
        if not str(source_raw).isdigit():
            return _error(
                400, "invalid_media_source_id", "media_source_id 无效")
        selected = next(
            (m for m in group if int(m["id"]) == int(source_raw)), None)
        if selected is None:
            return _error(404, "item_not_found", "媒体源不存在")
        member = selected
    if stream_index < 0:
        return _error(404, "subtitle_not_found", "内嵌字幕轨不存在")
    # 有真实流数据时先校验轨道（存在性/内嵌/文本性），防任意 map
    try:
        media_info = db.ms_get_media_streams(int(member["id"]))
    except Exception:
        media_info = None
    streams = [
        s for s in ((media_info or {}).get("streams") or [])
        if isinstance(s, dict)]
    if streams:
        stream = next(
            (s for position, s in enumerate(streams)
             if _stream_index(s, position) == stream_index), None)
        if stream is None or str(stream.get("Type") or "") != "Subtitle" \
                or stream.get("IsExternal"):
            return _error(
                404, "subtitle_not_found", "内嵌字幕轨不存在")
        codec = str(stream.get("Codec") or "").strip().lower()
        if codec not in _TEXT_SUBTITLE_CODECS:
            if codec in _GRAPHIC_SUBTITLE_CODECS:
                return _error(
                    415, "graphic_subtitle",
                    f"图形字幕（{codec}）无法抽取为文本字幕，"
                    "请改用 SenPlayer、Infuse 等播放器")
            return _error(
                415, "unsupported_subtitle_codec",
                f"字幕编码 {codec or '未知'} 不支持抽取为文本字幕，"
                "请改用 SenPlayer、Infuse 等播放器")
    media_file, source_error = _embedded_subtitle_source(member)
    if source_error is not None:
        return source_error
    assert media_file is not None
    try:
        mtime = int(media_file.stat().st_mtime)
    except OSError:
        return _error(404, "media_file_not_found", "本地媒体文件不存在")
    cache_dir = Path(runtime.data_dir) / "embedded-subtitles"
    cache_file = cache_dir / (
        f"{int(member['id'])}-{int(stream_index)}-{mtime}.vtt")
    headers = {"Cache-Control": "private, max-age=3600"}
    if cache_file.is_file() and cache_file.stat().st_size > 0:
        return FileResponse(
            cache_file, media_type="text/vtt; charset=utf-8",
            headers={**headers, "X-Subtitle-Cache": "HIT"})
    ffmpeg = _ffmpeg_path()
    if not ffmpeg:
        return _error(
            501, "ffmpeg_not_available",
            "服务器未安装 ffmpeg，无法抽取内嵌字幕，"
            "请改用 SenPlayer、Infuse 等播放器")
    content, extract_error = await _extract_embedded_subtitle(
        ffmpeg, media_file, stream_index)
    if extract_error is not None:
        return extract_error
    assert content is not None
    # 原子写缓存：同目录临时文件 + os.replace，失败不影响本次响应
    try:
        cache_dir.mkdir(parents=True, exist_ok=True)
        tmp_file = cache_dir / (
            f".{cache_file.name}.{os.getpid()}.tmp")
        tmp_file.write_bytes(content)
        os.replace(tmp_file, cache_file)
    except OSError:
        logger.exception("内嵌字幕缓存写入失败（直接回抽取结果）")
        return Response(
            content=content, media_type="text/vtt; charset=utf-8",
            headers={**headers, "X-Subtitle-Cache": "MISS"})
    return FileResponse(
        cache_file, media_type="text/vtt; charset=utf-8",
        headers={**headers, "X-Subtitle-Cache": "MISS"})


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
