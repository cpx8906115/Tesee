"""Tesee 追更 Web 层：订阅 / 规则 / 解锁 / 转存 / 签到 / 雷达 / 账号绑定 / 追更设置。

融入主应用：复用主应用的登录守卫（AuthMiddleware）、会话与
Jinja2 模板环境；运行时句柄取 ``app.state.tesee``（TeseeRuntime），
数据访问走 ``app.tesee.models``。HDHaven OAuth 回调注册在根路径
``/oauth/hdhaven/callback``（见 oauth_router），与站点应用注册的
回调地址保持一致。

凭据纪律：敏感值只经 SettingsStore 加密存取，页面只显示「已设置/未设置」，
绝不回显明文；日志与错误信息只带截断后的摘要。
"""

from __future__ import annotations

import asyncio
import inspect
import json
import logging
import re
from datetime import date
from types import SimpleNamespace
from typing import Any
from urllib.parse import urlencode

from fastapi import APIRouter, Form, Request
from fastapi.responses import JSONResponse, RedirectResponse

from ..config import (effective_checkin_hhmm, effective_pt_checkin_hhmm,
                      format_checkin_hhmm, format_pt_checkin_hhmm, parse_hhmm)
from . import models

logger = logging.getLogger("mymedia.tesee.web")

router = APIRouter(prefix="/tesee")
oauth_router = APIRouter()

PANS = ["guangya", "p115", "p123"]
PAN_LABELS = {"guangya": "光鸭", "p115": "115", "p123": "123"}
PAN_ALIASES = {"115": "p115", "123": "p123", "gy": "guangya",
               "guangya": "guangya", "p115": "p115", "p123": "p123"}

SUB_STATE_LABELS = {"following": "追更中", "done": "已完结", "paused": "已暂停", "error": "异常"}
TRANSFER_STATUS = {
    "done": ("成功", "ok"), "success": ("成功", "ok"), "ok": ("成功", "ok"),
    "exists": ("已存在", "ok"),
    "failed": ("失败", "err"), "error": ("失败", "err"), "fail": ("失败", "err"),
    "pending": ("等待中", "warn"), "running": ("进行中", "warn"), "processing": ("进行中", "warn"),
    "needs_login": ("需重新登录", "err"), "need_login": ("需重新登录", "err"), "auth": ("需重新登录", "err"),
    "needs_manual": ("需手动处理", "warn"), "need_captcha": ("需验证码", "warn"), "captcha": ("需验证码", "warn"),
    "invalid_link": ("链接失效", "err"), "invalid": ("链接失效", "err"), "expired": ("链接失效", "err"),
}
JOB_MAP = {"subs": "tesee_subs", "radar": "radar", "checkin": "checkin",
           "briefing": "daily_briefing", "retry": "transfer_retry"}
JOB_LABELS = {"subs": "订阅轮询", "radar": "雷达扫描", "checkin": "签到",
              "briefing": "每日简报", "retry": "转存重试"}
JOB_PAGES = {"subs": "/tesee/subs", "radar": "/tesee/radar", "checkin": "/tesee/checkins",
             "briefing": "/tesee/subs/settings", "retry": "/tesee/transfers"}
SOURCE_LABELS = {"hdhaven": "积分资源站", "re0": "影巢", "jying": "聚影", "radar": "雷达"}
CANDIDATE_BADGES = {"pending": "warn", "unlocked": "warn", "ignored": "muted",
                    "transferred": "ok", "skipped": "muted"}
CHANNEL_RE = re.compile(r"^[A-Za-z0-9_]{3,64}$")


# ---------------------------------------------------------------------------
# 通用辅助（与主应用同风格，不反向依赖 app.main）
# ---------------------------------------------------------------------------

def _settings(request: Request) -> Any:
    return request.app.state.settings


def _db(request: Request) -> Any:
    return request.app.state.db


def _sget(settings: Any, key: str, default: str = "") -> str:
    try:
        v = settings.get(key, default)
    except TypeError:
        try:
            v = settings.get(key)
        except Exception:
            return default
    except Exception:
        return default
    return default if v is None else str(v)


def _sget_secret(settings: Any, key: str) -> str:
    try:
        v = settings.get_secret(key)
    except Exception:
        v = _sget(settings, key, "")
    return "" if v is None else str(v)


def _sset(settings: Any, key: str, value: Any) -> None:
    try:
        settings.set(key, value)
    except Exception:
        logger.exception("settings.set 失败 key=%s", key)


def _sset_secret(settings: Any, key: str, value: str) -> None:
    try:
        settings.set_secret(key, value)
    except Exception:
        _sset(settings, key, value)


def _sget_int(settings: Any, key: str, default: int = 0) -> int:
    try:
        return int(settings.get_int(key, default))
    except Exception:
        pass
    try:
        raw = _sget(settings, key, "")
        return int(float(raw)) if raw != "" else default
    except Exception:
        return default


def _sget_bool(settings: Any, key: str, default: bool = False) -> bool:
    try:
        return bool(settings.get_bool(key, default))
    except Exception:
        pass
    raw = _sget(settings, key, "").strip().lower()
    if raw == "":
        return default
    return raw in ("1", "true", "yes", "on", "y")


def _is_set(settings: Any, key: str) -> bool:
    fn = getattr(settings, "is_set", None)
    if callable(fn):
        try:
            return bool(fn(key))
        except Exception:
            pass
    return bool(_sget_secret(settings, key))


def _truthy(v: Any) -> bool:
    if isinstance(v, bool):
        return v
    if v is None:
        return False
    if isinstance(v, (int, float)):
        return v != 0
    return str(v).strip().lower() in ("1", "true", "yes", "on", "ok", "y")


def _to_int(v: Any, default: int | None = None) -> int | None:
    try:
        if v is None or (isinstance(v, str) and v.strip() == ""):
            return default
        return int(float(v))
    except Exception:
        return default


def _redirect(path: str, msg: str | None = None, err: str | None = None) -> RedirectResponse:
    qs: dict[str, str] = {}
    if msg:
        qs["msg"] = msg
    if err:
        qs["err"] = err
    url = path + (("?" + urlencode(qs)) if qs else "")
    return RedirectResponse(url, status_code=303)


def _redirect_settings_anchor(request: Request, anchor: str) -> RedirectResponse:
    """旧设置/账号页跳转到设置中心对应分组（保留 msg/err）。"""
    qs: dict[str, str] = {}
    for key in ("msg", "err"):
        value = request.query_params.get(key, "")
        if value:
            qs[key] = value
    url = "/settings" + (("?" + urlencode(qs)) if qs else "") + f"#{anchor}"
    return RedirectResponse(url, status_code=303)


def _render(request: Request, name: str, status_code: int = 200, **ctx: Any):
    templates = request.app.state.templates
    from ..status import ui_status_context

    base: dict[str, Any] = {
        "username": _sget(_settings(request), "web_username", "admin") or "admin",
        "current_path": request.url.path,
        "msg": request.query_params.get("msg", ""),
        "err": request.query_params.get("err", ""),
        "ui_status": ui_status_context(request),
    }
    base.update(ctx)
    return templates.TemplateResponse(request, name, base, status_code=status_code)


async def _payload(request: Request) -> dict[str, Any]:
    """读取请求体：JSON 或表单，统一成 dict（表单多值取首个）。"""
    ctype = (request.headers.get("content-type") or "").lower()
    if "application/json" in ctype:
        try:
            data = await request.json()
            return data if isinstance(data, dict) else {}
        except Exception:
            return {}
    try:
        form = await request.form()
        return {k: v for k, v in form.items()}
    except Exception:
        return {}


def _poster_url(poster_path: str) -> str:
    p = str(poster_path or "")
    if p.startswith("http://") or p.startswith("https://"):
        return p
    if p.startswith("/"):
        return f"https://image.tmdb.org/t/p/w185{p}"
    return ""


def _log_event(request: Request, level: str, message: str) -> None:
    try:
        models.add_log(_db(request), level, "web", str(message)[:500])
    except Exception:
        logger.info("tesee web: %s", message)


# ---------------------------------------------------------------------------
# 运行时 / 客户端调用
# ---------------------------------------------------------------------------

def _runtime(request: Request) -> Any:
    rt = getattr(request.app.state, "tesee", None)
    if rt is None:
        try:
            from .runtime import build_runtime

            rt = build_runtime(_db(request), _settings(request))
            request.app.state.tesee = rt
        except Exception:
            logger.exception("Tesee 运行时构建失败")
            rt = None
    return rt


def _client(request: Request, key: str) -> Any:
    rt = _runtime(request)
    if rt is None:
        return None
    clients = getattr(rt, "clients", None)
    if isinstance(clients, dict):
        return clients.get(key)
    return getattr(rt, key, None)


async def _await_coro(request: Request, coro: Any) -> Any:
    """在运行时事件循环（若已启动）或当前循环中执行客户端协程。"""
    rt = _runtime(request)
    loop = getattr(rt, "_loop", None) if rt is not None else None
    if rt is not None and loop is not None and loop.is_running():
        return await asyncio.to_thread(rt.run_coro, coro)
    return await coro


async def _call(request: Request, coro: Any, timeout: float | None = None) -> Any:
    if timeout:
        return await asyncio.wait_for(_await_coro(request, coro), timeout=timeout)
    return await _await_coro(request, coro)


def _normalize_status(key: str, raw: Any) -> dict[str, Any]:
    d: dict[str, Any] = {}
    if isinstance(raw, dict):
        d = dict(raw)
    elif raw is not None:
        for f in ("ok", "configured", "message", "needs_login", "needs_manual", "points"):
            if hasattr(raw, f):
                d[f] = getattr(raw, f)
    ok = _truthy(d.get("ok"))
    configured = _truthy(d.get("configured"))
    needs_login = _truthy(d.get("needs_login"))
    needs_manual = _truthy(d.get("needs_manual"))
    message = str(d.get("message") or "")
    if ok:
        label, badge = "已连接", "ok"
    elif needs_login:
        label, badge = "需登录", "warn"
    elif needs_manual:
        label, badge = "需手动处理", "warn"
    elif configured:
        label, badge = "异常", "err"
    else:
        label, badge = "未配置", "muted"
    return {
        "key": key, "ok": ok, "configured": configured, "message": message,
        "needs_login": needs_login, "needs_manual": needs_manual,
        "label": label, "badge": badge,
        "points": _to_int(d.get("points")) if d.get("points") is not None else None,
    }


async def _client_status(request: Request, key: str, timeout: float = 6.0) -> dict[str, Any]:
    client = _client(request, key)
    if client is None or not callable(getattr(client, "status", None)):
        return _normalize_status(key, {"ok": False, "configured": False, "message": "客户端未就绪"})
    try:
        raw = await _call(request, client.status(), timeout=timeout)
        return _normalize_status(key, raw)
    except Exception as exc:
        return _normalize_status(key, {"ok": False, "configured": True,
                                       "message": f"状态检测失败：{str(exc)[:160]}"})


def _p115_status(request: Request) -> dict[str, Any]:
    """115 状态复用主应用 /p115 记录的登录态（不发网络请求）。"""
    settings = _settings(request)
    if not _sget_secret(settings, "p115_cookie"):
        return {"key": "p115", "ok": False, "configured": False, "label": "未登录",
                "badge": "muted", "message": "尚未扫码登录 115", "userid": "", "login_at": ""}
    check_ok = _sget(settings, "p115_check_ok", "")
    userid = _sget(settings, "p115_userid", "")
    login_at = _sget(settings, "p115_login_at", "")
    if check_ok == "0":
        return {"key": "p115", "ok": False, "configured": True, "label": "登录可能已失效",
                "badge": "warn", "message": "上次检测未通过，请到 115 账号页重新扫码",
                "userid": userid, "login_at": login_at}
    return {"key": "p115", "ok": True, "configured": True, "label": "已登录",
            "badge": "ok", "message": "115 登录态已保存（与秒传共用）",
            "userid": userid, "login_at": login_at}


