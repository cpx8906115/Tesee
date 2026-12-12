"""MP 页面层：/mp/discover 发现、/mp/subtitles 字幕、/mp/downloads 下载、
/mp/library-scan 缺集扫描、/mp/assistant 助手、/mp/settings MP 设置。

复用主应用登录守卫与模板环境；客户端可经 app.state.mp_* 注入（测试 mock）：
mp_emby / mp_tmdb / mp_douban / mp_qb / mp_subtitle_provider / mp_ai_chat /
mp_poll_trigger。凭据只经 SettingsStore 加密存取，页面不回显明文。
"""

from __future__ import annotations

import asyncio
import logging
from typing import Any
from urllib.parse import urlencode

from fastapi import APIRouter, File, Form, Request, UploadFile
from fastapi.responses import JSONResponse, PlainTextResponse, RedirectResponse

from . import assistant as assistant_mod
from . import models
from .common import (
    is_set, sget, sget_bool, sget_int, sget_secret, sset, sset_secret, tg_notify, to_int, truthy,
)
from .discover import (
    BOARD_LABELS, BOARDS, DOUBAN_BOARDS, DoubanClient,
    TMDBDiscoverClient, boards_for, discover_cache_view, discover_refreshing,
    enrich_cached_items, normalize_discover_params,
    resolve_douban_item, schedule_discover_refresh,
)
from .downloads import ConfirmationRequired, NotTeseeTask, cleanup_completed, guarded_write, run_archive_monitor
from .emby import EmbyClient, EmbyError
from .library_scan import first_missing_season, report_to_csv, scan_library
from .qbittorrent import STATE_GROUPS, QBittorrentClient, torrent_group
from .subs_service import create_subscription
from .subtitles import fill_subtitle_for_item, make_provider, run_auto_fill, scan_missing_subtitles
from ..web_util import redirect_to as _redirect, render_page as _render

logger = logging.getLogger("mymedia.mp.web")

router = APIRouter(prefix="/mp")


# ---------------------------------------------------------------------------
# 通用辅助
# ---------------------------------------------------------------------------


def _db(request: Request) -> Any:
    return request.app.state.db


def _settings(request: Request) -> Any:
    return request.app.state.settings


def _emby(request: Request) -> Any:
    injected = getattr(request.app.state, "mp_emby", None)
    return injected if injected is not None else EmbyClient.from_settings(_settings(request))


def _tmdb(request: Request) -> Any:
    injected = getattr(request.app.state, "mp_tmdb", None)
    return injected if injected is not None else TMDBDiscoverClient.from_settings(_settings(request))


def _douban(request: Request) -> Any:
    injected = getattr(request.app.state, "mp_douban", None)
    return injected if injected is not None else DoubanClient()


def _qb(request: Request) -> Any:
    injected = getattr(request.app.state, "mp_qb", None)
    return injected if injected is not None else QBittorrentClient.from_settings(_settings(request))


def _provider(request: Request) -> Any:
    injected = getattr(request.app.state, "mp_subtitle_provider", None)
    return injected if injected is not None else make_provider(_settings(request))


def _assistant_ctx(request: Request) -> assistant_mod.AssistantContext:
    poll_trigger = getattr(request.app.state, "mp_poll_trigger", None)
    if poll_trigger is None:
        runtime = getattr(request.app.state, "tesee", None)
        if runtime is not None and callable(getattr(runtime, "run_job_now", None)):
            async def _poll() -> Any:
                return await asyncio.to_thread(runtime.run_job_now, "tesee_subs")

            poll_trigger = _poll
    return assistant_mod.AssistantContext(
        db=_db(request),
        settings=_settings(request),
        emby=_emby(request),
        tmdb=_tmdb(request),
        subtitle_provider=_provider(request),
        poll_trigger=poll_trigger,
        ai_chat=getattr(request.app.state, "mp_ai_chat", None),
    )


