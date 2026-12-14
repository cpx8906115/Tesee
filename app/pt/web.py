"""PT 页面层：/pt/search 站点搜索、/pt/subs PT 订阅、/pt/settings 站点设置。

站点 Cookie 经 SettingsStore secret 机制加密存储（键 pt_site_cookie_{id}），
页面只显示「已设置/未设置」，不回显明文。客户端可经 app.state 注入（测试）：
pt_site_clients（{site_id: client} 工厂或 dict）/ mp_qb（qB）/ pt_tmdb。
"""

from __future__ import annotations

import asyncio
import json
import logging
from typing import Any

from fastapi import APIRouter, Form, Request
from fastapi.responses import RedirectResponse, StreamingResponse

from ..config import format_pt_checkin_hhmm, parse_hhmm
from ..mp.common import sget, sget_bool, sget_int, sset, truthy
from ..mp.qbittorrent import QBittorrentClient
from . import models
from .engine import (PtCheckinEngine, PtSubsEngine,
                     iter_completed_site_searches, push_manual_download,
                     sort_search_results)
from .nexus import NexusPHPClient, PTError, normalize_base_url
from ..settings_util import format_size
from ..web_util import redirect_to as _redirect, render_page as _render

logger = logging.getLogger("mymedia.pt.web")

router = APIRouter()


def _db(request: Request) -> Any:
    return request.app.state.db


def _settings(request: Request) -> Any:
    return request.app.state.settings


def _redirect_settings(msg: str | None = None, err: str | None = None) -> RedirectResponse:
    """PT 站点管理操作后回 PT「站点设置」页（原设置中心 PT 小节已迁出）。"""
    return _redirect("/pt/settings", msg=msg, err=err)


def _qb(request: Request) -> Any:
    injected = getattr(request.app.state, "mp_qb", None)
    return injected if injected is not None else QBittorrentClient.from_settings(_settings(request))


def _site_client(request: Request, site: dict) -> Any:
    injected = getattr(request.app.state, "pt_site_clients", None)
    if callable(injected):
        return injected(site)
    if isinstance(injected, dict) and int(site["id"]) in injected:
        return injected[int(site["id"])]
    return NexusPHPClient(
        site.get("base_url") or "",
        models.get_site_cookie(_settings(request), int(site["id"])),
    )


def _engine(request: Request) -> PtSubsEngine:
    return PtSubsEngine(
        _db(request), _settings(request),
        qb=_qb(request),
        site_client_factory=lambda site: _site_client(request, site),
        tmdb_client=getattr(request.app.state, "pt_tmdb", None),
    )


def _checkin_engine(request: Request) -> PtCheckinEngine:
    return PtCheckinEngine(
        _db(request), _settings(request),
        site_client_factory=lambda site: _site_client(request, site),
        retry_delay_sec=1.0,
    )


def pt_settings_view(request: Request, settings: Any) -> dict:
    """PT 站点设置页视图数据（/pt/settings）。"""
    try:
        sites = models.list_sites(_db(request), settings)
    except Exception:
        logger.exception("PT 站点列表读取失败")
        sites = []
    try:
        checkins = models.checkin_status_map(
            _db(request), [int(s["id"]) for s in sites])
    except Exception:
        logger.exception("PT 签到状态读取失败")
        checkins = {}
    for site in sites:
        entry = checkins.get(int(site["id"])) or {}
        site["checkin_today"] = entry.get("today")
        site["checkin_latest"] = entry.get("latest")
    return {
        "pt_sites": sites,
        "pt_enabled": sget_bool(settings, "pt_enabled", True),
        "pt_poll_interval_sec": sget_int(settings, "pt_poll_interval_sec", 1800),
        "pt_min_seeders": sget_int(settings, "pt_min_seeders", 1),
        "pt_free_first": sget_bool(settings, "pt_free_first", True),
        "pt_max_per_run": sget_int(settings, "pt_max_per_run", 3),
        "pt_savepath_tv": sget(settings, "pt_savepath_tv", "/downloads/tv"),
        "pt_savepath_movie": sget(settings, "pt_savepath_movie", "/downloads/movies"),
        "pt_checkin_enabled": sget_bool(settings, "pt_checkin_enabled", True),
        "pt_checkin_time": format_pt_checkin_hhmm(settings),
    }