async def _hdhaven_points(request: Request) -> int | None:
    """HDHaven 积分：5 分钟缓存（仪表盘不再每次等网络查询）。

    缓存过期时先回落本地签到台账值并后台刷新网络值；无台账值时
    才同步等一次网络查询（4 秒超时）。
    """
    import time as _time

    state = request.app.state
    cached = getattr(state, "_hdhaven_points_cache", None)
    now = _time.monotonic()
    if cached is not None and now - cached[0] < 300.0:
        return cached[1]
    local = None
    try:
        local = models.latest_checkin_total(_db(request), "hdhaven")
    except Exception:
        local = None
    if cached is not None or local is not None:
        # 有旧值可用：立即返回，后台刷新（单飞）
        if not getattr(state, "_hdhaven_points_refreshing", False):
            state._hdhaven_points_refreshing = True

            async def _refresh() -> None:
                try:
                    value = await _hdhaven_points_network(request)
                    if value is not None:
                        state._hdhaven_points_cache = (_time.monotonic(), value)
                finally:
                    state._hdhaven_points_refreshing = False

            asyncio.create_task(_refresh())
        return cached[1] if cached is not None else local
    value = await _hdhaven_points_network(request)
    if value is not None:
        state._hdhaven_points_cache = (now, value)
        return value
    return local


async def _hdhaven_points_network(request: Request) -> int | None:
    settings = _settings(request)
    client = _client(request, "hdhaven")
    if client is not None and callable(getattr(client, "profile", None)):
        if _sget_secret(settings, "hdhaven_access_token") or _sget_secret(settings, "hdhaven_token"):
            try:
                prof = await _call(request, client.profile(), timeout=4.0)
                if isinstance(prof, dict) and prof.get("points") is not None:
                    return _to_int(prof.get("points"))
            except Exception:
                pass
    return None


async def tesee_dashboard_stats(request: Request) -> dict[str, Any]:
    """仪表盘追更计数（供主应用仪表盘注入；任何失败都回落为占位值）。"""
    stats: dict[str, Any] = {
        "subs_total": 0, "subs_enabled": 0, "subs_following": 0, "subs_done": 0,
        "unlocks_today": 0, "unlocks_total": 0, "transfers_today": 0,
        "transfers_pending": 0, "transfers_total": 0, "checkins_today": 0,
        "points": None, "points_display": "—",
    }
    def _sync_stats() -> None:
        try:
            raw = models.dashboard_stats(_db(request))
            for k in ("subs_total", "subs_enabled", "subs_following", "subs_done",
                      "unlocks_today", "unlocks_total", "transfers_today",
                      "transfers_total", "checkins_today"):
                stats[k] = _to_int(raw.get(k), 0) or 0
            points_map = raw.get("points") or {}
            if isinstance(points_map, dict) and points_map.get("hdhaven") is not None:
                stats["points"] = _to_int(points_map.get("hdhaven"))
        except Exception:
            logger.exception("追更仪表盘统计失败")
        try:
            row = _db(request).query_one(
                "SELECT COUNT(*) AS c FROM tesee_transfers WHERE status='pending'")
            stats["transfers_pending"] = _to_int((row or {}).get("c"), 0) or 0
        except Exception:
            pass

    await asyncio.to_thread(_sync_stats)
    if stats["points"] is None:
        stats["points"] = await _hdhaven_points(request)
    if stats["points"] is not None:
        stats["points_display"] = str(stats["points"])
    return stats


async def _run_job(request: Request, name: str) -> str:
    rt = _runtime(request)
    if rt is None or not callable(getattr(rt, "run_job_now", None)):
        raise RuntimeError("追更运行时未就绪")
    job = JOB_MAP[name]
    result = await asyncio.to_thread(rt.run_job_now, job)
    label = JOB_LABELS[name]
    if isinstance(result, dict):
        errors = result.get("errors") or []
        detail = ""
        for k in ("subs", "checked", "matched", "unlocked", "transferred", "posts", "ok"):
            if k in result:
                detail += f" {k}={result[k]}"
        if errors:
            return f"{label}完成（有 {len(errors)} 个错误）{detail}".strip()
        return f"{label}完成{detail}".strip()
    return f"{label}完成"


# ---------------------------------------------------------------------------
# 订阅
# ---------------------------------------------------------------------------

def _enrich_sub(sub: Any, rules_by_id: dict[int, Any] | None = None) -> dict[str, Any]:
    d = sub.to_dict() if hasattr(sub, "to_dict") else dict(sub)
    d["enabled_bool"] = _truthy(d.get("enabled", True))
    d["media_label"] = "剧集" if str(d.get("media_type")) == "tv" else "电影"
    state = str(d.get("state") or "following")
    d["state_label"] = SUB_STATE_LABELS.get(state, state)
    d["state_badge"] = "ok" if state == "done" else ("err" if state == "error" else "warn")
    d["pan_label"] = PAN_LABELS.get(str(d.get("pan_pref") or ""), str(d.get("pan_pref") or "—"))
    d["poster_url"] = _poster_url(d.get("poster_path") or "")
    rid = _to_int(d.get("rule_id"))
    if rules_by_id is not None:
        rule = rules_by_id.get(rid) if rid else None
        d["rule_name"] = (rule.name if rule is not None else "—")
    # 集数跟踪展示
    try:
        from .engine.tracking import pairs_from_json, pairs_to_labels

        missing_pairs = pairs_from_json(d.get("missing_eps_json") or "[]")
        owned_pairs = pairs_from_json(d.get("owned_eps_json") or "[]")
    except Exception:
        missing_pairs, owned_pairs = set(), set()
    d["missing_labels"] = pairs_to_labels(missing_pairs) if missing_pairs else []
    d["missing_count"] = len(missing_pairs)
    d["owned_labels"] = pairs_to_labels(owned_pairs) if owned_pairs else []
    d["completed_bool"] = _truthy(d.get("completed"))
    d["completed_label"] = "已完结" if state == "done" else ("已追平" if d["completed_bool"] else "未完成")
    d["is_movie"] = str(d.get("media_type")) == "movie"
    if d["is_movie"]:
        d["owned_text"] = "已入库" if d["completed_bool"] else "未入库"
    else:
        owned_text = f"已入库 {d.get('owned_eps_count') or 0}"
        if d["missing_count"]:
            owned_text += f" · 缺 {d['missing_count']}"
        if d["completed_bool"]:
            owned_text += f" · {d['completed_label']}"
        d["owned_text"] = owned_text
    return d


def _gate_status(request: Request) -> dict[str, Any]:
    """解锁门控状态（与引擎 unlock_gate_status 同口径，供页面提示）。"""
    settings = _settings(request)
    auto_unlock = _sget_bool(settings, "auto_unlock", False)
    daily_max = _sget_int(settings, "unlock_daily_max", 0)
    per_run_max = _sget_int(settings, "unlock_max_per_run", 3)
    reason = ""
    if not auto_unlock:
        reason = "自动解锁已关闭"
    elif per_run_max <= 0:
        reason = "单轮解锁上限为 0"
    elif daily_max <= 0:
        reason = "每日解锁上限为 0"
    return {"open": not reason, "reason": reason,
            "auto_unlock": auto_unlock, "daily_max": daily_max, "per_run_max": per_run_max}


def _emby_configured(request: Request) -> bool:
    client = _client(request, "emby")
    if client is not None and callable(getattr(client, "configured", None)):
        try:
            return bool(client.configured())
        except Exception:
            pass
    return bool(_sget_secret(_settings(request), "emby_api_key"))


async def _emby_series_with_counts(request: Request) -> list[dict[str, Any]]:
    """Emby 剧集列表 + 每部已入库集数（供一键建订阅页展示）。"""
    client = _client(request, "emby")
    if client is None or not callable(getattr(client, "list_series", None)):
        raise RuntimeError("Emby 客户端未就绪，请先在主设置页配置 Emby 地址与 API Key")
    series = await _call(request, client.list_series(), timeout=20.0)
    out: list[dict[str, Any]] = []
    for item in (series or [])[:50]:
        d = dict(item) if isinstance(item, dict) else {}
        emby_id = str(d.get("emby_id") or "")
        owned_count = None
        if emby_id and callable(getattr(client, "series_episodes", None)):
            try:
                pairs = await _call(request, client.series_episodes(emby_id), timeout=15.0)
                owned_count = len(pairs or set())
            except Exception:
                owned_count = None
        d["owned_count"] = owned_count
        out.append(d)
    return out


def _rules_by_id(request: Request) -> dict[int, Any]:
    try:
        return {r.id: r for r in models.list_rules(_db(request))}
    except Exception:
        return {}


@router.get("/subs")
async def subs_page(request: Request):
    rules_by_id = _rules_by_id(request)
    subs = [_enrich_sub(s, rules_by_id) for s in models.list_subs(_db(request))]
    return _render(request, "tesee_subs.html", subs=subs)


@router.get("/subs/settings")
async def subs_settings_page(request: Request):
    """追更设置：解锁门控/简报/调度签到/转存/评分（原设置中心订阅分组）。

    保存沿用 POST /settings/subs（键名不变），保存后跳回本页。
    """
    settings = _settings(request)
    from ..notify import TG_EVENT_KEYS, tg_event_enabled
    from ..settings_center import TG_EVENT_LABELS, _subs_view

    tg_events = [
        {"event": event, "key": TG_EVENT_KEYS[event], "label": label,
         "enabled": tg_event_enabled(settings, event)}
        for event, label in TG_EVENT_LABELS
    ]
    re0 = {
        "username": _sget(settings, "re0_username", ""),
        "secret_set": bool(_sget_secret(settings, "re0_password")),
        "api_base": _sget(settings, "re0_api_base", "https://re0.me"),
        "direct_max_points": _sget_int(settings, "re0_direct_max_points", 0),
        "checkin_enabled": _sget_bool(settings, "re0_checkin_enabled", True),
        "bound_user": _sget(settings, "re0_bound_user", ""),
    }
    return _render(request, "tesee_subs_settings.html",
                   s=_subs_view(settings), tg_events=tg_events, re0=re0)


async def _tmdb_search(request: Request, q: str, media_type: str) -> list[dict[str, Any]]:
    client = _client(request, "tmdb")
    if client is None or not callable(getattr(client, "search", None)):
        raise RuntimeError("TMDB 客户端未就绪，请先在设置页填写 TMDB API Key")
    mt = media_type if media_type in ("tv", "movie") else ""
    raw = await _call(request, client.search(q, mt), timeout=20.0)
    items = raw.get("results") if isinstance(raw, dict) else (raw or [])
    out: list[dict[str, Any]] = []
    for it in items or []:
        d = it if isinstance(it, dict) else (it.to_dict() if hasattr(it, "to_dict") else {})
        title = str(d.get("title") or d.get("name") or "")
        tmdb_id = _to_int(d.get("tmdb_id") or d.get("id"))
        if not title or not tmdb_id:
            continue
        mtype = str(d.get("media_type") or mt or "movie")
        if mtype not in ("tv", "movie"):
            mtype = "movie"
        out.append({
            "tmdb_id": tmdb_id, "title": title, "year": str(d.get("year") or ""),
            "media_type": mtype, "media_label": "剧集" if mtype == "tv" else "电影",
            "poster_path": str(d.get("poster_path") or ""),
            "poster_url": _poster_url(str(d.get("poster_path") or "")),
            "overview": str(d.get("overview") or "")[:300],
            "vote_average": d.get("vote_average"),
        })
    return out


@router.get("/subs/new")
async def subs_new_page(request: Request):
    q = (request.query_params.get("q") or "").strip()
    media_type = (request.query_params.get("media_type") or "tv").lower()
    if media_type not in ("tv", "movie", "multi"):
        media_type = "tv"
    results: list[dict[str, Any]] = []
    search_error = ""
    if q:
        try:
            results = await _tmdb_search(request, q, media_type)
        except Exception as exc:
            search_error = str(exc)[:300]
    emby_series: list[dict[str, Any]] = []
    emby_error = ""
    emby_set = _emby_configured(request)
    if emby_set and request.query_params.get("emby") == "1":
        try:
            emby_series = await _emby_series_with_counts(request)
        except Exception as exc:
            emby_error = str(exc)[:300]
    subscribed_tmdb = {str(s.tmdb_id) for s in models.list_subs(_db(request)) if s.tmdb_id}
    for item in emby_series:
        item["subscribed"] = bool(item.get("tmdb_id")) and str(item["tmdb_id"]) in subscribed_tmdb
    return _render(
        request, "tesee_sub_new.html",
        rules=models.list_rules(_db(request)), pans=PANS, pan_labels=PAN_LABELS,
        q=q, media_type=media_type, results=results, search_error=search_error,
        tmdb_set=_is_set(_settings(request), "tmdb_api_key"),
        emby_set=emby_set, emby_series=emby_series, emby_error=emby_error,
        emby_loaded=request.query_params.get("emby") == "1",
    )


@router.get("/api/emby/series")
async def emby_series_api(request: Request):
    try:
        series = await _emby_series_with_counts(request)
        return JSONResponse({"ok": True, "results": series})
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:300]}, status_code=503)