# ---------------------------------------------------------------------------
# 发现（榜单）
# ---------------------------------------------------------------------------

def _discover_params(request: Request) -> tuple[str, str, str]:
    return normalize_discover_params(
        request.query_params.get("media_type") or "movie",
        request.query_params.get("board") or "trending_week",
        request.query_params.get("source") or "tmdb",
    )


@router.get("/discover")
async def discover_page(request: Request):
    media_type, board, requested_source = _discover_params(request)
    requested_board = board
    settings = _settings(request)
    source = requested_source
    notice = ""
    error = ""
    tmdb_client = _tmdb(request)
    tmdb_set = (
        is_set(settings, "tmdb_api_key")
        or bool(getattr(tmdb_client, "api_key", ""))
        or getattr(request.app.state, "mp_tmdb", None) is not None
    )
    douban_enabled = sget_bool(settings, "mp_discover_douban_enabled", True)
    if source == "douban" and not douban_enabled:
        notice = "豆瓣榜单已在 MP 设置中禁用，已显示 TMDB 榜单"
        source = "tmdb"
        _, board, _ = normalize_discover_params(media_type, board, source)

    cache = discover_cache_view(_db(request), source, media_type, board)
    requested_cache = cache
    fallback_cache = None
    if source == "douban" and not cache["items"]:
        fallback_cache = discover_cache_view(_db(request), "tmdb", media_type, board)
        if fallback_cache["items"]:
            detail = cache.get("error") or "豆瓣榜单暂不可用"
            cache = fallback_cache
            source = "tmdb"
            board = str(cache.get("board") or board)
            notice = f"豆瓣榜单暂时不可用，已降级仅显示 TMDB（{str(detail)[:120]}）"

    # 页面只读缓存；过期或缺失时后台刷新，避免慢网络阻塞首屏。
    should_refresh = (
        (not requested_cache["fresh"] and requested_cache["retry_due"])
        or (not cache["fresh"] and cache["retry_due"])
    )
    if source == "tmdb" and not tmdb_set:
        should_refresh = False
        error = "TMDB API Key 尚未配置，榜单暂时不可用"
    if source == "douban" and not cache["items"] and fallback_cache is not None:
        should_refresh = should_refresh or (
            not fallback_cache["fresh"] and fallback_cache["retry_due"]
        )
    refreshing = discover_refreshing(request)
    if should_refresh:
        # 只刷当前榜（含豆瓣降级时的 TMDB 榜），不连带全部榜单
        targets = [(requested_source, media_type, requested_board)]
        if requested_source == "douban":
            # 豆瓣失败时靠 TMDB 降级展示，TMDB 对应榜一并刷新
            _, tmdb_board, _ = normalize_discover_params(
                media_type, requested_board, "tmdb")
            targets.append(("tmdb", media_type, tmdb_board))
        elif source != requested_source:
            targets.append((source, media_type, board))
        refreshing = schedule_discover_refresh(
            request, targets=targets) or refreshing

    items = await enrich_cached_items(
        _db(request), list(cache.get("items") or []), emby=_emby(request)
    )
    loading = bool(refreshing or (not items and cache["status"] == "empty"))
    if not items and not error:
        if cache["status"] == "error":
            label = "豆瓣" if requested_source == "douban" else "TMDB"
            error = f"{label}榜单暂时不可用"
            if cache.get("error"):
                error += f"：{str(cache['error'])[:160]}"
        elif loading:
            notice = notice or "榜单正在后台加载，页面会自动刷新"
    elif cache["stale"]:
        stale_note = "正在显示缓存榜单，后台刷新中" if refreshing else "正在显示缓存榜单"
        notice = f"{notice}；{stale_note}" if notice else stale_note

    return _render(
        request, "mp_discover.html",
        items=items, media_type=media_type, board=board, source=source,
        requested_source=requested_source,
        boards=BOARDS, board_labels=BOARD_LABELS, notice=notice, error=error,
        tmdb_boards=boards_for("tmdb", media_type), douban_boards=DOUBAN_BOARDS,
        douban_enabled=douban_enabled,
        tmdb_set=tmdb_set,
        discover_cache=cache,
        discover_loading=loading,
        discover_refreshing=refreshing,
    )