def _human_bytes(n: int) -> str:
    return format_size(n, style="plain1")


# ---------------------------------------------------------------------------
# PT 站点设置页（原设置中心 PT 小节）
# ---------------------------------------------------------------------------

@router.get("/pt/settings")
async def pt_settings_page(request: Request):
    return _render(request, "pt_settings.html",
                   **pt_settings_view(request, _settings(request)))


@router.post("/settings/pt/save")
async def pt_settings_save(request: Request):
    form = await request.form()
    settings = _settings(request)
    sset(settings, "pt_enabled", "1" if truthy(form.get("pt_enabled")) else "0")
    poll = sget_int(settings, "pt_poll_interval_sec", 1800)
    try:
        poll = int(str(form.get("pt_poll_interval_sec") or poll))
    except (TypeError, ValueError):
        pass
    sset(settings, "pt_poll_interval_sec", str(max(300, poll)))
    try:
        min_seeders = int(str(form.get("pt_min_seeders") or 1))
    except (TypeError, ValueError):
        min_seeders = 1
    sset(settings, "pt_min_seeders", str(max(0, min_seeders)))
    sset(settings, "pt_free_first", "1" if truthy(form.get("pt_free_first")) else "0")
    try:
        max_per_run = int(str(form.get("pt_max_per_run") or 3))
    except (TypeError, ValueError):
        max_per_run = 3
    sset(settings, "pt_max_per_run", str(min(20, max(1, max_per_run))))
    sset(settings, "pt_savepath_tv", str(form.get("pt_savepath_tv") or "").strip())
    sset(settings, "pt_savepath_movie", str(form.get("pt_savepath_movie") or "").strip())
    sset(settings, "pt_checkin_enabled", "1" if truthy(form.get("pt_checkin_enabled")) else "0")
    checkin_time = str(form.get("pt_checkin_time") or "").strip()
    if checkin_time:
        parsed = parse_hhmm(checkin_time)
        if parsed is None:
            return _redirect_settings(err="PT 签到时间格式应为 HH:MM（00:00–23:59）")
        checkin_time = f"{parsed[0]:02d}:{parsed[1]:02d}"
    else:
        # 留空保持当前有效值（明确时刻语义，不再随机）
        checkin_time = format_pt_checkin_hhmm(settings)
    sset(settings, "pt_checkin_time", checkin_time)
    return _redirect_settings(msg="PT 设置已保存")


@router.post("/settings/pt/sites/save")
async def pt_site_save(request: Request):
    form = await request.form()
    settings = _settings(request)

    def _f(key: str) -> str:
        return str(form.get(key) or "").strip()

    name = _f("name")
    base_url = normalize_base_url(_f("base_url"))
    if not name or not base_url:
        return _redirect_settings(err="站点名称与域名不能为空")
    try:
        site_id = int(_f("site_id") or 0)
    except ValueError:
        site_id = 0
    try:
        priority = int(_f("priority") or 100)
    except ValueError:
        priority = 100
    models.save_site(
        _db(request), settings,
        site_id=site_id, name=name, base_url=base_url,
        cookie=_f("cookie"), enabled=truthy(form.get("enabled")),
        priority=priority, category=_f("category") or "tesee",
        cat_movie=_f("cat_movie"), cat_tv=_f("cat_tv"),
    )
    return _redirect_settings(msg=f"站点「{name}」已保存" + ("（Cookie 已加密更新）" if _f("cookie") else ""))


@router.post("/settings/pt/sites/{site_id:int}/delete")
async def pt_site_delete(request: Request, site_id: int):
    site = models.get_site(_db(request), site_id)
    models.delete_site(_db(request), _settings(request), site_id)
    return _redirect_settings(msg=f"站点「{(site or {}).get('name', site_id)}」已删除")