@router.post("/subs/from-emby")
async def subs_from_emby(
    request: Request,
    emby_id: str = Form(""),
    rule_id: str = Form(""),
    pan_pref: str = Form("guangya"),
):
    """从 Emby 媒体库已有剧集一键建订阅（自动带已入库集数）。"""
    emby_id = (emby_id or "").strip()
    if not emby_id:
        return _redirect("/tesee/subs/new?emby=1", err="缺少 Emby 剧集 ID")
    client = _client(request, "emby")
    if client is None or not callable(getattr(client, "list_series", None)):
        return _redirect("/tesee/subs/new?emby=1", err="Emby 客户端未就绪")
    try:
        series = await _call(request, client.list_series(), timeout=20.0)
        item = next((s for s in (series or []) if str(s.get("emby_id")) == emby_id), None)
        if item is None:
            return _redirect("/tesee/subs/new?emby=1", err="Emby 中未找到该剧集")
        pairs: set = set()
        if callable(getattr(client, "series_episodes", None)):
            pairs = set(await _call(request, client.series_episodes(emby_id), timeout=15.0) or set())
    except Exception as exc:
        return _redirect("/tesee/subs/new?emby=1", err=f"Emby 查询失败：{str(exc)[:200]}")
    from .engine.tracking import compute_missing, max_episode_of, pairs_to_json

    title = str(item.get("title") or "")
    tmdb_id = str(item.get("tmdb_id") or "")
    db = _db(request)
    if tmdb_id:
        for s in models.list_subs(db):
            if str(s.tmdb_id) == tmdb_id and s.media_type == "tv":
                return _redirect(f"/tesee/subs/{s.id}", err=f"订阅「{s.title}」已存在")
    season = max((s for s, _e in pairs), default=1)
    season_pairs = {(s, e) for s, e in pairs if s == season}
    candidate_max = max_episode_of(season_pairs, season)
    # TMDB 总集数/状态（防污染硬上限；失败不阻塞创建，轮询会回填）
    total_eps = 0
    tmdb_status = ""
    if tmdb_id:
        tmdb_client = _client(request, "tmdb")
        if tmdb_client is not None and callable(getattr(tmdb_client, "details", None)):
            try:
                detail = await _call(request, tmdb_client.details(tmdb_id, "tv"), timeout=10.0)
                if isinstance(detail, dict):
                    tmdb_status = str(detail.get("status") or "")
                    for row in detail.get("seasons") or []:
                        if isinstance(row, dict) and _to_int(row.get("season_number"), 0) == season:
                            total_eps = _to_int(row.get("episode_count"), 0) or 0
                            break
            except Exception:
                total_eps = 0
                tmdb_status = ""
    missing = compute_missing(season_pairs, candidate_max, season=season, total_eps=total_eps)
    pan_pref = PAN_ALIASES.get((pan_pref or "guangya").lower(), "guangya")
    try:
        sub_id = models.create_sub(
            db, title=title, media_type="tv", tmdb_id=tmdb_id,
            year=str(item.get("year") or "")[:4], poster_path="",
            enabled=True, rule_id=_to_int(rule_id), pan_pref=pan_pref,
            owned_eps_count=len(season_pairs), owned_eps_json=pairs_to_json(pairs),
            candidate_max_ep=candidate_max, missing_eps_json=pairs_to_json(missing),
            total_eps=total_eps, tmdb_status=tmdb_status,
            season=season, emby_item_id=emby_id,
            state_reason=f"已入库 {len(season_pairs)} 集" + (f"，还缺 {len(missing)} 集" if missing else ""),
        )
    except Exception:
        logger.exception("Emby 一键建订阅失败")
        return _redirect("/tesee/subs/new?emby=1", err="订阅创建失败，请查看日志")
    _log_event(request, "INFO", f"从 Emby 新建订阅：{title}（已入库 {len(season_pairs)} 集）")
    return _redirect(f"/tesee/subs/{sub_id}",
                     msg=f"订阅「{title}」已添加，已入库 {len(season_pairs)} 集")


@router.post("/api/tmdb/search")
async def tmdb_search_api(request: Request):
    data = await _payload(request)
    q = str(data.get("q") or data.get("query") or "").strip()
    media_type = str(data.get("media_type") or "tv").lower()
    if not q:
        return JSONResponse({"ok": False, "error": "请输入搜索关键词"}, status_code=400)
    try:
        results = await _tmdb_search(request, q, media_type)
        return JSONResponse({"ok": True, "results": results})
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:300]}, status_code=503)


@router.post("/subs")
async def subs_create(
    request: Request,
    title: str = Form(""),
    media_type: str = Form("tv"),
    tmdb_id: str = Form(""),
    year: str = Form(""),
    poster_path: str = Form(""),
    rule_id: str = Form(""),
    pan_pref: str = Form("guangya"),
    target_res: str = Form(""),
    wait_upgrade: str = Form(""),
):
    title = (title or "").strip()
    if not title:
        return _redirect("/tesee/subs/new", err="标题不能为空")
    media_type = (media_type or "tv").lower()
    if media_type not in ("movie", "tv"):
        media_type = "tv"
    pan_pref = PAN_ALIASES.get((pan_pref or "guangya").lower(), "guangya")
    tmdb_id = str(_to_int(tmdb_id) or "")
    db = _db(request)
    if tmdb_id:
        for s in models.list_subs(db):
            if str(s.tmdb_id) == tmdb_id and s.media_type == media_type:
                return _redirect(f"/tesee/subs/{s.id}", err=f"订阅「{s.title}」已存在")
    # TMDB 详情补总集数与状态：总集数是防异名污染的硬上限，
    # 连载剧的未播集由缺集口径（min(候选最新, 总集数)）排除，不会误算
    total_eps = 0
    tmdb_status = ""
    if tmdb_id and media_type == "tv":
        tmdb_client = _client(request, "tmdb")
        if tmdb_client is not None and callable(getattr(tmdb_client, "details", None)):
            try:
                detail = await _call(request, tmdb_client.details(tmdb_id, "tv"), timeout=10.0)
                if isinstance(detail, dict):
                    tmdb_status = str(detail.get("status") or "")
                    seasons = [s for s in (detail.get("seasons") or []) if isinstance(s, dict)]
                    season_one = next(
                        (s for s in seasons if _to_int(s.get("season_number"), 0) == 1), None)
                    if season_one is not None:
                        total_eps = _to_int(season_one.get("episode_count"), 0) or 0
                    if not total_eps and len([s for s in seasons if _to_int(s.get("season_number"), 0) > 0]) <= 1:
                        total_eps = _to_int(detail.get("number_of_episodes"), 0) or 0
            except Exception:
                total_eps = 0
                tmdb_status = ""
    try:
        models.create_sub(
            db, title=title, media_type=media_type, tmdb_id=tmdb_id,
            year=str(year or "").strip()[:4], poster_path=(poster_path or "").strip(),
            enabled=True, rule_id=_to_int(rule_id), pan_pref=pan_pref,
            wait_upgrade=_truthy(wait_upgrade), target_res=(target_res or "").strip(),
            total_eps=total_eps, tmdb_status=tmdb_status,
        )
    except Exception:
        logger.exception("订阅创建失败")
        return _redirect("/tesee/subs/new", err="订阅创建失败，请查看日志")
    _log_event(request, "INFO", f"新建订阅：{title}（TMDB {tmdb_id or '—'}）")
    return _redirect("/tesee/subs", msg=f"订阅「{title}」已添加")


def _enrich_candidate(sub: Any, cand: Any, rule: Any) -> dict[str, Any]:
    """候选展示：来源/状态标签 + 实时规则解释（命中规则与未命中原因）。"""
    d = cand.to_dict() if hasattr(cand, "to_dict") else dict(cand)
    d["source_label"] = SOURCE_LABELS.get(str(d.get("source") or ""), str(d.get("source") or "—"))
    status = str(d.get("status") or "pending")
    d["status_label"] = models.CANDIDATE_STATUS_LABELS.get(status, status)
    d["badge"] = CANDIDATE_BADGES.get(status, "muted")
    d["pan_label"] = PAN_LABELS.get(str(d.get("pan_type") or ""), str(d.get("pan_type") or "—"))
    d["score_text"] = f"{float(d.get('score') or 0):.1f}"
    try:
        from .engine.subs import explain_rule_match
        from .engine.tracking import pairs_from_json, pairs_to_labels

        pairs = pairs_from_json(d.get("episodes_json") or "[]")
        d["episodes_labels"] = pairs_to_labels(pairs)
        missing = pairs_from_json(getattr(sub, "missing_eps_json", "[]") or "[]")
        probe = SimpleNamespace(
            title=d.get("title") or "", episode_range=d.get("episode_range") or "",
            res=d.get("res") or "", size_text=d.get("size_text") or "",
            size_bytes=d.get("size_bytes") or 0, points=d.get("points") or 0,
            pan_type=d.get("pan_type") or "", needs_unlock=_truthy(d.get("needs_unlock")),
            source=d.get("source") or "", slug=d.get("slug") or "",
            link=d.get("link") or None, media_type=getattr(sub, "media_type", "tv"),
            uploader="", raw_text="", raw={},
        )
        if rule is None:
            rule = SimpleNamespace(
                id=None, name="默认规则", media_type=getattr(sub, "media_type", "tv"),
                pans=getattr(sub, "pan_pref", "guangya"), auto_unlock=1,
                auto_transfer=1, wait_upgrade=getattr(sub, "wait_upgrade", 0),
                target_res=getattr(sub, "target_res", ""),
            )
        explain = explain_rule_match(
            probe, rule, sub,
            missing_pairs=missing if str(getattr(sub, "media_type", "")) == "tv" else None,
        )
        d["explanation"] = explain["text"]
        d["failures"] = explain["failures"]
        d["rule_matched_live"] = explain["matched"]
    except Exception:
        d["episodes_labels"] = []
        d["explanation"] = str(d.get("rule_explanation") or "")
        d["failures"] = []
        d["rule_matched_live"] = _truthy(d.get("rule_matched"))
    return d


@router.get("/subs/{sub_id:int}")
async def sub_detail_page(request: Request, sub_id: int):
    db = _db(request)
    sub = models.get_sub(db, sub_id)
    if sub is None:
        return _redirect("/tesee/subs", err="订阅不存在")
    rules_by_id = _rules_by_id(request)
    seen = [s.to_dict() for s in models.list_seen(db, sub_id, limit=100)]
    for x in seen:
        x["source_label"] = SOURCE_LABELS.get(str(x.get("source") or ""), str(x.get("source") or "—"))
    unlocks = [u.to_dict() for u in models.list_unlock_logs(db, limit=300, sub_id=sub_id)]
    unlock_ids = {u["id"] for u in unlocks}
    transfers = [_enrich_transfer(t.to_dict())
                 for t in models.list_transfers(db, limit=300, unlock_ids=unlock_ids)]
    unlocks = [_enrich_unlock(u) for u in unlocks]
    rule = rules_by_id.get(sub.rule_id) if sub.rule_id else None
    candidates = [_enrich_candidate(sub, c, rule) for c in models.list_candidates(db, sub_id)]
    return _render(
        request, "tesee_sub_detail.html",
        sub=_enrich_sub(sub, rules_by_id), rules=models.list_rules(db),
        pans=PANS, pan_labels=PAN_LABELS, seen=seen, unlocks=unlocks, transfers=transfers,
        candidates=candidates, gate=_gate_status(request),
    )


@router.post("/subs/{sub_id:int}/candidates/{cand_id:int}/unlock")
async def candidate_manual_unlock(request: Request, sub_id: int, cand_id: int):
    """手动解锁单条候选：走引擎门控与积分审计，门控关闭明确拒绝。"""
    sub = models.get_sub(_db(request), sub_id)
    if sub is None:
        return _redirect("/tesee/subs", err="订阅不存在")
    cand = models.get_candidate(_db(request), cand_id)
    if cand is None or cand.sub_id != sub_id:
        return _redirect(f"/tesee/subs/{sub_id}", err="候选不存在")
    gate = _gate_status(request)
    already_unlocked = cand.status == "unlocked" and bool(cand.unlock_id)
    if not gate["open"] and not already_unlocked:
        return _redirect(
            f"/tesee/subs/{sub_id}",
            err=f"门控关闭，不可解锁：{gate['reason']}。请在追更设置中开启自动解锁并设置解锁上限。",
        )
    rt = _runtime(request)
    engine = getattr(rt, "subs_engine", None) if rt is not None else None
    if engine is None or not callable(getattr(engine, "manual_unlock_candidate", None)):
        return _redirect(f"/tesee/subs/{sub_id}", err="追更引擎未就绪，无法手动解锁")
    try:
        result = await _call(request, engine.manual_unlock_candidate(cand_id), timeout=180.0)
    except Exception as exc:
        return _redirect(f"/tesee/subs/{sub_id}", err=f"手动解锁失败：{str(exc)[:200]}")
    if isinstance(result, dict) and result.get("ok"):
        action = str(result.get("action") or "")
        msg = "解锁并转存成功" if action == "transferred" else "解锁成功"
        _log_event(request, "INFO", f"手动解锁候选 #{cand_id}：《{sub.title}》{msg}")
        return _redirect(f"/tesee/subs/{sub_id}", msg=msg)
    reason = str((result or {}).get("reason") or "手动解锁失败") if isinstance(result, dict) else "手动解锁失败"
    return _redirect(f"/tesee/subs/{sub_id}", err=reason[:300])