@router.get("/discover/status")
async def discover_status(request: Request):
    media_type, board, requested_source = _discover_params(request)
    settings = _settings(request)
    source = requested_source
    if source == "douban" and not sget_bool(settings, "mp_discover_douban_enabled", True):
        source = "tmdb"
    cache = discover_cache_view(_db(request), source, media_type, board)
    if source == "douban" and not cache["items"]:
        fallback = discover_cache_view(_db(request), "tmdb", media_type, board)
        if fallback["items"]:
            cache = fallback
            source = "tmdb"
    refreshing = discover_refreshing(request)
    ready = bool(cache["items"] or cache["status"] == "error")
    return JSONResponse({
        "ok": True,
        "source": source,
        "requested_source": requested_source,
        "media_type": media_type,
        "board": board,
        "status": cache["status"],
        "error": cache["error"],
        "item_count": len(cache["items"]),
        "fetched_at": cache["fetched_at"],
        "attempted_at": cache["attempted_at"],
        "fresh": cache["fresh"],
        "stale": cache["stale"],
        "refreshing": refreshing,
        "ready": ready,
    })


@router.post("/discover/refresh")
async def discover_refresh(request: Request):
    media_type, board, source = _discover_params(request)
    schedule_discover_refresh(request, force=True)
    path = f"/mp/discover?media_type={media_type}&board={board}&source={source}"
    return _redirect(path, msg="已开始后台刷新榜单")


@router.post("/discover/subscribe")
async def discover_subscribe(
    request: Request,
    title: str = Form(""),
    media_type: str = Form("movie"),
    tmdb_id: str = Form(""),
    year: str = Form(""),
    poster_path: str = Form(""),
    source: str = Form("tmdb"),
):
    title = (title or "").strip()
    media_type = media_type if media_type in ("movie", "tv") else "movie"
    if not title:
        return _redirect("/mp/discover", err="标题不能为空")
    resolved_poster = (poster_path or "").strip()
    resolved_year = (year or "").strip()
    if not str(tmdb_id or "").strip():
        resolved = await resolve_douban_item(_tmdb(request), title, media_type)
        if resolved is not None:
            tmdb_id = resolved.tmdb_id
            resolved_poster = resolved.poster_path or resolved_poster
            resolved_year = resolved.year or resolved_year
            title = resolved.title or title
    try:
        sub_id, created = create_subscription(
            _db(request), title=title, media_type=media_type,
            tmdb_id=str(tmdb_id or ""), year=resolved_year,
            poster_path=resolved_poster,
        )
    except Exception as exc:
        return _redirect("/mp/discover", err=f"建订阅失败：{str(exc)[:200]}")
    msg = f"订阅「{title}」已添加" if created else f"订阅「{title}」已存在"
    return _redirect(f"/tesee/subs/{sub_id}", msg=msg)


# ---------------------------------------------------------------------------
# 字幕补全
# ---------------------------------------------------------------------------

@router.get("/subtitles")
async def subtitles_page(request: Request):
    settings = _settings(request)
    missing = models.list_subtitle_missing(_db(request))
    records = models.list_subtitle_records(_db(request), limit=50)
    return _render(
        request, "mp_subtitles.html",
        missing=missing, records=records,
        subtitle_provider=sget(settings, "subtitle_provider", "opensubtitles"),
        opensubtitles_set=is_set(settings, "opensubtitles_api_key"),
        auto_enabled=sget_bool(settings, "subtitle_auto_enabled", False),
        daily_max=sget_int(settings, "subtitle_daily_max", 20),
        filled_today=models.count_subtitle_filled_today(_db(request)),
    )