@router.post("/settings/pt/sites/{site_id:int}/test")
async def pt_site_test(request: Request, site_id: int):
    site = models.get_site(_db(request), site_id, _settings(request))
    if site is None:
        return _redirect_settings(err="站点不存在")
    try:
        info = await _site_client(request, site).check_login()
    except PTError as exc:
        models.update_site_check(_db(request), site_id, ok=False, message=str(exc))
        return _redirect_settings(err=f"站点「{site['name']}」测试失败：{exc}")
    except Exception as exc:
        models.update_site_check(_db(request), site_id, ok=False, message=str(exc)[:200])
        return _redirect_settings(err=f"站点「{site['name']}」测试失败：{str(exc)[:200]}")
    stats = {
        "username": info.get("username", ""),
        "user_class": info.get("user_class", ""),
        "uploaded_bytes": info.get("uploaded_bytes", 0),
        "downloaded_bytes": info.get("downloaded_bytes", 0),
        "uploaded_text": _human_bytes(int(info.get("uploaded_bytes") or 0)),
        "downloaded_text": _human_bytes(int(info.get("downloaded_bytes") or 0)),
        "ratio": info.get("ratio", ""),
        "bonus": info.get("bonus", ""),
    }
    if info.get("logged_in"):
        who = info.get("username") or "已登录"
        models.update_site_check(
            _db(request), site_id, ok=True, message=f"登录正常（{who}）", stats=stats)
        return _redirect_settings(msg=f"站点「{site['name']}」登录正常（{who}）")
    models.update_site_check(
        _db(request), site_id, ok=False, message="未检测到登录态，请检查 Cookie", stats=stats)
    return _redirect_settings(err=f"站点「{site['name']}」未检测到登录态，请检查 Cookie")


@router.post("/settings/pt/sites/{site_id:int}/checkin")
async def pt_site_checkin(request: Request, site_id: int):
    site = models.get_site(_db(request), site_id, _settings(request))
    if site is None:
        return _redirect_settings(err="站点不存在")
    try:
        outcome = await _checkin_engine(request).checkin_site(site, force=True)
    except Exception as exc:
        return _redirect_settings(err=f"站点「{site['name']}」签到失败：{str(exc)[:200]}")
    status = str(outcome.get("status") or "failed")
    if status in ("ok", "already"):
        extra = f"，获得 {outcome['bonus']} 魔力" if outcome.get("bonus") else ""
        streak = outcome.get("streak_days")
        extra += f"，连续 {streak} 天" if streak else ""
        label = "今日已签到" if status == "already" else "签到成功"
        return _redirect_settings(msg=f"站点「{site['name']}」{label}{extra}")
    if status == "needs_login":
        return _redirect_settings(err=f"站点「{site['name']}」登录态失效，请更新 Cookie")
    return _redirect_settings(
        err=f"站点「{site['name']}」签到失败：{str(outcome.get('message') or '')[:200]}")


@router.post("/settings/pt/checkin/run")
async def pt_checkin_run_all(request: Request):
    try:
        summary = await _checkin_engine(request).run_once(force=True)
    except Exception as exc:
        return _redirect_settings(err=f"PT 签到运行失败：{str(exc)[:200]}")
    if summary.get("skipped"):
        return _redirect_settings(err="PT 签到未开启（站点设置可开启）")
    return _redirect_settings(
        msg=f"PT 签到完成：成功 {summary['ok']}，今日已签 {summary['already']}，"
            f"失败 {summary['failed']}")


# ---------------------------------------------------------------------------
# 站点搜索
# ---------------------------------------------------------------------------

def _search_params(request: Request) -> tuple[str, str, int]:
    keyword = str(request.query_params.get("q") or "").strip()
    media_type = str(request.query_params.get("media_type") or "tv")
    if media_type not in ("movie", "tv"):
        media_type = "tv"
    try:
        site_id = int(request.query_params.get("site_id") or 0)
    except ValueError:
        site_id = 0
    return keyword, media_type, site_id


def _search_targets(request: Request, site_id: int) -> tuple[list[dict], list[dict]]:
    sites = models.list_sites(_db(request), _settings(request), enabled_only=True)
    return sites, [s for s in sites if not site_id or int(s["id"]) == site_id]