@router.post("/subs/{sub_id:int}/candidates/{cand_id:int}/ignore")
async def candidate_ignore(request: Request, sub_id: int, cand_id: int):
    db = _db(request)
    cand = models.get_candidate(db, cand_id)
    if cand is None or cand.sub_id != sub_id:
        return _redirect(f"/tesee/subs/{sub_id}", err="候选不存在")
    models.update_candidate(db, cand_id, status="ignored")
    _log_event(request, "INFO", f"忽略候选 #{cand_id}：{cand.title[:80]}")
    return _redirect(f"/tesee/subs/{sub_id}", msg="已忽略该候选，之后不再提示")


@router.post("/subs/{sub_id:int}")
async def sub_update(
    request: Request, sub_id: int,
    rule_id: str = Form(""), pan_pref: str = Form("guangya"),
    target_res: str = Form(""), state: str = Form("following"),
    enabled: str = Form(""), wait_upgrade: str = Form(""),
    flags_present: str = Form(""),
):
    db = _db(request)
    sub = models.get_sub(db, sub_id)
    if sub is None:
        return _redirect("/tesee/subs", err="订阅不存在")
    fields: dict[str, Any] = {
        "rule_id": _to_int(rule_id),
        "pan_pref": PAN_ALIASES.get((pan_pref or "guangya").lower(), "guangya"),
        "target_res": (target_res or "").strip(),
    }
    if state in SUB_STATE_LABELS:
        fields["state"] = state
    if flags_present:
        fields["enabled"] = _truthy(enabled)
        fields["wait_upgrade"] = _truthy(wait_upgrade)
    models.update_sub(db, sub_id, **fields)
    return _redirect(f"/tesee/subs/{sub_id}", msg=f"订阅「{sub.title}」已更新")


@router.post("/subs/{sub_id:int}/toggle")
async def sub_toggle(request: Request, sub_id: int):
    db = _db(request)
    sub = models.get_sub(db, sub_id)
    if sub is None:
        return _redirect("/tesee/subs", err="订阅不存在")
    models.update_sub(db, sub_id, enabled=not sub.enabled)
    return _redirect("/tesee/subs", msg=f"订阅「{sub.title}」已{'停用' if sub.enabled else '启用'}")


@router.post("/subs/{sub_id:int}/delete")
async def sub_delete(request: Request, sub_id: int):
    db = _db(request)
    sub = models.get_sub(db, sub_id)
    models.delete_sub(db, sub_id)
    return _redirect("/tesee/subs", msg=f"订阅「{sub.title if sub else sub_id}」已删除")


@router.post("/subs/{sub_id:int}/run")
async def sub_run(request: Request, sub_id: int):
    sub = models.get_sub(_db(request), sub_id)
    if sub is None:
        return _redirect("/tesee/subs", err="订阅不存在")
    try:
        msg = await _run_job(request, "subs")
    except Exception as exc:
        return _redirect("/tesee/subs", err=f"订阅轮询失败：{str(exc)[:200]}")
    _log_event(request, "INFO", f"手动检查订阅「{sub.title}」：{msg}")
    return _redirect("/tesee/subs", msg=msg)


# ---------------------------------------------------------------------------
# 规则
# ---------------------------------------------------------------------------

def _rule_from_form(data: dict[str, Any], pans_list: list[str]) -> dict[str, Any]:
    pans = ",".join(p for p in pans_list if p in PANS)
    return {
        "name": str(data.get("name") or "未命名规则").strip() or "未命名规则",
        "sort": _to_int(data.get("sort"), 0) or 0,
        "enabled": _truthy(data.get("enabled")),
        "media_type": str(data.get("media_type") or "all"),
        "include_words": str(data.get("include_words") or ""),
        "exclude_words": str(data.get("exclude_words") or ""),
        "resolution": str(data.get("resolution") or ""),
        "uploader": str(data.get("uploader") or ""),
        "sources": str(data.get("sources") or ""),
        "min_size": str(data.get("min_size") or ""),
        "max_size": str(data.get("max_size") or ""),
        "max_points": _to_int(data.get("max_points"), 0) or 0,
        "free_only": _truthy(data.get("free_only")),
        "pans": pans or "guangya",
        "min_eps": _to_int(data.get("min_eps"), 0) or 0,
        "auto_unlock": _truthy(data.get("auto_unlock")),
        "auto_transfer": _truthy(data.get("auto_transfer")),
        "wait_upgrade": _truthy(data.get("wait_upgrade")),
        "target_res": str(data.get("target_res") or ""),
        # 规则增强（空/0 = 不限）
        "ep_min": _to_int(data.get("ep_min"), 0) or 0,
        "ep_max": _to_int(data.get("ep_max"), 0) or 0,
        "min_resolution": str(data.get("min_resolution") or ""),
        "subtitle_req": str(data.get("subtitle_req") or ""),
        "max_points_per_ep": _to_int(data.get("max_points_per_ep"), 0) or 0,
    }


def _enrich_rule(rule: Any) -> dict[str, Any]:
    d = rule.to_dict() if hasattr(rule, "to_dict") else dict(rule)
    d["pans_list"] = [p.strip() for p in str(d.get("pans") or "").split(",") if p.strip()]
    return d


@router.get("/rules")
async def rules_page(request: Request):
    rules = [_enrich_rule(r) for r in models.list_rules(_db(request))]
    return _render(request, "tesee_rules.html", rules=rules, pans=PANS, pan_labels=PAN_LABELS)


@router.post("/rules")
async def rules_save(request: Request):
    form = await request.form()
    data: dict[str, Any] = {k: v for k, v in form.items()}
    record = _rule_from_form(data, [str(p) for p in form.getlist("pans")])
    db = _db(request)
    rule_id = _to_int(data.get("id"))
    try:
        if rule_id:
            models.update_rule(db, rule_id, **record)
            return _redirect("/tesee/rules", msg=f"规则「{record['name']}」已保存")
        models.create_rule(db, **record)
    except Exception:
        logger.exception("规则保存失败")
        return _redirect("/tesee/rules", err="规则保存失败，请查看日志")
    return _redirect("/tesee/rules", msg=f"规则「{record['name']}」已创建")


@router.post("/rules/{rule_id:int}/delete")
async def rule_delete(request: Request, rule_id: int):
    models.delete_rule(_db(request), rule_id)
    return _redirect("/tesee/rules", msg="规则已删除")


# ---------------------------------------------------------------------------
# 解锁记录 / 转存 / 签到
# ---------------------------------------------------------------------------

UNLOCKS_PER_PAGE = 50