@router.post("/subtitles/scan")
async def subtitles_scan(request: Request):
    try:
        summary = await scan_missing_subtitles(_db(request), _emby(request), _settings(request))
    except Exception as exc:
        return _redirect("/mp/subtitles", err=f"字幕扫描失败：{str(exc)[:200]}")
    return _redirect(
        "/mp/subtitles",
        msg=f"扫描完成：共 {summary['scanned']} 条，缺字幕 {summary['missing']} 条",
    )


@router.post("/subtitles/fill")
async def subtitles_fill(request: Request, item_id: str = Form("")):
    row = models.get_subtitle_missing(_db(request), item_id)
    if row is None:
        return _redirect("/mp/subtitles", err="该条目不在缺字幕清单中，请先扫描")
    item = {
        "Id": row["item_id"], "Name": row["title"], "SeriesName": row["series_title"],
        "season": row["season"], "episode": row["episode"],
        "tmdb_id": row["tmdb_id"], "media_path": row["media_path"],
    }
    result = await fill_subtitle_for_item(
        _db(request), _settings(request), _provider(request), item, emby=_emby(request)
    )
    if result.get("ok"):
        return _redirect("/mp/subtitles", msg=f"《{row['title']}》字幕已补全（{result['language']}）")
    return _redirect("/mp/subtitles", err=f"补全失败：{result.get('error', '')[:200]}")


@router.post("/subtitles/fill-all")
async def subtitles_fill_all(request: Request):
    summary = await run_auto_fill(
        _db(request), _settings(request), _provider(request), _emby(request), limit=20
    )
    if summary.get("skipped"):
        return _redirect("/mp/subtitles", err=f"未运行：{summary.get('reason')}")
    return _redirect(
        "/mp/subtitles",
        msg=f"补全完成：尝试 {summary['attempted']} 条，成功 {summary['filled']} 条，失败 {summary['failed']} 条",
    )


# ---------------------------------------------------------------------------
# 下载
# ---------------------------------------------------------------------------

@router.get("/downloads")
async def downloads_page(request: Request):
    settings = _settings(request)
    torrents: list[dict] = []
    error = ""
    try:
        torrents = await _qb(request).list_torrents()
    except Exception as exc:
        error = f"qBittorrent 连接失败：{str(exc)[:200]}（请在设置中心下载器分组检查地址与账号）"
    logs = {row["hash"]: row for row in models.list_download_archive_logs(_db(request))}
    for torrent in torrents:
        log = logs.get(torrent["hash"])
        _archive_labels = {"archived": "已归档", "partial": "部分归档",
                           "dry_run": "预演", "failed": "归档失败",
                           "error": "归档失败", "pending": "待归档",
                           "skipped": "已跳过"}
        _raw_archive = str((log or {}).get("status", "") or "")
        torrent["archive_status"] = _archive_labels.get(_raw_archive, _raw_archive)
        torrent["archive_detail"] = (log or {}).get("detail", "")
        torrent["group"] = torrent_group(torrent)
    group_counts = [
        {"key": key, "label": label,
         "count": sum(1 for t in torrents if t["group"] == key)}
        for key, label, _states in STATE_GROUPS
    ]
    cleanup_count = sum(
        1 for t in torrents
        if t.get("is_tesee") and t["group"] == "completed"
        and float(t.get("progress") or 0) >= 1.0
    )
    return _render(
        request, "mp_downloads.html",
        torrents=torrents, error=error,
        group_counts=group_counts, cleanup_count=cleanup_count,
        qb_url=sget(settings, "qb_url", ""),
        qb_username=sget(settings, "qb_username", ""),
        qb_password_set=is_set(settings, "qb_password"),
        archive_enabled=sget_bool(settings, "qb_archive_enabled", False),
        download_dir=sget(settings, "qb_download_dir", ""),
    )