def _enrich_results(request: Request, site: dict, found: list) -> list[dict]:
    """单站结果补齐展示字段 + 已下载标记（批量查，防 N+1）。"""
    torrents = [dict(t) for t in (found or [])]
    downloads_map = models.get_downloads_map(
        _db(request), [(int(site["id"]), str(t["id"])) for t in torrents])
    for torrent in torrents:
        torrent["site_id"] = int(site["id"])
        torrent["site_name"] = site["name"]
        torrent["size_text"] = torrent.get("size_text") or _human_bytes(
            int(torrent.get("size_bytes") or 0))
        existing = downloads_map.get((int(site["id"]), str(torrent["id"])))
        torrent["downloaded"] = bool(existing and existing.get("status") == "pushed")
    return torrents


@router.get("/pt/search")
async def pt_search_page(request: Request):
    """搜索页秒回外壳；结果经 /pt/search/stream 逐站渐进返回。

    ?sync=1 为无 JS 回退：服务端等全部站返回后整页渲染（旧行为）。
    """
    keyword, media_type, site_id = _search_params(request)
    sites, targets = _search_targets(request, site_id)
    results: list[dict] = []
    errors: list[str] = []
    streaming = bool(keyword) and request.query_params.get("sync") != "1"
    if keyword and not targets:
        errors.append("没有可用的 PT 站点，请先在站点设置添加并启用")
        streaming = False
    if keyword and targets and not streaming:
        async for site, found, error in iter_completed_site_searches(
                targets, lambda s: _search_one_site(request, s, keyword, media_type)):
            if error:
                errors.append(f"{site['name']}：{error}")
                continue
            results.extend(_enrich_results(request, site, found))
        results = sort_search_results(results)
    return _render(
        request, "pt_search.html",
        sites=sites, keyword=keyword, media_type=media_type, site_id=site_id,
        results=results, errors=errors, streaming=streaming,
        stream_sites=[s["name"] for s in targets] if streaming else [],
    )


async def _search_one_site(request: Request, site: dict, keyword: str,
                           media_type: str) -> tuple[list, str]:
    cat = str(site.get("cat_movie") if media_type == "movie"
              else site.get("cat_tv") or "")
    try:
        found = await asyncio.wait_for(
            _site_client(request, site).search(keyword, cat=cat), timeout=6.0)
        return list(found or []), ""
    except Exception as exc:
        return [], str(exc)[:160]


@router.get("/pt/search/stream")
async def pt_search_stream(request: Request):
    """NDJSON 渐进搜索：start → 每站完成一条 site 事件 → done。

    前端每收到一站即合并重排（免费优先）渲染，不等最慢站（单站 6s 超时）。
    """
    keyword, media_type, site_id = _search_params(request)
    _sites, targets = _search_targets(request, site_id)

    async def _events():
        yield json.dumps(
            {"type": "start", "sites": [s["name"] for s in targets]},
            ensure_ascii=False) + "\n"
        total = 0
        if keyword and targets:
            async for site, found, error in iter_completed_site_searches(
                    targets,
                    lambda s: _search_one_site(request, s, keyword, media_type)):
                batch = [] if error else _enrich_results(request, site, found)
                total += len(batch)
                yield json.dumps(
                    {"type": "site", "site_name": site["name"],
                     "results": batch,
                     "error": f"{site['name']}：{error}" if error else ""},
                    ensure_ascii=False, default=str) + "\n"
        yield json.dumps({"type": "done", "total": total},
                         ensure_ascii=False) + "\n"

    return StreamingResponse(
        _events(), media_type="application/x-ndjson",
        headers={"Cache-Control": "no-store", "X-Accel-Buffering": "no"})


@router.post("/pt/search/download")
async def pt_search_download(
    request: Request,
    site_id: int = Form(0),
    torrent_id: str = Form(""),
    title: str = Form(""),
    media_type: str = Form("tv"),
    q: str = Form(""),
):
    back = f"/pt/search?q={q}&media_type={media_type}&site_id={site_id}"
    site = models.get_site(_db(request), site_id, _settings(request))
    if site is None or not torrent_id:
        return _redirect(back, err="站点或种子不存在")
    try:
        await push_manual_download(
            _db(request), _settings(request), site=site,
            torrent_id=torrent_id, title=title,
            media_type=media_type if media_type in ("movie", "tv") else "tv",
            qb=_qb(request), site_client=_site_client(request, site),
        )
    except Exception as exc:
        return _redirect(back, err=f"下载推送失败：{str(exc)[:200]}")
    return _redirect("/mp/downloads", msg=f"已推送下载：{title[:60] or torrent_id}（分类 tesee）")