@router.get("/unlocks")
async def unlocks_page(request: Request):
    db = _db(request)
    try:
        page = max(1, int(request.query_params.get("page", "1") or 1))
    except ValueError:
        page = 1
    count_fn = getattr(db, "count_tesee_unlock_logs", None)
    total = count_fn() if callable(count_fn) else None
    if total is not None:
        total_pages = max(1, (int(total) + UNLOCKS_PER_PAGE - 1) // UNLOCKS_PER_PAGE)
        page = min(page, total_pages)
    offset = (page - 1) * UNLOCKS_PER_PAGE
    list_fn = getattr(db, "list_tesee_unlock_logs", None)
    if callable(list_fn):
        raw = [models.UnlockLog.from_row(r)
               for r in list_fn(limit=UNLOCKS_PER_PAGE, offset=offset)]
    else:  # 旧 DB 对象无分页方法：拉取后切片兜底
        raw = models.list_unlock_logs(
            db, limit=UNLOCKS_PER_PAGE + offset)[offset:]
    rows = [_enrich_unlock(u.to_dict()) for u in raw]
    if total is None:
        total_pages = page + 1 if len(rows) == UNLOCKS_PER_PAGE else page
        total = (page - 1) * UNLOCKS_PER_PAGE + len(rows)
    page_numbers = list(range(max(1, page - 2), min(total_pages, page + 2) + 1))
    return _render(request, "tesee_unlocks.html", unlocks=rows, page=page,
                   total_pages=total_pages, total=total,
                   per_page=UNLOCKS_PER_PAGE, page_numbers=page_numbers,
                   has_prev=page > 1, has_next=page < total_pages)


UNLOCK_STATUS = {
    "ok": ("成功", "ok"), "success": ("成功", "ok"), "done": ("成功", "ok"),
    "failed": ("失败", "err"), "error": ("失败", "err"),
    "invalid_link": ("链接失效", "err"), "needs_manual": ("需手动处理", "warn"),
    "needs_login": ("需重新登录", "err"), "pending": ("等待中", "warn"),
}


def _enrich_unlock(d: dict[str, Any]) -> dict[str, Any]:
    """解锁记录展示：状态中文标签 + 直观积分变化（337 → 337（0 积分）/ -5）。"""
    d = dict(d)
    status = str(d.get("status") or "").lower()
    label, badge = UNLOCK_STATUS.get(status, (status or "—", "muted"))
    d["status_label"] = label
    d["badge"] = badge
    d["pan_label"] = PAN_LABELS.get(str(d.get("pan_type") or ""), str(d.get("pan_type") or "—"))
    d["source_label"] = SOURCE_LABELS.get(str(d.get("source") or ""), str(d.get("source") or "—"))
    before, after = d.get("points_before"), d.get("points_after")
    if before is not None and after is not None:
        try:
            delta = int(after) - int(before)
        except (TypeError, ValueError):
            delta = None
        if delta is None:
            d["points_text"] = f"{before} → {after}"
        elif delta == 0:
            d["points_text"] = f"{before} → {after}（0 积分）"
        elif delta < 0:
            d["points_text"] = f"{before} → {after}（{delta}）"
        else:
            d["points_text"] = f"{before} → {after}（+{delta}）"
    else:
        d["points_text"] = "—"
    return d


def _enrich_transfer(t: dict[str, Any]) -> dict[str, Any]:
    t = dict(t)
    status = str(t.get("status") or "pending").lower()
    label, badge = TRANSFER_STATUS.get(status, (status, "muted"))
    t["status_label"] = label
    t["badge"] = badge
    t["pan_label"] = PAN_LABELS.get(str(t.get("pan") or ""), str(t.get("pan") or "—"))
    t["retry_count"] = _to_int(t.get("retry_count"), 0) or 0
    t["next_retry_at"] = str(t.get("next_retry_at") or "")
    t["in_retry_queue"] = bool(status == "failed" and t["next_retry_at"])
    return t


@router.get("/transfers")
async def transfers_page(request: Request):
    pan = PAN_ALIASES.get((request.query_params.get("pan") or "").lower(), "")
    status = (request.query_params.get("status") or "").strip()
    rows = [_enrich_transfer(t.to_dict())
            for t in models.list_transfers(_db(request), limit=200,
                                           status=status or None, pan=pan or None)]
    retry_max = _sget_int(_settings(request), "transfer_retry_max", 3)
    queue = [_enrich_transfer(t.to_dict())
             for t in models.list_retry_queue(_db(request), retry_max)]
    for item in queue:
        item["retry_max"] = retry_max
    return _render(request, "tesee_transfers.html", transfers=rows, pan=pan,
                   status=status, pans=PANS, pan_labels=PAN_LABELS,
                   retry_queue=queue, retry_max=retry_max,
                   hdhaven_confirm=None)


async def _do_hdhaven_direct(request: Request, raw_input: str,
                             confirm: bool = False) -> tuple[str, str, dict | None]:
    """HDHaven 直达转存；返回 (status, message, confirm_ctx)。"""
    from ..hdhaven_direct import trigger_archive_for_pan
    from .engine.links import parse_hdhaven_targets

    targets = parse_hdhaven_targets(raw_input)
    if not targets:
        return "failed", "未识别到 HDHaven 资源", None
    rt = _runtime(request)
    service = getattr(rt, "hdhaven_direct", None) if rt is not None else None
    if service is None:
        return "failed", "HDHaven 直达转存未就绪", None
    result = await _call(request, service.execute(
        targets[0], confirm=confirm, source="web_hdhaven_direct",
        notify=True), timeout=300.0)
    status = str(getattr(result, "status", "") or "")
    title = str(getattr(result, "title", "") or targets[0].title_hint or "该资源")
    pan = str(getattr(result, "pan", "") or "")
    if status == "needs_confirm":
        ctx = {
            "input": raw_input, "title": title,
            "pan_label": PAN_LABELS.get(pan, pan or "网盘"),
            "points_cost": int(getattr(result, "points_cost", 0) or 0),
            "points_balance": getattr(result, "points_balance", None),
            "size_text": str(getattr(result, "size_text", "") or ""),
        }
        return status, str(getattr(result, "message", "") or ""), ctx
    if status in ("ok", "exists"):
        coordinator = getattr(request.app.state, "archive_trigger", None)
        archive_text = await trigger_archive_for_pan(
            _db(request), coordinator, pan, source="web_hdhaven_direct")
        cost = int(getattr(result, "points_cost", 0) or 0)
        if status == "exists":
            msg = f"《{title}》已转存过，不重复转存。{archive_text}"
        else:
            msg = (f"《{title}》已转存到{PAN_LABELS.get(pan, pan)}"
                   f"（积分消耗 {cost}）。{archive_text}")
        return status, msg[:500], None
    return status or "failed", str(getattr(result, "message", "") or "转存失败")[:300], None


async def _do_re0_direct(request: Request, raw_input: str,
                         confirm: bool = False) -> tuple[str, str, dict | None]:
    """影巢直达转存；返回 (status, message, confirm_ctx)。"""
    from ..hdhaven_direct import trigger_archive_for_pan
    from .engine.links import parse_re0_targets

    targets = parse_re0_targets(raw_input)
    if not targets:
        return "failed", "未识别到影巢资源", None
    rt = _runtime(request)
    service = getattr(rt, "re0_direct", None) if rt is not None else None
    if service is None:
        return "failed", "影巢直达转存未就绪", None
    result = await _call(request, service.execute(
        targets[0], confirm=confirm, source="web_re0_direct",
        notify=True), timeout=300.0)
    status = str(getattr(result, "status", "") or "")
    title = str(getattr(result, "title", "") or targets[0].title_hint or "该资源")
    pan = str(getattr(result, "pan", "") or "")
    if status == "needs_confirm":
        ctx = {
            "input": raw_input, "title": title, "service_label": "影巢",
            "pan_label": PAN_LABELS.get(pan, pan or "网盘"),
            "points_cost": int(getattr(result, "points_cost", 0) or 0),
            "points_balance": getattr(result, "points_balance", None),
            "size_text": str(getattr(result, "size_text", "") or ""),
        }
        return status, str(getattr(result, "message", "") or ""), ctx
    if status in ("ok", "exists"):
        coordinator = getattr(request.app.state, "archive_trigger", None)
        archive_text = await trigger_archive_for_pan(
            _db(request), coordinator, pan, source="web_re0_direct")
        cost = int(getattr(result, "points_cost", 0) or 0)
        if status == "exists":
            msg = f"《{title}》已转存过，不重复转存。{archive_text}"
        else:
            msg = (f"《{title}》已转存到{PAN_LABELS.get(pan, pan)}"
                   f"（积分消耗 {cost}）。{archive_text}")
        return status, msg[:500], None
    return status or "failed", str(getattr(result, "message", "") or "转存失败")[:300], None


@router.post("/transfers/retry-queue/run")
async def transfers_retry_queue_run(request: Request):
    try:
        msg = await _run_job(request, "retry")
    except Exception as exc:
        return _redirect("/tesee/transfers", err=f"重试队列处理失败：{str(exc)[:200]}")
    return _redirect("/tesee/transfers", msg=msg)


async def _do_transfer(request: Request, url: str, pan: str, target_dir: str,
                       source: str = "manual", unlock_id: Any = None) -> tuple[bool, str]:
    rt = _runtime(request)
    engine = getattr(rt, "transfer_engine", None) if rt is not None else None
    if engine is None or not callable(getattr(engine, "transfer_link", None)):
        return False, "转存引擎未就绪"
    result = await _call(request, engine.transfer_link(
        url, target_pan=pan, target_dir=target_dir or None,
        source=source, unlock_id=unlock_id), timeout=180.0)
    if isinstance(result, dict):
        ok = _truthy(result.get("ok"))
        msg = str(result.get("detail") or result.get("error") or result.get("status") or "")
    else:
        ok = _truthy(getattr(result, "ok", False))
        msg = str(getattr(result, "detail", "") or getattr(result, "error", "")
                  or getattr(result, "status", "") or "")
    if not msg:
        msg = "转存成功" if ok else "转存失败"
    return ok, msg[:300]


@router.post("/transfers/manual")
async def transfers_manual(request: Request, url: str = Form(""),
                           pan: str = Form("guangya"), target_dir: str = Form(""),
                           hdhaven_confirm: str = Form("")):
    url = (url or "").strip()
    pan = PAN_ALIASES.get((pan or "guangya").lower(), "guangya")
    if not url:
        return _redirect("/tesee/transfers", err="请填写分享链接")
    # 影巢链接走直达解锁转存
    from .engine.links import parse_hdhaven_targets, parse_re0_targets, parse_share_links

    if parse_re0_targets(url) and not parse_share_links(url):
        try:
            status, msg, ctx = await _do_re0_direct(
                request, url, confirm=_truthy(hdhaven_confirm))
        except Exception as exc:
            status, msg, ctx = "failed", f"转存失败：{str(exc)[:200]}", None
        if status == "needs_confirm" and ctx is not None:
            rows = [_enrich_transfer(t.to_dict())
                    for t in models.list_transfers(_db(request), limit=200)]
            retry_max = _sget_int(_settings(request), "transfer_retry_max", 3)
            return _render(request, "tesee_transfers.html", transfers=rows,
                           pan="", status="", pans=PANS, pan_labels=PAN_LABELS,
                           retry_queue=[], retry_max=retry_max,
                           hdhaven_confirm=ctx)
        ok = status in ("ok", "exists")
        _log_event(request, "INFO" if ok else "ERROR", f"影巢直达转存：{msg}")
        return _redirect("/tesee/transfers", msg=msg) if ok else _redirect("/tesee/transfers", err=msg)
    # HDHaven 链接/帖子文本走直达解锁转存
    if parse_hdhaven_targets(url) and not parse_share_links(url):
        try:
            status, msg, ctx = await _do_hdhaven_direct(
                request, url, confirm=_truthy(hdhaven_confirm))
        except Exception as exc:
            status, msg, ctx = "failed", f"转存失败：{str(exc)[:200]}", None
        if status == "needs_confirm" and ctx is not None:
            rows = [_enrich_transfer(t.to_dict())
                    for t in models.list_transfers(_db(request), limit=200)]
            retry_max = _sget_int(_settings(request), "transfer_retry_max", 3)
            return _render(request, "tesee_transfers.html", transfers=rows,
                           pan="", status="", pans=PANS, pan_labels=PAN_LABELS,
                           retry_queue=[], retry_max=retry_max,
                           hdhaven_confirm=ctx)
        ok = status in ("ok", "exists")
        _log_event(request, "INFO" if ok else "ERROR", f"HDHaven 直达转存：{msg}")
        return _redirect("/tesee/transfers", msg=msg) if ok else _redirect("/tesee/transfers", err=msg)
    try:
        ok, msg = await _do_transfer(request, url, pan, (target_dir or "").strip())
    except Exception as exc:
        ok, msg = False, f"转存失败：{str(exc)[:200]}"
    _log_event(request, "INFO" if ok else "ERROR", f"手动转存（{PAN_LABELS.get(pan, pan)}）：{msg}")
    return _redirect("/tesee/transfers", msg=msg) if ok else _redirect("/tesee/transfers", err=msg)


@router.post("/transfers/{transfer_id:int}/retry")
async def transfer_retry(request: Request, transfer_id: int):
    row = _db(request).query_one("SELECT * FROM tesee_transfers WHERE id=?", (transfer_id,))
    if not row:
        return _redirect("/tesee/transfers", err="转存记录不存在")
    # 优先走引擎重试（同行更新 retry_count，凭 unlock_log 幂等不重复解锁）
    rt = _runtime(request)
    engine = getattr(rt, "transfer_engine", None) if rt is not None else None
    if engine is not None and callable(getattr(engine, "retry_transfer", None)):
        try:
            result = await _call(request, engine.retry_transfer(transfer_id, force=True), timeout=180.0)
        except Exception as exc:
            return _redirect("/tesee/transfers", err=f"重试失败：{str(exc)[:200]}")
        if isinstance(result, dict):
            ok = _truthy(result.get("ok"))
            msg = str(result.get("detail") or result.get("error") or result.get("status") or "")
        else:
            ok = _truthy(getattr(result, "ok", False)) or str(
                getattr(result, "status", "") or "") in ("ok", "exists")
            msg = str(getattr(result, "detail", "") or getattr(result, "error", "")
                      or getattr(result, "status", "") or "")
        msg = (msg or ("重试成功" if ok else "重试失败"))[:300]
        return _redirect("/tesee/transfers", msg=msg) if ok else _redirect("/tesee/transfers", err=msg)
    pan = PAN_ALIASES.get(str(row.get("pan") or "guangya").lower(), "guangya")
    try:
        ok, msg = await _do_transfer(
            request, str(row.get("share_url") or ""), pan,
            str(row.get("target_dir") or ""), source="retry",
            unlock_id=row.get("unlock_id"))
    except Exception as exc:
        ok, msg = False, f"重试失败：{str(exc)[:200]}"
    return _redirect("/tesee/transfers", msg=msg) if ok else _redirect("/tesee/transfers", err=msg)


@router.get("/checkins")
async def checkins_page(request: Request):
    db = _db(request)
    today = date.today().isoformat()
    checkins = [c.to_dict() for c in models.list_checkins(db, limit=100)]
    today_rows = [c for c in checkins if str(c.get("day") or "")[:10] == today]
    # 今日区每站只一张状态卡：取当日最新一条记录合并展示，
    # 全部记录在下方「签到记录」区，不与状态卡混排重复
    today_by_site: dict[str, dict] = {}
    for row in today_rows:
        site_key = str(row.get("site") or "")
        if not site_key:
            continue
        current = today_by_site.get(site_key)
        # list_checkins 按 id 倒序：默认取最新一条；当日有成功记录时以成功为准
        if current is None or (row.get("ok") and not current.get("ok")):
            today_by_site[site_key] = row
    p115_today = today_by_site.get("p115")
    re0_today = today_by_site.get("re0")
    task = models.get_task(db, "checkin")
    settings = _settings(request)
    checkin_time = format_checkin_hhmm(settings)
    pt_sites: list[dict] = []
    try:
        from app.pt import models as pt_models

        sites = pt_models.list_sites(db, settings)
        cmap = pt_models.checkin_status_map(db, [int(s["id"]) for s in sites])
        for site in sites:
            entry = cmap.get(int(site["id"])) or {}
            site["checkin_today"] = entry.get("today")
            site["checkin_latest"] = entry.get("latest")
        pt_sites = sites
    except Exception:
        logging.getLogger(__name__).exception("PT 签到状态读取失败")
        pt_sites = []
    # 云盘四站状态卡（每站一张）：徽标/积分/文案合并自当日最新结果
    re0_bound = bool(_sget(settings, "re0_username", "")
                     and _sget_secret(settings, "re0_password"))
    cloud_sites = []
    for site_key, label in (("jying", "聚影"), ("hdhaven", "HDHaven"),
                            ("re0", "影巢"), ("p115", "115")):
        row = today_by_site.get(site_key)
        badge, badge_cls = "今日未签到", "pill-muted"
        hint, hint_href, can_run = "", "", True
        if site_key == "p115" and not _sget_bool(settings, "p115_checkin_enabled", True):
            badge, can_run = "已关闭", False
            hint, hint_href = "在追更设置开启", "/tesee/subs/settings"
        elif site_key == "re0" and not re0_bound:
            badge, can_run = "未绑定", False
            hint, hint_href = "在追更设置绑定影巢账号", "/tesee/subs/settings#re0"
        elif site_key == "re0" and not _sget_bool(settings, "re0_checkin_enabled", True):
            badge, can_run = "已关闭", False
            hint, hint_href = "在追更设置开启", "/tesee/subs/settings#re0"
        elif row and row.get("ok"):
            badge, badge_cls = "今日已签到", "pill-ok"
        elif row and "登录" in str(row.get("message") or ""):
            badge, badge_cls = "登录失效", "pill-err"
        elif row:
            badge, badge_cls = "签到失败", "pill-err"
        run_action = {"p115": "/tesee/checkins/p115",
                      "re0": "/tesee/checkins/re0"}.get(
                          site_key, f"/tesee/checkins/site/{site_key}")
        cloud_sites.append({
            "site": site_key, "label": label, "today": row,
            "badge": badge, "badge_cls": badge_cls,
            "hint": hint, "hint_href": hint_href,
            "can_run": can_run, "run_action": run_action,
            "points_unit": "枫叶" if site_key == "p115" else "积分",
            "total_label": "余额" if site_key == "p115" else "总积分",
        })
    def _next_daily(hhmm: tuple[int, int]) -> str:
        from datetime import datetime, timedelta

        now = datetime.now()
        nxt = now.replace(hour=hhmm[0], minute=hhmm[1], second=0, microsecond=0)
        if nxt <= now:
            nxt += timedelta(days=1)
        return nxt.strftime("%Y-%m-%d %H:%M:%S")

    return _render(request, "tesee_checkins.html", checkins=checkins,
                   cloud_sites=cloud_sites,
                   checkin_next_run=_next_daily(effective_checkin_hhmm(settings)),
                   pt_next_run=_next_daily(effective_pt_checkin_hhmm(settings)),
                   today_rows=today_rows, task=task.to_dict() if task else None,
                   checkin_time=checkin_time,
                   checkin_enabled=_sget_bool(settings, "checkin_enabled", True),
                   p115_today=p115_today,
                   p115_checkin_enabled=_sget_bool(settings, "p115_checkin_enabled", True),
                   re0_today=re0_today,
                   re0_checkin_enabled=_sget_bool(settings, "re0_checkin_enabled", True),
                   re0_bound=bool(_sget(settings, "re0_username", "") and _sget_secret(settings, "re0_password")),
                   site_labels={"jying": "聚影", "hdhaven": "HDHaven", "re0": "影巢", "p115": "115"},
                   pt_sites=pt_sites,
                   pt_checkin_time=format_pt_checkin_hhmm(settings),
                   pt_task=(lambda t: t.to_dict() if t else None)(
                       models.get_task(db, "pt_checkin")),
                   pt_checkin_enabled=_sget_bool(settings, "pt_checkin_enabled", True))


@router.post("/checkins/checkin-time")
async def checkins_save_checkin_time(request: Request):
    """签到页保存云盘源每日签到时间（checkin_time）；调度 30 秒内感知。"""
    form = await request.form()
    settings = _settings(request)
    parsed = parse_hhmm(str(form.get("checkin_time") or "").strip())
    if parsed is None:
        return _redirect("/tesee/checkins", err="签到时间格式应为 HH:MM（00:00–23:59）")
    hh, mm = parsed
    _sset(settings, "checkin_hour", str(hh))
    _sset(settings, "checkin_minute", str(mm))
    _sset(settings, "checkin_time", f"{hh:02d}:{mm:02d}")
    _log_event(request, "INFO", f"每日签到时间已改为 {hh:02d}:{mm:02d}")
    return _redirect("/tesee/checkins",
                     msg=f"每日签到时间已保存：{hh:02d}:{mm:02d}（约 30 秒内生效）")


@router.post("/checkins/pt-checkin-time")
async def checkins_save_pt_checkin_time(request: Request):
    """签到页保存 PT 每日签到时间（pt_checkin_time，与 PT 设置同一键）。"""
    form = await request.form()
    settings = _settings(request)
    parsed = parse_hhmm(str(form.get("pt_checkin_time") or "").strip())
    if parsed is None:
        return _redirect("/tesee/checkins", err="PT 签到时间格式应为 HH:MM（00:00–23:59）")
    hh, mm = parsed
    _sset(settings, "pt_checkin_time", f"{hh:02d}:{mm:02d}")
    _log_event(request, "INFO", f"PT 签到时间已改为 {hh:02d}:{mm:02d}")
    return _redirect("/tesee/checkins",
                     msg=f"PT 签到时间已保存：{hh:02d}:{mm:02d}（约 30 秒内生效）")


@router.post("/checkins/p115")
async def checkins_p115(request: Request):
    try:
        outcome = await _runtime(request).checkin_engine.checkin_site("p115", force=True)
    except Exception as exc:
        return _redirect("/tesee/checkins", err=f"115 签到失败：{str(exc)[:200]}")
    if outcome.get("skipped") and not outcome.get("ok"):
        return _redirect("/tesee/checkins", err="115 自动签到未开启（设置中心可开启）")
    if outcome.get("ok"):
        extra = ""
        if outcome.get("points") is not None:
            extra += f"，获得 {outcome['points']} 枫叶"
        if outcome.get("total") is not None:
            extra += f"，余额 {outcome['total']}"
        return _redirect("/tesee/checkins", msg=f"115 {outcome.get('message') or '签到成功'}{extra}")
    return _redirect(
        "/tesee/checkins",
        err=f"115 签到失败：{str(outcome.get('message') or '')[:200]}")


@router.post("/checkins/re0")
async def checkins_re0(request: Request):
    try:
        outcome = await _runtime(request).checkin_engine.checkin_site("re0", force=True)
    except Exception as exc:
        return _redirect("/tesee/checkins", err=f"影巢签到失败：{str(exc)[:200]}")
    if outcome.get("skipped") and not outcome.get("ok"):
        return _redirect("/tesee/checkins", err=str(outcome.get("message") or "影巢自动签到未开启"))
    if outcome.get("ok"):
        extra = ""
        if outcome.get("points") is not None:
            extra += f"，获得 {outcome['points']} 积分"
        if outcome.get("total") is not None:
            extra += f"，总积分 {outcome['total']}"
        return _redirect("/tesee/checkins", msg=f"影巢 {outcome.get('message') or '签到成功'}{extra}")
    return _redirect(
        "/tesee/checkins",
        err=f"影巢签到失败：{str(outcome.get('message') or '')[:200]}")


@router.post("/checkins/site/{site}")
async def checkins_site(request: Request, site: str):
    """聚影 / HDHaven 单站立即签到（状态卡按钮；当日幂等由引擎闸门保证）。"""
    labels = {"jying": "聚影", "hdhaven": "HDHaven"}
    if site not in labels:
        return _redirect("/tesee/checkins", err="未知签到站点")
    label = labels[site]
    try:
        outcome = await _runtime(request).checkin_engine.checkin_site(site, force=True)
    except Exception as exc:
        return _redirect("/tesee/checkins", err=f"{label}签到失败：{str(exc)[:200]}")
    if outcome.get("ok"):
        extra = ""
        if outcome.get("points") is not None:
            extra += f"，获得 {outcome['points']} 积分"
        if outcome.get("total") is not None:
            extra += f"，总积分 {outcome['total']}"
        return _redirect("/tesee/checkins",
                         msg=f"{label} {outcome.get('message') or '签到成功'}{extra}")
    return _redirect(
        "/tesee/checkins",
        err=f"{label}签到失败：{str(outcome.get('message') or '')[:200]}")


@router.post("/checkins/pt/{site_id:int}")
async def checkins_pt_site(request: Request, site_id: int):
    from app.pt import models as pt_models
    from app.pt.web import _checkin_engine

    db = _db(request)
    settings = _settings(request)
    site = pt_models.get_site(db, site_id, settings)
    if site is None:
        return _redirect("/tesee/checkins", err="站点不存在")
    try:
        outcome = await _checkin_engine(request).checkin_site(site, force=True)
    except Exception as exc:
        return _redirect("/tesee/checkins", err=f"站点「{site['name']}」签到失败：{str(exc)[:200]}")
    status = str(outcome.get("status") or "failed")
    if status in ("ok", "already"):
        extra = f"，获得 {outcome['bonus']} 魔力" if outcome.get("bonus") else ""
        streak = outcome.get("streak_days")
        extra += f"，连续 {streak} 天" if streak else ""
        label = "今日已签到" if status == "already" else "签到成功"
        return _redirect("/tesee/checkins", msg=f"站点「{site['name']}」{label}{extra}")
    if status == "needs_login":
        return _redirect("/tesee/checkins", err=f"站点「{site['name']}」登录态失效，请更新 Cookie")
    return _redirect(
        "/tesee/checkins",
        err=f"站点「{site['name']}」签到失败：{str(outcome.get('message') or '')[:200]}")


@router.post("/checkins/pt/run")
async def checkins_pt_run(request: Request):
    from app.pt.web import _checkin_engine

    try:
        summary = await _checkin_engine(request).run_once(force=True)
    except Exception as exc:
        return _redirect("/tesee/checkins", err=f"PT 签到运行失败：{str(exc)[:200]}")
    if summary.get("skipped"):
        return _redirect("/tesee/checkins", err="PT 签到未开启（设置中心可开启）")
    return _redirect(
        "/tesee/checkins",
        msg=f"PT 签到完成：成功 {summary['ok']}，今日已签 {summary['already']}，"
            f"失败 {summary['failed']}")


@router.post("/checkins/run")
async def checkins_run(request: Request):
    try:
        msg = await _run_job(request, "checkin")
    except Exception as exc:
        return _redirect("/tesee/checkins", err=f"签到失败：{str(exc)[:200]}")
    return _redirect("/tesee/checkins", msg=msg)


# ---------------------------------------------------------------------------
# 雷达
# ---------------------------------------------------------------------------

def _clean_channel_name(raw: str) -> str:
    name = (raw or "").strip()
    name = re.sub(r"^https?://t\.me/s/", "", name)
    name = re.sub(r"^https?://t\.me/", "", name)
    return name.lstrip("@").strip("/ ").split("/")[0].split("?")[0]


def _parse_channels(settings: Any) -> list[dict[str, Any]]:
    """与引擎 SubsEngine._radar_channels 相同的解析口径（含空时默认频道）。"""
    raw = _sget(settings, "radar_channels", "")
    channels: list[dict[str, Any]] = []
    if raw.strip():
        parsed: Any = None
        try:
            parsed = json.loads(raw)
        except Exception:
            parsed = [{"name": n.strip()} for n in re.split(r"[,，\n]+", raw) if n.strip()]
        if isinstance(parsed, list):
            for item in parsed:
                if isinstance(item, dict):
                    name = str(item.get("name") or item.get("channel") or "").strip().lstrip("@")
                    if name:
                        channels.append({"name": name, "label": str(item.get("label") or name),
                                         "enabled": _truthy(item.get("enabled", True))})
                elif isinstance(item, str) and item.strip():
                    channels.append({"name": item.strip().lstrip("@"), "label": item.strip(),
                                     "enabled": True})
    if not channels:
        channels = [{"name": "hdhavenpd", "label": "hdhavenpd", "enabled": True}]
    return channels


def _channels_with_state(request: Request) -> list[dict[str, Any]]:
    channels = _parse_channels(_settings(request))
    try:
        state = {str(r.get("channel")): r for r in models.list_radar_state(_db(request))}
    except Exception:
        state = {}
    for ch in channels:
        st = state.get(ch["name"]) or {}
        ch["last_id"] = _to_int(st.get("last_id"), 0) or 0
        ch["updated"] = str(st.get("updated") or "")
    return channels


def _save_channels(request: Request, channels: list[dict[str, Any]]) -> None:
    clean = [{"name": c["name"], "label": c.get("label") or c["name"],
              "enabled": 1 if c.get("enabled", True) else 0} for c in channels]
    _sset(_settings(request), "radar_channels", json.dumps(clean, ensure_ascii=False))
    try:
        existing = {str(r.get("channel")) for r in models.list_radar_state(_db(request))}
        for c in clean:
            if c["name"] not in existing:
                models.set_radar_last_id(_db(request), c["name"], 0)
    except Exception:
        logger.exception("雷达频道状态初始化失败")


@router.get("/radar")
async def radar_page(request: Request):
    task = models.get_task(_db(request), "radar")
    return _render(request, "tesee_radar.html", channels=_channels_with_state(request),
                   task=task.to_dict() if task else None)


@router.post("/radar/channels")
async def radar_channel_add(request: Request, name: str = Form(""), label: str = Form("")):
    name = _clean_channel_name(name)
    label = (label or name).strip() or name
    if not CHANNEL_RE.match(name):
        return _redirect("/tesee/radar", err="频道名不合法（应为 t.me/<频道名> 中的英文名）")
    channels = _parse_channels(_settings(request))
    if any(c["name"] == name for c in channels):
        return _redirect("/tesee/radar", err=f"频道 {name} 已存在")
    channels.append({"name": name, "label": label, "enabled": True})
    _save_channels(request, channels)
    return _redirect("/tesee/radar", msg=f"频道「{label}」已添加")


@router.post("/radar/channels/{name}/toggle")
async def radar_channel_toggle(request: Request, name: str):
    channels = _parse_channels(_settings(request))
    for c in channels:
        if c["name"] == name:
            c["enabled"] = not c.get("enabled", True)
    _save_channels(request, channels)
    return _redirect("/tesee/radar", msg="频道状态已更新")


@router.post("/radar/channels/{name}/delete")
async def radar_channel_delete(request: Request, name: str):
    channels = [c for c in _parse_channels(_settings(request)) if c["name"] != name]
    _save_channels(request, channels)
    try:
        _db(request).execute("DELETE FROM tesee_radar_state WHERE channel=?", (name,))
    except Exception:
        logger.exception("删除雷达状态失败")
    return _redirect("/tesee/radar", msg="频道已删除")


@router.post("/radar/run")
async def radar_run(request: Request):
    try:
        msg = await _run_job(request, "radar")
    except Exception as exc:
        return _redirect("/tesee/radar", err=f"雷达扫描失败：{str(exc)[:200]}")
    return _redirect("/tesee/radar", msg=msg)


# ---------------------------------------------------------------------------
# 手动触发 / 日志
# ---------------------------------------------------------------------------

@router.post("/jobs/{name}/run")
async def job_run(request: Request, name: str):
    if name not in JOB_MAP:
        return _redirect("/tesee/subs", err=f"未知任务 {name}")
    try:
        msg = await _run_job(request, name)
    except Exception as exc:
        _log_event(request, "ERROR", f"手动触发任务 {name} 失败：{str(exc)[:200]}")
        return _redirect(JOB_PAGES[name], err=f"{JOB_LABELS[name]}失败：{str(exc)[:200]}")
    _log_event(request, "INFO", f"手动触发任务 {name}：{msg}")
    return _redirect(JOB_PAGES[name], msg=msg)


@router.get("/logs")
async def logs_page(request: Request):
    level = (request.query_params.get("level") or "").upper()
    rows = []
    for log in models.list_logs(_db(request), limit=200, level=level or None):
        d = log.to_dict()
        d["badge"] = {"ERROR": "err", "WARNING": "warn", "INFO": "muted", "DEBUG": "muted"}.get(
            str(d.get("level") or "").upper(), "muted")
        rows.append(d)
    return _render(request, "tesee_logs.html", logs=rows, level=level)


# ---------------------------------------------------------------------------
# 账号绑定
# ---------------------------------------------------------------------------

def _qr_svg(content: str) -> str:
    try:
        import io

        import segno

        buf = io.BytesIO()
        segno.make(content, error="m").save(buf, kind="svg", scale=6, border=2)
        svg = buf.getvalue().decode("utf-8")
        if svg.startswith("<?xml"):
            svg = svg.split("?>", 1)[-1].lstrip()
        return svg
    except Exception:
        logger.exception("二维码 SVG 生成失败")
        from xml.sax.saxutils import escape as _esc

        return ('<svg xmlns="http://www.w3.org/2000/svg" width="220" height="220">'
                '<rect width="220" height="220" fill="#fff"/>'
                f'<text x="10" y="110" font-size="11" fill="#111">{_esc(content[:80])}</text></svg>')


def _qr_normalize(raw: Any) -> dict[str, Any]:
    d: dict[str, Any] = {}
    if isinstance(raw, dict):
        d = dict(raw)
    elif raw is not None:
        for f in ("session_id", "qr_content", "status", "message", "expires_at"):
            if hasattr(raw, f):
                d[f] = getattr(raw, f)
    status = str(d.get("status") or "waiting").lower()
    if status in ("authorized", "confirmed", "done", "ok", "success"):
        status = "done"
    elif status in ("expired", "failed", "error", "cancelled", "canceled"):
        status = "expired"
    elif status in ("scanned",):
        status = "scanned"
    else:
        status = "waiting"
    return {
        "session_id": str(d.get("session_id") or ""),
        "qr_content": str(d.get("qr_content") or d.get("content") or d.get("qr_url") or ""),
        "status": status,
        "message": str(d.get("message") or ""),
        "expires_at": d.get("expires_at") or 0,
    }


async def _qr_start(request: Request, pan: str) -> JSONResponse:
    client = _client(request, pan)
    if client is None or not callable(getattr(client, "start_qr_login", None)):
        return JSONResponse({"ok": False, "error": "扫码登录客户端未就绪"}, status_code=503)
    try:
        raw = await _call(request, client.start_qr_login(), timeout=30.0)
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:300]}, status_code=503)
    session = _qr_normalize(raw)
    if not session["qr_content"]:
        return JSONResponse({"ok": False, "error": session["message"] or "未获取到二维码内容"},
                            status_code=503)
    return JSONResponse({
        "ok": True, "session_id": session["session_id"],
        "qr_svg": _qr_svg(session["qr_content"]), "status": session["status"],
        "message": session["message"] or "等待扫码", "expires_at": session["expires_at"],
    })