@router.post("/downloads/add")
async def downloads_add(
    request: Request,
    magnet: str = Form(""),
    torrent_file: UploadFile | None = File(None),
):
    settings = _settings(request)
    savepath = sget(settings, "qb_download_dir", "")
    try:
        if torrent_file is not None and torrent_file.filename:
            content = await torrent_file.read()
            await _qb(request).add_torrent_file(
                content, torrent_file.filename, category="tesee", savepath=savepath
            )
            return _redirect("/mp/downloads", msg="种子已添加（分类 tesee）")
        magnet = (magnet or "").strip()
        if not magnet:
            return _redirect("/mp/downloads", err="请填写磁力链接或上传种子文件")
        await _qb(request).add_magnet(magnet, category="tesee", savepath=savepath)
    except Exception as exc:
        return _redirect("/mp/downloads", err=f"添加失败：{str(exc)[:200]}")
    return _redirect("/mp/downloads", msg="磁力已添加（分类 tesee）")


@router.post("/downloads/{torrent_hash}/{action}")
async def downloads_action(
    request: Request, torrent_hash: str, action: str,
    confirm: str = Form(""), delete_files: str = Form(""),
):
    if action not in ("pause", "resume", "delete"):
        return _redirect("/mp/downloads", err="未知操作")
    action_labels = {"pause": "暂停", "resume": "继续", "delete": "删除"}
    try:
        torrent = await guarded_write(
            _qb(request), torrent_hash, action,
            confirm=truthy(confirm), delete_files=truthy(delete_files),
        )
    except ConfirmationRequired:
        current = await _qb(request).get_torrent(torrent_hash)
        return _render(
            request, "mp_download_confirm.html",
            torrent=current, action=action, action_label=action_labels[action],
        )
    except NotTeseeTask as exc:
        return _redirect("/mp/downloads", err=str(exc))
    except Exception as exc:
        return _redirect("/mp/downloads", err=f"操作失败：{str(exc)[:200]}")
    return _redirect("/mp/downloads", msg=f"任务「{torrent.get('name', '')}」已{action_labels[action]}")


@router.post("/downloads/cleanup-completed")
async def downloads_cleanup_completed(request: Request):
    try:
        removed = await cleanup_completed(_qb(request))
    except Exception as exc:
        return _redirect("/mp/downloads", err=f"清理失败：{str(exc)[:200]}")
    if not removed:
        return _redirect("/mp/downloads", msg="没有可清理的已完成任务")
    return _redirect(
        "/mp/downloads",
        msg=f"已清理 {removed} 个已完成任务（只移除任务记录，未删文件）",
    )


@router.post("/downloads/monitor")
async def downloads_monitor(request: Request):
    try:
        summary = await run_archive_monitor(_db(request), _settings(request), _qb(request))
    except Exception as exc:
        return _redirect("/mp/downloads", err=f"归档监控失败：{str(exc)[:200]}")
    if summary.get("skipped"):
        return _redirect("/mp/downloads", err="下载完成自动归档未开启（设置中心下载器分组可开启）")
    return _redirect(
        "/mp/downloads",
        msg=f"归档监控完成：检查 {summary['checked']} 个任务，归档 {summary['archived']}，失败 {summary['failed']}",
    )


# ---------------------------------------------------------------------------
# 全库缺集扫描
# ---------------------------------------------------------------------------

@router.get("/library-scan")
async def library_scan_page(request: Request):
    latest = models.latest_library_scan(_db(request))
    report = (latest or {}).get("report") or {}
    only_missing = request.query_params.get("all") != "1"
    series = report.get("series") or []
    if only_missing:
        series = [s for s in series if s.get("missing_total")]
    return _render(
        request, "mp_library_scan.html",
        latest=latest, report=report, series=series, only_missing=only_missing,
    )