# ---------------------------------------------------------------------------
# PT 订阅
# ---------------------------------------------------------------------------

@router.get("/pt/subs")
async def pt_subs_page(request: Request):
    settings = _settings(request)
    subs = models.list_subs(_db(request))
    sites = models.list_sites(_db(request), settings)
    site_names = {int(s["id"]): s["name"] for s in sites}
    for sub in subs:
        sub["downloads"] = models.list_downloads(_db(request), sub_id=int(sub["id"]), limit=5)
        sub["site_names"] = "、".join(
            site_names.get(i, str(i)) for i in (sub.get("site_id_list") or [])) or "全部站点"
    return _render(
        request, "pt_subs.html",
        subs=subs, sites=sites,
        prefill_title=str(request.query_params.get("title") or ""),
        prefill_media_type=str(request.query_params.get("media_type") or "tv"),
        prefill_tmdb_id=str(request.query_params.get("tmdb_id") or ""),
    )


@router.post("/pt/subs/create")
async def pt_subs_create(request: Request):
    form = await request.form()

    def _f(key: str) -> str:
        return str(form.get(key) or "").strip()

    title = _f("title")
    if not title:
        return _redirect("/pt/subs", err="标题不能为空")

    def _int(key: str, default: int) -> int:
        try:
            return int(_f(key) or default)
        except ValueError:
            return default

    site_ids = [int(x) for x in form.getlist("site_ids") if str(x).isdigit()]
    models.create_sub(
        _db(request),
        title=title,
        media_type=_f("media_type") or "tv",
        tmdb_id=_f("tmdb_id"),
        year=_f("year"),
        season=_int("season", 1),
        total_eps=_int("total_eps", 0),
        keywords=_f("keywords"),
        target_res=_f("target_res"),
        min_seeders=_int("min_seeders", 0),
        site_ids=site_ids,
        enabled=True,
    )
    return _redirect("/pt/subs", msg=f"PT 订阅「{title}」已添加")


@router.post("/pt/subs/{sub_id:int}/toggle")
async def pt_subs_toggle(request: Request, sub_id: int):
    sub = models.get_sub(_db(request), sub_id)
    if sub is None:
        return _redirect("/pt/subs", err="订阅不存在")
    models.update_sub(_db(request), sub_id,
                      {"enabled": 0 if sub.get("enabled") else 1})
    return _redirect("/pt/subs", msg=f"订阅「{sub['title']}」已{'停用' if sub.get('enabled') else '启用'}")


@router.post("/pt/subs/{sub_id:int}/delete")
async def pt_subs_delete(request: Request, sub_id: int):
    sub = models.get_sub(_db(request), sub_id)
    models.delete_sub(_db(request), sub_id)
    return _redirect("/pt/subs", msg=f"订阅「{(sub or {}).get('title', sub_id)}」已删除")


@router.post("/pt/subs/{sub_id:int}/run")
async def pt_subs_run_one(request: Request, sub_id: int):
    try:
        summary = await _engine(request).run_once(sub_id=sub_id)
    except Exception as exc:
        return _redirect("/pt/subs", err=f"运行失败：{str(exc)[:200]}")
    if summary.get("skipped"):
        return _redirect("/pt/subs", err="PT 模块未开启（站点设置可开启）")
    return _redirect(
        "/pt/subs",
        msg=f"本轮完成：推送 {summary['pushed']} 个，失败 {summary['failed']} 个")


@router.post("/pt/run")
async def pt_run_all(request: Request):
    try:
        # 手动触发不受搜索退避影响
        summary = await _engine(request).run_once(force=True)
    except Exception as exc:
        return _redirect("/pt/subs", err=f"运行失败：{str(exc)[:200]}")
    if summary.get("skipped"):
        return _redirect("/pt/subs", err="PT 模块未开启（站点设置可开启）")
    return _redirect(
        "/pt/subs",
        msg=f"PT 订阅轮询完成：检查 {summary['checked']} 个订阅，"
            f"推送 {summary['pushed']} 个，失败 {summary['failed']} 个")