async def _qr_poll(request: Request, pan: str) -> JSONResponse:
    client = _client(request, pan)
    if client is None or not callable(getattr(client, "poll_qr_login", None)):
        return JSONResponse({"ok": False, "error": "扫码登录客户端未就绪"}, status_code=503)
    session_id = request.query_params.get("session_id", "")
    try:
        raw = await _call(request, client.poll_qr_login(session_id), timeout=30.0)
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:300]}, status_code=503)
    session = _qr_normalize(raw)
    if session["status"] == "done":
        _log_event(request, "INFO", f"{PAN_LABELS.get(pan, pan)} 扫码登录成功")
    return JSONResponse({"ok": True, "status": session["status"],
                         "message": session["message"] or "等待扫码"})


async def _sms_send(request: Request, pan: str) -> JSONResponse:
    data = await _payload(request)
    phone = str(data.get("phone") or "").strip()
    if not phone:
        return JSONResponse({"ok": False, "error": "请填写手机号"}, status_code=400)
    client = _client(request, pan)
    if client is None or not callable(getattr(client, "send_sms_code", None)):
        return JSONResponse({"ok": False, "error": "短信登录客户端未就绪"}, status_code=503)
    try:
        raw = await _call(request, client.send_sms_code(phone), timeout=30.0)
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:300]}, status_code=503)
    d = raw if isinstance(raw, dict) else {}
    if not d.get("session_id"):
        return JSONResponse({"ok": False, "error": str(d.get("message") or "短信发送失败")},
                            status_code=503)
    return JSONResponse({"ok": True, "session_id": d["session_id"],
                         "message": str(d.get("message") or "验证码已发送")})