@router.post("/library-scan/run")
async def library_scan_run(request: Request):
    try:
        report = await scan_library(_db(request), _emby(request), tmdb=_tmdb(request))
    except Exception as exc:
        return _redirect("/mp/library-scan", err=f"缺集扫描失败：{str(exc)[:200]}")
    await tg_notify(
        _settings(request), "library_scan",
        f"📺 全库缺集扫描完成：{report['series_count']} 部剧，"
        f"{report['missing_series_count']} 部缺集，共缺 {report['missing_episodes_count']} 集",
    )
    return _redirect(
        "/mp/library-scan",
        msg=f"扫描完成：{report['series_count']} 部剧，{report['missing_series_count']} 部缺集，"
            f"共缺 {report['missing_episodes_count']} 集",
    )


@router.get("/library-scan/export.csv")
async def library_scan_export(request: Request):
    latest = models.latest_library_scan(_db(request))
    report = (latest or {}).get("report") or {}
    return PlainTextResponse(
        report_to_csv(report),
        media_type="text/csv; charset=utf-8",
        headers={"Content-Disposition": "attachment; filename=missing-episodes.csv"},
    )


@router.post("/library-scan/subscribe")
async def library_scan_subscribe(request: Request, emby_item_id: str = Form("")):
    latest = models.latest_library_scan(_db(request))
    report = (latest or {}).get("report") or {}
    series = next(
        (s for s in report.get("series") or [] if s.get("emby_item_id") == emby_item_id), None
    )
    if series is None:
        return _redirect("/mp/library-scan", err="未找到该剧的扫描结果，请重新扫描")
    season_row = first_missing_season(series) or {}
    try:
        sub_id, created = create_subscription(
            _db(request),
            title=str(series.get("title") or ""),
            media_type="tv",
            tmdb_id=str(series.get("tmdb_id") or ""),
            year=str(series.get("year") or ""),
            owned_eps=season_row.get("owned") or [],
            missing_eps=season_row.get("missing") or [],
            total_eps=int(season_row.get("expected") or 0),
            season=int(season_row.get("season") or 1),
            emby_item_id=str(series.get("emby_item_id") or ""),
        )
    except Exception as exc:
        return _redirect("/mp/library-scan", err=f"建订阅失败：{str(exc)[:200]}")
    msg = f"订阅「{series.get('title')}」已添加（已带入已入库集数）" if created else "订阅已存在"
    return _redirect(f"/tesee/subs/{sub_id}", msg=msg)


# ---------------------------------------------------------------------------
# AI 助手
# ---------------------------------------------------------------------------

@router.get("/assistant")
async def assistant_page(request: Request):
    history = [
        h for h in models.list_chat_history(_db(request), limit=100)
        if h["role"] in ("user", "assistant")
    ]
    pending = models.list_pending_actions(_db(request), status="pending")
    settings = _settings(request)
    return _render(
        request, "mp_assistant.html",
        history=history, pending=pending,
        ai_configured=bool(sget_secret(settings, "ai_api_key") and sget(settings, "ai_model", "")),
        ai_model=sget(settings, "ai_model", ""),
    )


@router.post("/assistant/chat")
async def assistant_chat(request: Request, message: str = Form("")):
    message = (message or "").strip()
    if not message:
        return _redirect("/mp/assistant", err="请输入消息")
    try:
        await assistant_mod.chat(_assistant_ctx(request), message)
    except Exception as exc:
        return _redirect("/mp/assistant", err=f"助手处理失败：{str(exc)[:200]}")
    return _redirect("/mp/assistant")


@router.post("/assistant/actions/{action_id:int}/confirm")
async def assistant_action_confirm(request: Request, action_id: int):
    result = await assistant_mod.confirm_action(_assistant_ctx(request), action_id)
    if result.get("ok"):
        return _redirect("/mp/assistant", msg=f"已执行：{result.get('message', '')[:200]}")
    return _redirect("/mp/assistant", err=f"执行失败：{result.get('message', '')[:200]}")


@router.post("/assistant/actions/{action_id:int}/reject")
async def assistant_action_reject(request: Request, action_id: int):
    result = assistant_mod.reject_action(_assistant_ctx(request), action_id)
    if result.get("ok"):
        return _redirect("/mp/assistant", msg="已取消该操作")
    return _redirect("/mp/assistant", err=str(result.get("message") or "取消失败"))


# ---------------------------------------------------------------------------
# MP 设置
# ---------------------------------------------------------------------------

@router.get("/settings")
async def mp_settings_page(request: Request):
    """旧 MP 设置页：已统一归置到设置中心媒体分组，303 跳转。"""
    from urllib.parse import urlencode

    qs: dict[str, str] = {}
    for key in ("msg", "err"):
        value = request.query_params.get(key, "")
        if value:
            qs[key] = value
    url = "/settings" + (("?" + urlencode(qs)) if qs else "") + "#media"
    return RedirectResponse(url, status_code=303)


@router.post("/settings")
async def mp_settings_submit(request: Request):
    form = await request.form()
    settings = _settings(request)

    def _form(key: str) -> str:
        return str(form.get(key) or "").strip()

    def _flag(key: str) -> str:
        return "1" if truthy(form.get(key)) else "0"

    if _form("opensubtitles_api_key"):
        sset_secret(settings, "opensubtitles_api_key", _form("opensubtitles_api_key"))
    sset(settings, "opensubtitles_username", _form("opensubtitles_username"))
    if _form("opensubtitles_password"):
        sset_secret(settings, "opensubtitles_password", _form("opensubtitles_password"))
    provider = _form("subtitle_provider").lower()
    sset(settings, "subtitle_provider", provider if provider in ("opensubtitles", "shooter") else "opensubtitles")
    sset(settings, "subtitle_auto_enabled", _flag("subtitle_auto_enabled"))
    daily_max = to_int(_form("subtitle_daily_max"), 20)
    sset(settings, "subtitle_daily_max", str(max(0, daily_max or 0)))
    sset(settings, "subtitle_languages", _form("subtitle_languages") or "zh-CN,zh-TW,en")
    sset(settings, "subtitle_interval_sec", _form("subtitle_interval_sec") or "3")
    auto_hour = to_int(_form("subtitle_auto_hour"), 3)
    sset(settings, "subtitle_auto_hour", str(min(23, max(0, auto_hour or 0))))

    sset(settings, "qb_url", _form("qb_url"))
    sset(settings, "qb_username", _form("qb_username"))
    if _form("qb_password"):
        sset_secret(settings, "qb_password", _form("qb_password"))
    sset(settings, "qb_download_dir", _form("qb_download_dir"))
    sset(settings, "qb_archive_enabled", _flag("qb_archive_enabled"))
    sset(settings, "qb_archive_task_id", str(to_int(_form("qb_archive_task_id"), 0) or 0))
    poll = to_int(_form("qb_poll_interval_sec"), 60)
    sset(settings, "qb_poll_interval_sec", str(max(30, poll or 60)))

    sset(settings, "mp_discover_douban_enabled", _flag("mp_discover_douban_enabled"))
    sset(settings, "tg_notify_subtitle", _flag("tg_notify_subtitle"))
    sset(settings, "tg_notify_download", _flag("tg_notify_download"))
    sset(settings, "tg_notify_library_scan", _flag("tg_notify_library_scan"))
    return RedirectResponse(
        "/settings?" + urlencode({"msg": "MP 设置已保存"}) + "#media", status_code=303)


@router.post("/settings/test-qb")
async def mp_settings_test_qb(request: Request):
    try:
        version = await _qb(request).version()
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:200]}, status_code=503)
    return JSONResponse({"ok": True, "message": f"qBittorrent 连接成功（{version}）"})


@router.post("/settings/test-emby")
async def mp_settings_test_emby(request: Request):
    try:
        info = await _emby(request).ping()
    except EmbyError as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:200]}, status_code=503)
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:200]}, status_code=503)
    return JSONResponse(
        {"ok": True, "message": f"Emby 连接成功（{info.get('ServerName') or 'Emby'} {info.get('Version') or ''}）"}
    )