async def _sms_login(request: Request, pan: str) -> JSONResponse:
    data = await _payload(request)
    session_id = str(data.get("session_id") or "").strip()
    code = str(data.get("code") or "").strip()
    if not session_id or not code:
        return JSONResponse({"ok": False, "error": "请先发送验证码并填写验证码"}, status_code=400)
    client = _client(request, pan)
    if client is None or not callable(getattr(client, "login_sms", None)):
        return JSONResponse({"ok": False, "error": "短信登录客户端未就绪"}, status_code=503)
    try:
        raw = await _call(request, client.login_sms(session_id, code), timeout=30.0)
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:300]}, status_code=503)
    if isinstance(raw, dict):
        ok = _truthy(raw.get("ok", True))
        msg = str(raw.get("message") or ("登录成功" if ok else "登录失败"))
    else:
        ok, msg = True, "登录成功"
    if ok:
        _log_event(request, "INFO", f"{PAN_LABELS.get(pan, pan)} 短信登录成功")
    return JSONResponse({"ok": ok, "message": msg})


@router.get("/accounts")
async def accounts_page(request: Request):
    """旧账号绑定页：已统一归置到设置中心网盘分组，303 跳转。

    登录动作端点（/tesee/accounts/{pan}/qr/*、/sms/*、/test、保存与登录）
    保留不变，设置中心直接复用；旧 POST 的重定向仍指向本路径并经此跳转。
    """
    return _redirect_settings_anchor(request, "pan-accounts")


@router.post("/accounts/{service}/test")
async def accounts_test(request: Request, service: str):
    service = PAN_ALIASES.get(service.lower(), service.lower())
    if service == "p115":
        st = _p115_status(request)
        return JSONResponse({"ok": st["ok"], "status": st, "message": st["message"]})
    if service not in ("guangya", "p123", "hdhaven", "jying", "re0"):
        return JSONResponse({"ok": False, "error": f"未知服务 {service}"}, status_code=400)
    st = await _client_status(request, service, timeout=25.0 if service == "re0" else 10.0)
    if st["ok"] and service in ("guangya", "p123"):
        # 探活成功回写最近验证时间，供账号中心/状态接口同源展示
        from datetime import datetime, timezone

        _sset(_settings(request), f"{service}_verified_at",
              datetime.now(timezone.utc).isoformat(timespec="seconds"))
    return JSONResponse({"ok": st["ok"], "status": st, "message": st["message"] or st["label"]})


@router.post("/accounts/guangya/qr/start")
async def guangya_qr_start(request: Request):
    return await _qr_start(request, "guangya")


@router.get("/accounts/guangya/qr/poll")
async def guangya_qr_poll(request: Request):
    return await _qr_poll(request, "guangya")


@router.post("/accounts/guangya/sms/send")
async def guangya_sms_send(request: Request):
    return await _sms_send(request, "guangya")


@router.post("/accounts/guangya/sms/login")
async def guangya_sms_login(request: Request):
    return await _sms_login(request, "guangya")


@router.post("/accounts/guangya/token")
async def guangya_token_save(request: Request, guangya_refresh_token: str = Form(""),
                             guangya_access_token: str = Form("")):
    settings = _settings(request)
    if guangya_refresh_token.strip():
        _sset_secret(settings, "guangya_refresh_token", guangya_refresh_token.strip())
    if guangya_access_token.strip():
        _sset_secret(settings, "guangya_token", guangya_access_token.strip())
    return _redirect("/tesee/accounts", msg="光鸭令牌已保存，可点「测试连接」确认")


@router.post("/accounts/p123/qr/start")
async def p123_qr_start(request: Request):
    return await _qr_start(request, "p123")


@router.get("/accounts/p123/qr/poll")
async def p123_qr_poll(request: Request):
    return await _qr_poll(request, "p123")


@router.post("/accounts/p123/sms/send")
async def p123_sms_send(request: Request):
    return await _sms_send(request, "p123")


@router.post("/accounts/p123/sms/login")
async def p123_sms_login(request: Request):
    return await _sms_login(request, "p123")


@router.post("/accounts/p123/save")
async def p123_save(request: Request, p123_username: str = Form(""),
                    p123_password: str = Form(""), p123_token: str = Form("")):
    settings = _settings(request)
    _sset(settings, "p123_username", (p123_username or "").strip())
    if p123_password:
        _sset_secret(settings, "p123_password", p123_password)
    if p123_token.strip():
        _sset_secret(settings, "p123_token", p123_token.strip())
    return _redirect("/tesee/accounts", msg="123 账号已保存")


@router.post("/accounts/p123/password-login")
async def p123_password_login(request: Request):
    data = await _payload(request)
    settings = _settings(request)
    username = str(data.get("username") or data.get("p123_username") or "").strip()
    password = str(data.get("password") or data.get("p123_password") or "")
    if not username:
        username = _sget(settings, "p123_username", "")
    if not password:
        password = _sget_secret(settings, "p123_password")
    if not username or not password:
        return JSONResponse({"ok": False, "error": "请填写 123 账号与密码"}, status_code=400)
    _sset(settings, "p123_username", username)
    _sset_secret(settings, "p123_password", password)
    client = _client(request, "p123")
    if client is None or not callable(getattr(client, "login_password", None)):
        return JSONResponse({"ok": False, "error": "123 客户端未就绪"}, status_code=503)
    try:
        await _call(request, client.login_password(username, password), timeout=30.0)
    except Exception as exc:
        return JSONResponse({"ok": False, "error": str(exc)[:300]}, status_code=503)
    _log_event(request, "INFO", "123 账号密码登录成功")
    return JSONResponse({"ok": True, "message": "123 账号登录成功"})


@router.post("/accounts/hdhaven/save")
async def hdhaven_save(request: Request, hdhaven_app_id: str = Form(""),
                       hdhaven_app_key: str = Form(""), hdhaven_access_token: str = Form(""),
                       hdhaven_api_base: str = Form(""), hdhaven_daily_max: str = Form("")):
    settings = _settings(request)
    _sset(settings, "hdhaven_app_id", (hdhaven_app_id or "").strip())
    if hdhaven_api_base.strip():
        _sset(settings, "hdhaven_api_base", hdhaven_api_base.strip())
    daily = _to_int(hdhaven_daily_max)
    if daily is not None and daily > 0:
        _sset(settings, "hdhaven_daily_max", str(daily))
    if hdhaven_app_key.strip():
        _sset_secret(settings, "hdhaven_app_key", hdhaven_app_key.strip())
    if hdhaven_access_token.strip():
        _sset_secret(settings, "hdhaven_access_token", hdhaven_access_token.strip())
    return _redirect("/tesee/accounts", msg="HDHaven 应用设置已保存")


@router.post("/accounts/jying/save")
async def jying_save(request: Request, jying_username: str = Form(""),
                     jying_password: str = Form(""), jying_token: str = Form("")):
    settings = _settings(request)
    _sset(settings, "jying_username", (jying_username or "").strip())
    if jying_password:
        _sset_secret(settings, "jying_password", jying_password)
    if jying_token.strip():
        _sset_secret(settings, "jying_token", jying_token.strip())
    return _redirect("/tesee/accounts", msg="聚影账号已保存")


@router.post("/accounts/jying/login")
async def jying_login(request: Request):
    client = _client(request, "jying")
    if client is None or not callable(getattr(client, "login", None)):
        return _redirect("/tesee/accounts", err="聚影客户端未就绪")
    try:
        await _call(request, client.login(), timeout=30.0)
    except Exception as exc:
        return _redirect("/tesee/accounts", err=f"聚影登录失败：{str(exc)[:200]}")
    _log_event(request, "INFO", "聚影登录成功")
    return _redirect("/tesee/accounts", msg="聚影登录成功")


# ---------------------------------------------------------------------------
# HDHaven OAuth（根路径回调）
# ---------------------------------------------------------------------------

@oauth_router.get("/oauth/hdhaven/start")
async def hdhaven_oauth_start(request: Request):
    client = _client(request, "hdhaven")
    if client is None or not callable(getattr(client, "start_oauth", None)):
        return _redirect("/tesee/accounts", err="HDHaven 客户端不可用")
    redirect_uri = str(request.base_url).rstrip("/") + "/oauth/hdhaven/callback"
    try:
        url = client.start_oauth(redirect_uri)
        if inspect.isawaitable(url):
            url = await url
    except Exception as exc:
        return _redirect("/tesee/accounts", err=str(exc)[:200])
    return RedirectResponse(str(url), status_code=303)


@oauth_router.get("/oauth/hdhaven/callback")
async def hdhaven_oauth_callback(request: Request, code: str = "", state: str = "",
                                 error: str = ""):
    if error:
        return _redirect("/tesee/accounts", err=f"HDHaven 授权被拒绝：{error[:120]}")
    client = _client(request, "hdhaven")
    if client is None or not callable(getattr(client, "complete_oauth", None)):
        return _redirect("/tesee/accounts", err="HDHaven 客户端不可用")
    redirect_uri = str(request.base_url).rstrip("/") + "/oauth/hdhaven/callback"
    try:
        prof = await _call(request, client.complete_oauth(code, state, redirect_uri), timeout=30.0)
    except Exception as exc:
        return _redirect("/tesee/accounts", err=f"HDHaven 绑定失败：{str(exc)[:200]}")
    _log_event(request, "INFO", "HDHaven 已绑定")
    name = ""
    if isinstance(prof, dict):
        name = str(prof.get("nickname") or prof.get("id") or "")
    return _redirect("/tesee/accounts", msg=f"HDHaven 绑定成功{('（' + name + '）') if name else ''}")


# ---------------------------------------------------------------------------
# 追更设置
# ---------------------------------------------------------------------------

def _interval_minutes(settings: Any, *keys: str, default_sec: int) -> int:
    for k in keys:
        v = _sget_int(settings, k, 0)
        if v > 0:
            return max(1, v // 60)
    return max(1, default_sec // 60)


def _settings_view(request: Request) -> dict[str, Any]:
    settings = _settings(request)
    s: dict[str, Any] = {
        "auto_unlock": _sget_bool(settings, "auto_unlock", False),
        "unlock_daily_max": _sget_int(settings, "unlock_daily_max", 0),
        "unlock_max_per_run": _sget_int(settings, "unlock_max_per_run", 3),
        "unlock_max_points_per_item": _sget_int(settings, "unlock_max_points_per_item", 0),
        "unlock_min_balance_reserve": _sget_int(settings, "unlock_min_balance_reserve", 0),
        "subs_interval_minutes": _interval_minutes(
            settings, "subs_poll_interval_sec", "subs_interval_sec", default_sec=1800),
        "radar_interval_minutes": _interval_minutes(
            settings, "radar_poll_interval_sec", "radar_interval_sec", default_sec=1200),
        "checkin_time": format_checkin_hhmm(settings),
        "checkin_enabled": _sget_bool(settings, "checkin_enabled", True),
        "tesee_scheduler_enabled": _sget_bool(settings, "tesee_scheduler_enabled", True),
        "guangya_target_dir": _sget(settings, "guangya_target_dir", "来自：分享"),
        "guangya_offline_dir": _sget(settings, "guangya_offline_dir", "来自：离线"),
        "p115_target_dir": _sget(settings, "p115_target_dir", "MyHaven"),
        "p115_offline_dir": _sget(settings, "p115_offline_dir", "MyHaven/离线"),
        "p123_target_dir": _sget(settings, "p123_target_dir", "MyHaven"),
        "p123_offline_dir": _sget(settings, "p123_offline_dir", "MyHaven/离线"),
        "transfer_delay_sec": _sget_int(settings, "transfer_delay_sec", 0),
        "p115_offline_daily_max": _sget_int(settings, "p115_offline_daily_max", 10),
        "transfer_retry_max": _sget_int(settings, "transfer_retry_max", 3),
        "transfer_retry_base_sec": _sget_int(settings, "transfer_retry_base_sec", 60),
        "candidate_score_weight_resolution": _sget(settings, "candidate_score_weight_resolution", "40"),
        "candidate_score_weight_subtitle": _sget(settings, "candidate_score_weight_subtitle", "20"),
        "candidate_score_weight_size": _sget(settings, "candidate_score_weight_size", "15"),
        "candidate_score_weight_source": _sget(settings, "candidate_score_weight_source", "25"),
        "candidate_source_priority": _sget(settings, "candidate_source_priority", "hdhaven,re0,jying,radar"),
        "daily_briefing_time": _sget(settings, "daily_briefing_time", "09:00") or "09:00",
        "tg_notify_enabled": _sget_bool(settings, "tg_notify_enabled", True),
        "tg_notify_new_candidate": _sget_bool(settings, "tg_notify_new_candidate", True),
        "tg_notify_daily_briefing": _sget_bool(settings, "tg_notify_daily_briefing", True),
        "tg_allowed_user_ids": _sget(settings, "tg_allowed_user_ids", ""),
    }
    s["unlock_paused"] = (not s["auto_unlock"] or s["unlock_daily_max"] <= 0
                          or s["unlock_max_per_run"] <= 0)
    return s


@router.get("/settings")
async def settings_page(request: Request):
    """旧追更设置页：已迁到追更「追更设置」页，303 跳转（保留 msg/err）。

    POST /tesee/settings 保存端点保留兼容（门控语义不变），保存后经此跳转。
    """
    return _redirect("/tesee/subs/settings",
                     msg=request.query_params.get("msg") or None,
                     err=request.query_params.get("err") or None)


@router.post("/settings")
async def settings_save(request: Request):
    form = await request.form()
    settings = _settings(request)

    def _int_field(name: str) -> int | None:
        raw = str(form.get(name) or "").strip()
        if raw == "":
            return None
        v = _to_int(raw)
        return v if v is not None and v >= 0 else -1

    for name in ("unlock_daily_max", "unlock_max_per_run", "unlock_max_points_per_item",
                 "unlock_min_balance_reserve", "transfer_delay_sec", "p115_offline_daily_max",
                 "transfer_retry_max", "transfer_retry_base_sec"):
        v = _int_field(name)
        if v is None:
            continue
        if v < 0:
            return _redirect("/tesee/subs/settings", err=f"{name} 须为非负整数")
        _sset(settings, name, str(v))
    # 与引擎别名键对齐
    per_run = _int_field("unlock_max_per_run")
    if per_run is not None and per_run >= 0:
        _sset(settings, "unlock_per_run_max", str(per_run))

    for minute_key, sec_keys in (
        ("subs_interval_minutes", ("subs_poll_interval_sec", "subs_interval_sec")),
        ("radar_interval_minutes", ("radar_poll_interval_sec", "radar_interval_sec")),
    ):
        minutes = _to_int(form.get(minute_key))
        if minutes is None:
            continue
        if minutes <= 0:
            return _redirect("/tesee/subs/settings", err="调度间隔须为正整数（分钟）")
        for k in sec_keys:
            _sset(settings, k, str(minutes * 60))

    checkin_time = str(form.get("checkin_time") or "").strip()
    if checkin_time:
        m = re.match(r"^(\d{1,2}):(\d{2})$", checkin_time)
        if not m or int(m.group(1)) > 23 or int(m.group(2)) > 59:
            return _redirect("/tesee/subs/settings", err="签到时刻格式应为 HH:MM")
        hh, mm = int(m.group(1)), int(m.group(2))
        _sset(settings, "checkin_hour", str(hh))
        _sset(settings, "checkin_minute", str(mm))
        _sset(settings, "checkin_time", f"{hh:02d}:{mm:02d}")

    for key in ("guangya_target_dir", "guangya_offline_dir", "p115_target_dir",
                "p115_offline_dir", "p123_target_dir", "p123_offline_dir",
                "tg_allowed_user_ids", "candidate_source_priority"):
        if form.get(key) is not None:
            _sset(settings, key, str(form.get(key) or "").strip())

    briefing_time = str(form.get("daily_briefing_time") or "").strip()
    if briefing_time:
        m = re.match(r"^(\d{1,2}):(\d{2})$", briefing_time)
        if not m or int(m.group(1)) > 23 or int(m.group(2)) > 59:
            return _redirect("/tesee/subs/settings", err="简报时刻格式应为 HH:MM")
        _sset(settings, "daily_briefing_time", f"{int(m.group(1)):02d}:{int(m.group(2)):02d}")

    for key in ("candidate_score_weight_resolution", "candidate_score_weight_subtitle",
                "candidate_score_weight_size", "candidate_score_weight_source"):
        raw = str(form.get(key) or "").strip()
        if raw == "":
            continue
        try:
            value = float(raw)
        except ValueError:
            return _redirect("/tesee/subs/settings", err="候选评分权重须为非负数")
        if value < 0:
            return _redirect("/tesee/subs/settings", err="候选评分权重须为非负数")
        _sset(settings, key, str(value))

    # 复选框：未勾选即 0（门控语义：auto_unlock 关或上限为 0 即暂停）
    _sset(settings, "auto_unlock", "1" if form.get("auto_unlock") else "0")
    _sset(settings, "checkin_enabled", "1" if form.get("checkin_enabled") else "0")
    _sset(settings, "tg_notify_enabled", "1" if form.get("tg_notify_enabled") else "0")
    _sset(settings, "tg_notify_new_candidate", "1" if form.get("tg_notify_new_candidate") else "0")
    _sset(settings, "tg_notify_daily_briefing", "1" if form.get("tg_notify_daily_briefing") else "0")
    scheduler_on = "1" if form.get("tesee_scheduler_enabled") else "0"
    _sset(settings, "tesee_scheduler_enabled", scheduler_on)
    _sset(settings, "scheduler_autostart", scheduler_on)

    _log_event(request, "INFO", "追更设置已保存")
    return _redirect("/tesee/subs/settings", msg="追更设置已保存")


@router.post("/settings/tg-test")
async def settings_tg_test(request: Request):
    client = _client(request, "tg")
    if client is None or not callable(getattr(client, "send_message", None)):
        return _redirect("/tesee/subs/settings", err="Telegram 客户端未就绪")
    try:
        await _call(request, client.send_message("Tesee 测试消息：追更通知通道正常。"), timeout=15.0)
    except Exception as exc:
        return _redirect("/tesee/subs/settings", err=f"TG 测试发送失败：{str(exc)[:200]}")
    return _redirect("/tesee/subs/settings", msg="TG 测试消息已发送")
