"""设置中心：全部设置统一归置到 /settings 单页分组。

分组（锚点）：
- #security     账户与安全（管理员用户名 / 改密码）
- #pan-accounts 网盘账号（115 扫码、光鸭短信/扫码、123、积分资源站、聚影）
- #media        媒体服务（TMDB / Emby / AI / OpenSubtitles / 字幕与发现）
- #media-server 媒体服务端（自建）（开关/端口/媒体库/媒体用户/Emby 数据迁移）
- #downloader   下载器（qBittorrent）
- #notify       通知（Telegram 机器人 + 分事件开关）
- #playback     播放（UA 策略 / 直链缓存 / 直链失败通知）
- #subs         订阅（解锁门控 / 每日简报 / 调度间隔 / 转存与评分）
- #system       系统（调度总开关 / 轮询 / 日志级别）

纪律：
- 所有保存走同一 SettingsStore，键名与历史完全一致，不改键名；
- 敏感值用 set_secret 加密落库，页面永不回显明文（密码框只显示「已设置」占位）；
- 门控语义不变：auto_unlock=0 或 unlock_daily_max / unlock_max_per_run 为 0 即暂停；
- 网盘登录动作复用既有端点：115 扫码走 /p115/qr/*，光鸭/123 扫码与短信走
  /tesee/accounts/{pan}/qr/* 与 /sms/*，测试连接走 /tesee/accounts/{svc}/test，
  HDHaven 绑定走 /oauth/hdhaven/start；本模块只新增令牌/账号保存与分组保存端点。
- 旧 POST /settings 与 POST /settings/password 保留兼容（旧表单/旧测试），
  语义与原主应用实现一致，保存后跳回对应分组锚点。
"""

from __future__ import annotations

import asyncio
import inspect
import logging
import re
import secrets
from pathlib import Path
from typing import Any
from urllib.parse import urlencode

from fastapi import APIRouter, Depends, File, Form, Request, UploadFile
from fastapi.responses import JSONResponse, RedirectResponse, Response

from .accounts import drive_account_statuses
from .config import DEFAULT_SETTINGS, audit_source_var, is_sensitive_key
from .notify import TG_EVENT_KEYS, tg_event_enabled, tg_send

logger = logging.getLogger("mymedia.settings_center")


async def _audit_source_dep(request: Request) -> None:
    """把当前请求路径写入审计来源 contextvar（SettingsStore 写审计时读取）。

    须为 async：同步依赖在线程池的上下文副本中执行，set 不会传播到端点。
    """
    audit_source_var.set(request.url.path)


router = APIRouter(dependencies=[Depends(_audit_source_dep)])

SESSION_COOKIE = "mymedia_session"
COOKIE_MAX_AGE = 7 * 24 * 3600
SESSION_SALT = "mymedia-session"

#: TG 分事件开关展示顺序（事件名 -> 中文标签）；键名取 TG_EVENT_KEYS。
TG_EVENT_LABELS = (
    ("archive", "归档完成"),
    ("unlock", "解锁"),
    ("transfer", "转存"),
    ("checkin", "签到"),
    ("fail_302", "直链失败"),
    ("proxy_start", "反代启动"),
    ("new_candidate", "新候选汇总通知"),
    ("daily_briefing", "每日追更简报"),
    ("subtitle", "字幕补全"),
    ("download", "下载归档"),
    ("library_scan", "缺集扫描"),
    ("license", "授权状态"),
)


def _license_status_view(request: Request) -> dict[str, Any]:
    """授权分组状态视图（授权模块未就绪时回空 dict，模板按未激活呈现）。"""
    try:
        from .license import get_license_manager

        manager = get_license_manager(request)
        return manager.status() if manager is not None else {}
    except Exception:
        return {}


def _license_feature_labels() -> dict[str, str]:
    try:
        from .license import FEATURE_LABELS

        return dict(FEATURE_LABELS)
    except Exception:
        return {}

LOG_LEVELS = ("DEBUG", "INFO", "WARNING", "ERROR", "CRITICAL")

# ---------------------------------------------------------------------------
# 密码哈希（与 app.main 同格式：argon2 优先，pbkdf2 兜底；不反向依赖 main）
# ---------------------------------------------------------------------------

try:  # pragma: no cover - 环境差异
    from argon2 import PasswordHasher as _PasswordHasher
    from argon2.exceptions import VerificationError as _Argon2VerificationError

    # OWASP 最低推荐档（与 app.main 一致）：低 CPU 容器下默认参数过慢。
    _ph: Any = _PasswordHasher(memory_cost=19456, time_cost=2, parallelism=1)
except Exception:  # pragma: no cover
    _ph = None
    _Argon2VerificationError = Exception  # type: ignore[assignment]

_PBKDF2_ITER = 260_000


def hash_password(password: str) -> str:
    if _ph is not None:
        return _ph.hash(password)
    import hashlib

    salt = secrets.token_hex(16)
    dk = hashlib.pbkdf2_hmac("sha256", password.encode(), bytes.fromhex(salt), _PBKDF2_ITER)
    return f"pbkdf2${_PBKDF2_ITER}${salt}${dk.hex()}"


def verify_password(password: str, stored: str | None) -> bool:
    if not stored:
        return False
    try:
        if stored.startswith("$argon2"):
            if _ph is None:
                return False
            try:
                return bool(_ph.verify(stored, password))
            except _Argon2VerificationError:
                return False
            except Exception:
                return False
        if stored.startswith("pbkdf2$"):
            import hashlib
            import hmac

            _, iters, salt, hexhash = stored.split("$", 3)
            dk = hashlib.pbkdf2_hmac("sha256", password.encode(), bytes.fromhex(salt), int(iters))
            return hmac.compare_digest(dk.hex(), hexhash)
        return False
    except Exception:
        return False


# ---------------------------------------------------------------------------
# 通用辅助（与主应用同风格）
# ---------------------------------------------------------------------------

def _settings(request: Request) -> Any:
    return request.app.state.settings


def _db(request: Request) -> Any:
    return request.app.state.db


def sget(settings: Any, key: str, default: str = "") -> str:
    try:
        value = settings.get(key, default)
    except TypeError:
        try:
            value = settings.get(key)
        except Exception:
            return default
    except Exception:
        return default
    return default if value is None else str(value)


def sget_secret(settings: Any, key: str) -> str:
    try:
        value = settings.get_secret(key)
    except Exception:
        value = sget(settings, key, "")
    return "" if value is None else str(value)


def sset(settings: Any, key: str, value: Any) -> None:
    try:
        settings.set(key, value)
    except Exception:
        logger.exception("settings.set 失败 key=%s", key)


def sset_secret(settings: Any, key: str, value: str) -> None:
    try:
        settings.set_secret(key, value)
    except Exception:
        try:
            settings.set(key, value)
        except Exception:
            logger.exception("settings.set_secret 失败 key=%s", key)


def sget_int(settings: Any, key: str, default: int = 0) -> int:
    try:
        return int(settings.get_int(key, default))
    except Exception:
        pass
    try:
        return int(float(sget(settings, key, str(default))))
    except Exception:
        return default


def sget_bool(settings: Any, key: str, default: bool = False) -> bool:
    try:
        return bool(settings.get_bool(key, default))
    except Exception:
        raw = sget(settings, key, "").strip().lower()
        if raw in ("1", "true", "yes", "on"):
            return True
        if raw in ("0", "false", "no", "off"):
            return False
        return default


def is_set(settings: Any, key: str) -> bool:
    fn = getattr(settings, "is_set", None)
    if callable(fn):
        try:
            return bool(fn(key))
        except Exception:
            pass
    return bool(sget_secret(settings, key).strip())


def _to_int(value: Any, default: int | None = None) -> int | None:
    try:
        if value is None or (isinstance(value, str) and value.strip() == ""):
            return default
        return int(float(value))
    except Exception:
        return default


def _username(request: Request) -> str:
    return sget(_settings(request), "web_username", "admin") or "admin"


def _redirect_anchor(anchor: str, msg: str | None = None, err: str | None = None,
                     extra: dict[str, str] | None = None) -> RedirectResponse:
    qs: dict[str, str] = dict(extra or {})
    if msg:
        qs["msg"] = msg
    if err:
        qs["err"] = err
    url = "/settings" + (("?" + urlencode(qs)) if qs else "") + f"#{anchor}"
    return RedirectResponse(url, status_code=303)


def _current_session_id(request: Request) -> str:
    from .security import parse_session_payload

    payload = parse_session_payload(
        request.app.state.session_secret, request.cookies.get(SESSION_COOKIE))
    return payload.get("sid", "") if payload else ""


def _session_store(request: Request) -> Any:
    return getattr(request.app.state, "session_store", None)


def _set_session(request: Request, response: RedirectResponse, username: str) -> RedirectResponse:
    """续期当前会话：sid 有效则保留（改名同步会话行），否则新建会话。"""
    from .security import client_ip, make_session_cookie, ua_summary

    session_id = _current_session_id(request)
    store = _session_store(request)
    if store is not None:
        if session_id and store.validate(session_id) is not None:
            store.rename(session_id, username)
        else:
            session_id = store.create(
                username, ip=client_ip(request), ua=ua_summary(request))
    response.set_cookie(
        SESSION_COOKIE,
        make_session_cookie(request.app.state.session_secret, username, session_id),
        max_age=COOKIE_MAX_AGE, httponly=True, samesite="lax", path="/",
    )
    return response


def _kick_other_sessions(request: Request) -> int:
    store = _session_store(request)
    if store is None:
        return 0
    return store.delete_others(_current_session_id(request))


def _render(request: Request, name: str, status_code: int = 200, **ctx: Any):
    templates = request.app.state.templates
    from .status import ui_status_context

    base: dict[str, Any] = {
        "username": _username(request),
        "current_path": request.url.path,
        "msg": request.query_params.get("msg", ""),
        "err": request.query_params.get("err", ""),
        "ui_status": ui_status_context(request),
    }
    base.update(ctx)
    return templates.TemplateResponse(request, name, base, status_code=status_code)


def _list_tasks(request: Request) -> list[dict[str, Any]]:
    db = _db(request)
    try:
        from .db import list_tasks

        rows = list_tasks(db)
    except Exception:
        try:
            rows = db.query_all("SELECT * FROM tasks ORDER BY id ASC")
        except Exception:
            rows = []
    out: list[dict[str, Any]] = []
    for row in rows or []:
        if isinstance(row, dict):
            out.append(row)
        else:
            try:
                out.append({k: row[k] for k in row.keys()})
            except Exception:
                out.append({"id": getattr(row, "id", 0), "name": getattr(row, "name", ""),
                            "watch_dir": getattr(row, "watch_dir", "")})
    return out


def _interval_minutes(settings: Any, *keys: str, default_sec: int) -> int:
    for key in keys:
        value = sget_int(settings, key, 0)
        if value > 0:
            return max(1, value // 60)
    return max(1, default_sec // 60)


def _subs_view(settings: Any) -> dict[str, Any]:
    """订阅分组视图（与追更设置页 _settings_view 同口径）。"""
    s: dict[str, Any] = {
        "auto_unlock": sget_bool(settings, "auto_unlock", False),
        "unlock_daily_max": sget_int(settings, "unlock_daily_max", 0),
        "unlock_max_per_run": sget_int(settings, "unlock_max_per_run", 3),
        "unlock_max_points_per_item": sget_int(settings, "unlock_max_points_per_item", 0),
        "unlock_min_balance_reserve": sget_int(settings, "unlock_min_balance_reserve", 0),
        "subs_interval_minutes": _interval_minutes(
            settings, "subs_poll_interval_sec", "subs_interval_sec", default_sec=1800),
        "radar_interval_minutes": _interval_minutes(
            settings, "radar_poll_interval_sec", "radar_interval_sec", default_sec=1200),
        "checkin_time": f"{sget_int(settings, 'checkin_hour', 6):02d}:{sget_int(settings, 'checkin_minute', 13):02d}",
        "checkin_enabled": sget_bool(settings, "checkin_enabled", True),
        "guangya_target_dir": sget(settings, "guangya_target_dir", "来自：分享"),
        "guangya_offline_dir": sget(settings, "guangya_offline_dir", "来自：离线"),
        "p115_target_dir": sget(settings, "p115_target_dir", "Tesee"),
        "p115_offline_dir": sget(settings, "p115_offline_dir", "Tesee/离线"),
        "p123_target_dir": sget(settings, "p123_target_dir", "Tesee"),
        "p123_offline_dir": sget(settings, "p123_offline_dir", "Tesee/离线"),
        "transfer_delay_sec": sget_int(settings, "transfer_delay_sec", 0),
        "p115_offline_daily_max": sget_int(settings, "p115_offline_daily_max", 10),
        "transfer_retry_max": sget_int(settings, "transfer_retry_max", 3),
        "transfer_retry_base_sec": sget_int(settings, "transfer_retry_base_sec", 60),
        "candidate_score_weight_resolution": sget(settings, "candidate_score_weight_resolution", "40"),
        "candidate_score_weight_subtitle": sget(settings, "candidate_score_weight_subtitle", "20"),
        "candidate_score_weight_size": sget(settings, "candidate_score_weight_size", "15"),
        "candidate_score_weight_source": sget(settings, "candidate_score_weight_source", "25"),
        "candidate_source_priority": sget(settings, "candidate_source_priority", "hdhaven,jying,radar"),
        "daily_briefing_time": sget(settings, "daily_briefing_time", "09:00") or "09:00",
    }
    s["unlock_paused"] = (not s["auto_unlock"] or s["unlock_daily_max"] <= 0
                          or s["unlock_max_per_run"] <= 0)
    return s


def _hdhaven_view(request: Request, settings: Any) -> dict[str, Any]:
    """HDHaven 只读状态（不发网络请求；探活走「测试连接」）。"""
    has_token = is_set(settings, "hdhaven_access_token") or is_set(settings, "hdhaven_token")
    has_app = bool(sget(settings, "hdhaven_app_id", "").strip())
    bound_user = sget(settings, "hdhaven_bound_user", "")
    points: int | None = None
    try:
        from .tesee import models as tesee_models

        points = tesee_models.latest_checkin_total(_db(request), "hdhaven")
    except Exception:
        points = None
    if has_token:
        label, badge, message = "已绑定", "ok", "资源站访问令牌已保存"
    elif has_app:
        label, badge, message = "待授权", "warn", "应用已填写，点「绑定资源站」完成授权"
    else:
        label, badge, message = "未配置", "muted", "尚未填写资源站应用"
    return {"ok": has_token, "configured": has_token or has_app, "label": label,
            "badge": badge, "message": message, "bound_user": bound_user, "points": points}


def _jying_view(settings: Any) -> dict[str, Any]:
    has_token = is_set(settings, "jying_token")
    username = sget(settings, "jying_username", "")
    if has_token:
        label, badge, message = "已登录", "ok", "聚影 Token 已保存"
    elif username:
        label, badge, message = "待登录", "warn", "账号已保存，点「登录聚影」刷新 Token"
    else:
        label, badge, message = "未配置", "muted", "尚未填写聚影账号"
    return {"ok": has_token, "configured": has_token or bool(username), "label": label,
            "badge": badge, "message": message, "username": username}


def _tesee_client(request: Request, key: str) -> Any:
    """取追更运行时客户端（与 app.tesee.web._client 同口径，不反向导入其路由模块）。"""
    rt = getattr(request.app.state, "tesee", None)
    if rt is None:
        try:
            from .tesee.runtime import build_runtime

            rt = build_runtime(_db(request), _settings(request))
            request.app.state.tesee = rt
        except Exception:
            logger.exception("Tesee 运行时构建失败")
            return None
    clients = getattr(rt, "clients", None)
    if isinstance(clients, dict):
        return clients.get(key)
    return getattr(rt, key, None)


async def _call_client(request: Request, coro: Any, timeout: float | None = None) -> Any:
    import asyncio

    rt = getattr(request.app.state, "tesee", None)
    loop = getattr(rt, "_loop", None) if rt is not None else None
    if rt is not None and loop is not None and loop.is_running():
        pending = asyncio.to_thread(rt.run_coro, coro)
    else:
        pending = coro
    if timeout:
        return await asyncio.wait_for(pending, timeout=timeout)
    return await pending


# ---------------------------------------------------------------------------
# 媒体服务端（自建）：db.ms_* 契约适配层
#
# 核心契约（app.mediaserver / app.db 的 ms_* 方法）：
#   ms_list_libraries/ms_get_library/ms_create_library/ms_update_library/
#   ms_delete_library；ms_list_users/ms_create_user/ms_update_user/
#   ms_delete_user（password_hash 由调用方用 hash_password 生成后传入 data）；
#   ms_get_item/ms_query_items/ms_resume/ms_recent/ms_list_subtitles。
# 适配策略：优先调用 db 上的 ms_* 方法（按签名参数名映射别名后调用，
# 兼容 data dict 与 kwargs 两种风格）；核心方法缺失时回落到同名表
# （ms_libraries/ms_users/ms_items/ms_subtitles）的通用 SQL（按实际列
# 交集写入），表不存在则按契约字段建表——核心落盘后方法优先，兜底自动停用。
# ---------------------------------------------------------------------------

MS_LIB_TYPES = ("movies", "tvshows", "mixed")
MS_LIB_TYPE_LABELS = {"movies": "电影", "tvshows": "剧集", "mixed": "混合"}


class MsUnavailable(RuntimeError):
    """媒体服务端数据层不可用（核心未就绪且兜底失败）。"""


def _ms_row(row: Any) -> dict[str, Any] | None:
    if row is None:
        return None
    if isinstance(row, dict):
        return dict(row)
    try:
        return dict(row)  # sqlite3.Row / Mapping
    except Exception:
        pass
    dump = getattr(row, "model_dump", None)
    if callable(dump):
        try:
            return dict(dump())
        except Exception:
            return None
    if hasattr(row, "__dict__"):
        return dict(vars(row))
    return None


def _ms_rows(rows: Any) -> list[dict[str, Any]]:
    if rows is None:
        return []
    if isinstance(rows, dict):
        for key in ("items", "Items", "results", "data", "libraries", "users"):
            if isinstance(rows.get(key), (list, tuple)):
                return [r for r in (_ms_row(x) for x in rows[key]) if r is not None]
        return [rows]
    if isinstance(rows, (list, tuple)):
        return [r for r in (_ms_row(x) for x in rows) if r is not None]
    one = _ms_row(rows)
    return [one] if one is not None else []


def _ms_method(db: Any, name: str) -> Any:
    fn = getattr(db, name, None)
    if callable(fn):
        return fn
    try:  # 模块级函数兜底（app.db.<name>(db, ...)）
        from . import db as _db_mod

        fn = getattr(_db_mod, name, None)
        if callable(fn):
            return lambda *a, **k: fn(db, *a, **k)
    except Exception:
        pass
    return None


def _ms_call(db: Any, name: str, *args: Any, **kwargs: Any) -> Any:
    """按签名映射参数后调用 db.ms_*；签名不匹配时逐级降级尝试。

    kwargs 为「规范名 -> 值」的候选池：按目标函数参数名取别名填充，
    目标接受 **kwargs 时全量传入；TypeError 时尝试位置参数形态。
    """
    fn = _ms_method(db, name)
    if fn is None:
        raise MsUnavailable(f"db.{name} 不存在")
    aliases = {
        "library_id": ("library_id", "lib_id", "id"),
        "item_id": ("item_id", "id"),
        "user_id": ("user_id", "id"),
        "parent_id": ("parent_id", "parent", "series_id"),
        "search": ("search", "search_term", "query", "name_contains", "q"),
        "search_term": ("search_term", "search", "query", "name_contains", "q"),
        "limit": ("limit", "page_size", "count"),
        "offset": ("offset", "start_index", "start"),
        "start": ("start", "offset", "start_index"),
        "types": ("types", "item_type", "type"),
        "item_type": ("item_type", "type", "types", "include_item_types"),
        "type": ("type", "item_type"),
        "sort": ("sort", "sort_by", "order_by"),
        "sort_by": ("sort_by", "sort", "order_by"),
    }
    try:
        params = inspect.signature(fn).parameters
    except (TypeError, ValueError):
        params = {}
    has_var_kw = any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values())
    call_kw: dict[str, Any] = {}
    positional: list[str] = []
    if params:
        positional = [
            pname for pname, param in params.items()
            if param.kind in (inspect.Parameter.POSITIONAL_ONLY,
                              inspect.Parameter.POSITIONAL_OR_KEYWORD)
        ][:len(args)]
        for pname, param in params.items():
            if pname in ("self", "db") or pname in positional:
                continue
            for alias in aliases.get(pname, (pname,)):
                if alias in kwargs and kwargs[alias] is not None:
                    call_kw[pname] = kwargs[alias]
                    break
        if has_var_kw:
            for key, value in kwargs.items():
                if value is not None and key not in positional:
                    call_kw.setdefault(key, value)
    else:
        call_kw = {k: v for k, v in kwargs.items() if v is not None}
    attempts: list[tuple[tuple, dict]] = []
    if args or call_kw:
        attempts.append((args, call_kw))
    if args and kwargs:
        attempts.append((args, {k: v for k, v in kwargs.items()
                                if v is not None and k not in positional}))
    if args:
        attempts.append((args, {}))
    if not attempts:
        attempts.append(((), {}))
    last_exc: Exception | None = None
    for a, k in attempts:
        try:
            return fn(*a, **k)
        except TypeError as exc:
            last_exc = exc
            continue
    raise MsUnavailable(f"db.{name} 调用失败：{last_exc}")


def _ms_data_call(db: Any, name: str, data: dict[str, Any],
                  ident: Any = None) -> Any:
    """create/update 风格调用：优先 (data)/(id, data)，再试 kwargs 展开。"""
    fn = _ms_method(db, name)
    if fn is None:
        raise MsUnavailable(f"db.{name} 不存在")
    attempts: list[tuple[tuple, dict]] = []
    if ident is not None:
        attempts.append(((ident, data), {}))
        attempts.append(((ident,), dict(data)))
        attempts.append((({**data, "id": ident},), {}))
    else:
        attempts.append(((data,), {}))
        attempts.append(((), dict(data)))
    last_exc: Exception | None = None
    for a, k in attempts:
        try:
            return fn(*a, **k)
        except TypeError as exc:
            last_exc = exc
            continue
    raise MsUnavailable(f"db.{name} 调用失败：{last_exc}")


# --- 通用 SQL 兜底（核心 ms_* 方法缺失时） -----------------------------------

_MS_FALLBACK_DDL = """
CREATE TABLE IF NOT EXISTS ms_libraries (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL DEFAULT '', path TEXT NOT NULL DEFAULT '',
  lib_type TEXT NOT NULL DEFAULT 'mixed',
  created_at TEXT DEFAULT '', updated_at TEXT DEFAULT ''
);
CREATE TABLE IF NOT EXISTS ms_users (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  name TEXT NOT NULL DEFAULT '', username TEXT NOT NULL DEFAULT '',
  password_hash TEXT NOT NULL DEFAULT '', is_admin INTEGER NOT NULL DEFAULT 0,
  created_at TEXT DEFAULT '', updated_at TEXT DEFAULT ''
);
CREATE TABLE IF NOT EXISTS ms_items (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  library_id INTEGER, parent_id INTEGER, series_id INTEGER,
  type TEXT NOT NULL DEFAULT 'movie', name TEXT NOT NULL DEFAULT '',
  year INTEGER, overview TEXT DEFAULT '', path TEXT DEFAULT '',
  season_number INTEGER, episode_number INTEGER,
  runtime_ticks INTEGER, playback_position_ticks INTEGER,
  played INTEGER NOT NULL DEFAULT 0, play_count INTEGER NOT NULL DEFAULT 0,
  genres TEXT DEFAULT '', community_rating REAL,
  date_created TEXT DEFAULT '', created_at TEXT DEFAULT '', updated_at TEXT DEFAULT ''
);
CREATE TABLE IF NOT EXISTS ms_subtitles (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  item_id INTEGER, index_no INTEGER NOT NULL DEFAULT 0,
  path TEXT DEFAULT '', language TEXT DEFAULT '', codec TEXT DEFAULT ''
);
"""


def _ms_ensure_fallback(db: Any) -> None:
    try:
        executescript = getattr(db, "executescript", None)
        if callable(executescript):
            executescript(_MS_FALLBACK_DDL)
        else:  # 兜底 Database 无 executescript：逐条执行
            for statement in _MS_FALLBACK_DDL.split(";"):
                if statement.strip():
                    db.execute(statement)
    except Exception as exc:
        raise MsUnavailable(f"媒体服务端数据表不可用：{exc}") from exc


def _ms_table_exists(db: Any, table: str) -> bool:
    try:
        row = db.query_one(
            "SELECT name FROM sqlite_master WHERE type='table' AND name=?",
            (table,))
        return row is not None
    except Exception:
        return False


def _ms_enrich_playstate(db: Any, rows: list[dict[str, Any]]) -> list[dict[str, Any]]:
    """SQL 兜底时把 ms_playstate（首个媒体用户）并入条目行。

    核心 ms_* 方法通常自带播放状态合并；此函数仅服务兜底路径，
    已有 position/played 字段的行不覆盖。
    """
    if not rows or not _ms_table_exists(db, "ms_playstate"):
        return rows
    try:
        states = db.query_all(
            "SELECT item_id, position_ticks, play_count, played "
            "FROM ms_playstate ORDER BY user_id ASC")
    except Exception:
        return rows
    by_item: dict[str, dict[str, Any]] = {}
    for state in states:
        by_item.setdefault(str(state.get("item_id")), dict(state))
    for row in rows:
        state = by_item.get(str(row.get("id")))
        if not state:
            continue
        row.setdefault("position_ticks", state.get("position_ticks"))
        row.setdefault("playback_position_ticks", state.get("position_ticks"))
        if not row.get("played"):
            row["played"] = state.get("played")
        if not row.get("play_count"):
            row["play_count"] = state.get("play_count")
    return rows


def _ms_columns(db: Any, table: str) -> set[str]:
    try:
        rows = db.query_all(f"PRAGMA table_info({table})")
        return {str(r.get("name")) for r in rows if r.get("name")}
    except Exception:
        return set()


def _ms_sql_insert(db: Any, table: str, data: dict[str, Any]) -> int:
    _ms_ensure_fallback(db)
    cols = _ms_columns(db, table)
    payload = {k: v for k, v in data.items() if k in cols}
    if not payload:
        raise MsUnavailable(f"{table} 无可写列")
    insert = getattr(db, "insert", None)
    if callable(insert):
        return int(insert(table, payload) or 0)
    keys = list(payload.keys())
    sql = (f"INSERT INTO {table} ({', '.join(keys)}) "
           f"VALUES ({', '.join('?' for _ in keys)})")
    result = db.execute(sql, tuple(payload[k] for k in keys))
    if result:
        return int(result)
    row = db.query_one("SELECT last_insert_rowid() AS id")
    return int(row["id"]) if row else 0


def _ms_sql_update(db: Any, table: str, ident: Any, data: dict[str, Any]) -> bool:
    _ms_ensure_fallback(db)
    cols = _ms_columns(db, table)
    payload = {k: v for k, v in data.items() if k in cols and k != "id"}
    if not payload:
        return False
    sets = ", ".join(f"{k}=?" for k in payload)
    db.execute(f"UPDATE {table} SET {sets} WHERE id=?",
               (*payload.values(), ident))
    return True


def _ms_sql_list(db: Any, table: str, where: str = "",
                 params: tuple = (), order: str = "id ASC") -> list[dict[str, Any]]:
    _ms_ensure_fallback(db)
    sql = f"SELECT * FROM {table}"
    if where:
        sql += f" WHERE {where}"
    sql += f" ORDER BY {order}"
    return [dict(r) for r in db.query_all(sql, params)]


def _ms_sql_get(db: Any, table: str, ident: Any) -> dict[str, Any] | None:
    _ms_ensure_fallback(db)
    row = db.query_one(f"SELECT * FROM {table} WHERE id=?", (ident,))
    return dict(row) if row is not None else None


def _ms_sql_delete(db: Any, table: str, ident: Any) -> bool:
    _ms_ensure_fallback(db)
    db.execute(f"DELETE FROM {table} WHERE id=?", (ident,))
    return True


# --- 媒体库 / 用户 ------------------------------------------------------------

def ms_list_libraries(db: Any) -> list[dict[str, Any]]:
    try:
        return _ms_rows(_ms_call(db, "ms_list_libraries"))
    except MsUnavailable:
        return _ms_sql_list(db, "ms_libraries")


def ms_get_library(db: Any, library_id: Any) -> dict[str, Any] | None:
    try:
        return _ms_row(_ms_call(db, "ms_get_library", library_id,
                                library_id=library_id))
    except MsUnavailable:
        return _ms_sql_get(db, "ms_libraries", library_id)


def ms_create_library(db: Any, data: dict[str, Any]) -> int:
    try:
        result = _ms_data_call(db, "ms_create_library", data)
        row = _ms_row(result)
        return int((row or {}).get("id") or result or 0)
    except MsUnavailable:
        return _ms_sql_insert(db, "ms_libraries", data)


def ms_update_library(db: Any, library_id: Any, data: dict[str, Any]) -> bool:
    try:
        _ms_data_call(db, "ms_update_library", data, ident=library_id)
        return True
    except MsUnavailable:
        return _ms_sql_update(db, "ms_libraries", library_id, data)


def ms_delete_library(db: Any, library_id: Any) -> bool:
    try:
        _ms_call(db, "ms_delete_library", library_id, library_id=library_id)
        return True
    except MsUnavailable:
        return _ms_sql_delete(db, "ms_libraries", library_id)


def ms_list_users(db: Any) -> list[dict[str, Any]]:
    try:
        return _ms_rows(_ms_call(db, "ms_list_users"))
    except MsUnavailable:
        return _ms_sql_list(db, "ms_users")


def ms_create_user(db: Any, data: dict[str, Any]) -> int:
    try:
        result = _ms_data_call(db, "ms_create_user", data)
        row = _ms_row(result)
        return int((row or {}).get("id") or result or 0)
    except MsUnavailable:
        return _ms_sql_insert(db, "ms_users", data)


def ms_update_user(db: Any, user_id: Any, data: dict[str, Any]) -> bool:
    try:
        _ms_data_call(db, "ms_update_user", data, ident=user_id)
        return True
    except MsUnavailable:
        return _ms_sql_update(db, "ms_users", user_id, data)


def ms_delete_user(db: Any, user_id: Any) -> bool:
    try:
        _ms_call(db, "ms_delete_user", user_id, user_id=user_id)
        return True
    except MsUnavailable:
        return _ms_sql_delete(db, "ms_users", user_id)


# --- API Key（外部系统调用刷新通知接口的凭据；明文只在生成时返回一次） -----

def ms_list_api_keys(db: Any) -> list[dict[str, Any]]:
    try:
        return _ms_rows(_ms_call(db, "ms_list_api_keys"))
    except MsUnavailable:
        return _ms_sql_list(db, "ms_api_keys")


def ms_create_api_key(db: Any, name: str) -> tuple[int, str]:
    """生成 API Key，返回 (id, 明文)；明文不落库、不写日志。"""
    fn = _ms_method(db, "ms_create_api_key")
    if fn is None:
        raise MsUnavailable("db.ms_create_api_key 不存在")
    result = fn(str(name or ""))
    key_id, raw = result
    return int(key_id), str(raw)


def ms_revoke_api_key(db: Any, key_id: Any) -> bool:
    try:
        _ms_call(db, "ms_revoke_api_key", key_id, key_id=key_id)
        return True
    except MsUnavailable:
        return _ms_sql_update(db, "ms_api_keys", key_id, {"revoked": 1})


# --- 条目 ---------------------------------------------------------------------

def _ms_default_user_id(db: Any) -> Any:
    """网页端默认媒体用户（首个媒体用户），用于合并播放状态展示。"""
    try:
        users = ms_list_users(db)
        return users[0].get("id") if users else None
    except Exception:
        return None


def ms_get_item(db: Any, item_id: Any, user_id: Any = None) -> dict[str, Any] | None:
    """取条目并合并播放状态：核心 ms_get_item 只回条目行，

    播放状态经 ms_query_items(ids=[...], user_id=...) 的 ps_* 字段合并
    （含 series_name 等联表字段），不可用时退 ms_get_playstate / SQL 兜底。
    """
    if user_id is None:
        user_id = _ms_default_user_id(db)
    row: dict[str, Any] | None = None
    try:
        row = _ms_row(_ms_call(db, "ms_get_item", item_id, item_id=item_id))
    except MsUnavailable:
        row = _ms_sql_get(db, "ms_items", item_id)
    if row is None:
        return None
    enriched: dict[str, Any] | None = None
    try:
        rows, _total = _ms_normalize_query_result(_ms_call(
            db, "ms_query_items", ids=[item_id], user_id=user_id,
            limit=1))
        enriched = rows[0] if rows else None
    except MsUnavailable:
        enriched = None
    if enriched is not None:
        merged = {**row, **enriched}
        return merged
    if user_id is not None:
        try:
            state = _ms_row(_ms_call(db, "ms_get_playstate", user_id, item_id,
                                     user_id=user_id, item_id=item_id))
        except MsUnavailable:
            state = None
        if state:
            row.setdefault("position_ticks", state.get("position_ticks"))
            row.setdefault("ps_position_ticks", state.get("position_ticks"))
            row.setdefault("played", state.get("played"))
            row.setdefault("ps_played", state.get("played"))
            row.setdefault("play_count", state.get("play_count"))
            row.setdefault("ps_play_count", state.get("play_count"))
            return row
    _ms_enrich_playstate(db, [row])
    return row


def _ms_normalize_query_result(result: Any) -> tuple[list[dict[str, Any]], int | None]:
    if isinstance(result, tuple) and len(result) == 2:
        items, total = result
        return _ms_rows(items), _to_int(total, None)
    if isinstance(result, dict):
        items = _ms_rows(result)
        total = _to_int(result.get("total", result.get("TotalRecordCount")), None)
        return items, total
    return _ms_rows(result), None


def ms_query_items(db: Any, library_id: Any = None, parent_id: Any = None,
                   search: str = "", limit: int | None = None,
                   offset: int | None = None,
                   item_type: str = "", user_id: Any = None,
                   recursive: bool = False,
                   types: Any = None) -> tuple[list[dict[str, Any]], int | None]:
    if user_id is None:
        user_id = _ms_default_user_id(db)
    type_list = [str(t) for t in types] if types else (
        [item_type] if item_type else None)
    kwargs: dict[str, Any] = {
        "library_id": library_id, "parent_id": parent_id,
        "search": search or None, "search_term": search or None,
        "limit": limit, "offset": offset, "start": offset,
        "item_type": item_type or None, "type": item_type or None,
        "types": type_list,
        "user_id": user_id, "recursive": recursive or None,
    }
    try:
        return _ms_normalize_query_result(_ms_call(db, "ms_query_items", **kwargs))
    except MsUnavailable:
        _ms_ensure_fallback(db)
        where, params = [], []
        cols = _ms_columns(db, "ms_items")
        if library_id is not None and "library_id" in cols:
            where.append("library_id=?")
            params.append(library_id)
        if parent_id is not None and "parent_id" in cols:
            where.append("parent_id=?")
            params.append(parent_id)
        if search and "name" in cols:
            where.append("name LIKE ?")
            params.append(f"%{search}%")
        if type_list and "type" in cols:
            marks = ", ".join("?" for _ in type_list)
            where.append(f"type IN ({marks})")
            params.extend(type_list)
        elif item_type and "type" in cols:
            where.append("type=?")
            params.append(item_type)
        where_sql = " AND ".join(where)
        total_row = db.query_one(
            f"SELECT COUNT(*) AS c FROM ms_items"
            + (f" WHERE {where_sql}" if where_sql else ""), tuple(params))
        total = int(total_row["c"]) if total_row else 0
        sql = "SELECT * FROM ms_items" + (f" WHERE {where_sql}" if where_sql else "")
        sql += " ORDER BY name ASC, id ASC"
        if limit is not None:
            sql += " LIMIT ? OFFSET ?"
            params = [*params, int(limit), int(offset or 0)]
        rows = [dict(r) for r in db.query_all(sql, tuple(params))]
        return _ms_enrich_playstate(db, rows), total


def ms_resume(db: Any, user_id: Any = None, limit: int = 24) -> list[dict[str, Any]]:
    try:
        return _ms_rows(_ms_call(db, "ms_resume", user_id=user_id, limit=limit))
    except MsUnavailable:
        _ms_ensure_fallback(db)
        if _ms_table_exists(db, "ms_playstate"):
            rows = db.query_all(
                "SELECT i.*, p.position_ticks AS position_ticks, "
                "p.played AS played, p.play_count AS play_count "
                "FROM ms_playstate p JOIN ms_items i ON i.id = p.item_id "
                "WHERE p.position_ticks > 0 AND COALESCE(p.played, 0) = 0 "
                "ORDER BY p.last_played_at DESC, i.id DESC LIMIT ?",
                (int(limit),))
            return [dict(r) for r in rows]
        cols = _ms_columns(db, "ms_items")
        if "playback_position_ticks" not in cols:
            return []
        rows = db.query_all(
            "SELECT * FROM ms_items WHERE playback_position_ticks > 0 "
            "ORDER BY updated_at DESC, id DESC LIMIT ?", (int(limit),))
        return [dict(r) for r in rows]


def ms_children(db: Any, parent_id: Any, user_id: Any = None) -> list[dict[str, Any]]:
    if user_id is None:
        user_id = _ms_default_user_id(db)
    try:
        return _ms_rows(_ms_call(db, "ms_children", parent_id,
                                 parent_id=parent_id, user_id=user_id))
    except MsUnavailable:
        rows, _total = ms_query_items(db, parent_id=parent_id, limit=10000,
                                      user_id=user_id)
        return rows


def ms_recent(db: Any, limit: int = 24, library_id: Any = None,
              user_id: Any = None) -> list[dict[str, Any]]:
    if user_id is None:
        user_id = _ms_default_user_id(db)
    try:
        return _ms_rows(_ms_call(db, "ms_recent", limit=limit,
                                 library_id=library_id, user_id=user_id))
    except MsUnavailable:
        _ms_ensure_fallback(db)
        cols = _ms_columns(db, "ms_items")
        order_col = "added_at" if "added_at" in cols else (
            "date_created" if "date_created" in cols else "id")
        rows = db.query_all(
            f"SELECT * FROM ms_items ORDER BY {order_col} DESC, id DESC LIMIT ?",
            (int(limit),))
        return _ms_enrich_playstate(db, [dict(r) for r in rows])


def ms_list_subtitles(db: Any, item_id: Any) -> list[dict[str, Any]]:
    try:
        return _ms_rows(_ms_call(db, "ms_list_subtitles", item_id,
                                 item_id=item_id))
    except MsUnavailable:
        try:
            return _ms_sql_list(db, "ms_subtitles", "item_id=?", (item_id,),
                                order="index_no ASC, id ASC")
        except Exception:
            return []


def ms_library_item_count(db: Any, library_id: Any) -> int | None:
    try:
        _items, total = ms_query_items(db, library_id=library_id, limit=1)
        if total is not None:
            return total
        items, _t = ms_query_items(db, library_id=library_id)
        return len(items)
    except Exception:
        return None


# ---------------------------------------------------------------------------
# 第二轮：配置完成度
# ---------------------------------------------------------------------------

def compute_completeness(settings: Any, pan: dict[str, Any] | None = None) -> dict[str, Any]:
    """配置完成度：按现有 settings 状态计算「待完善」清单（纯函数，可测）。

    必需项（TMDB / Emby / 至少一个网盘）决定核心链路能否工作；其余为可选项。
    每项带分组锚点，页面点击即跳转定位。ready=全部完成，required_ready=必需项全完成。
    """
    if pan is None:
        pan = drive_account_statuses(settings)
    items: list[dict[str, Any]] = []

    def add(item_id: str, label: str, anchor: str, required: bool, done: bool, hint: str) -> None:
        items.append({"id": item_id, "label": label, "anchor": anchor,
                      "required": required, "done": bool(done), "hint": hint})

    add("tmdb", "TMDB API Key", "media", True, is_set(settings, "tmdb_api_key"),
        "媒体识别、发现与订阅匹配依赖 TMDB")
    emby_done = bool(sget(settings, "emby_url", "").strip()) and is_set(settings, "emby_api_key")
    add("emby", "Emby 地址与 API Key", "media", True, emby_done,
        "播放反代、缺集扫描与订阅联动需要 Emby 连接")
    pan_any = any(bool(st.get("ok")) for st in pan.values())
    add("pan-any", "至少绑定一个网盘", "pan-accounts", True, pan_any,
        "转存与播放直链至少需要一个已登录网盘")
    for key, label in (("p115", "115 网盘"), ("guangya", "光鸭云盘"), ("p123", "123 云盘")):
        add(f"pan-{key}", f"{label}登录", "pan-accounts", False,
            bool((pan.get(key) or {}).get("ok")), f"{label}未登录或登录已失效")
    add("ai", "AI API Key", "media", False, is_set(settings, "ai_api_key"),
        "归档 AI 识别与助手需要 AI 接口")
    add("opensubtitles", "OpenSubtitles API Key", "media", False,
        is_set(settings, "opensubtitles_api_key"), "字幕补全需要 OpenSubtitles 凭据")
    add("hdhaven", "积分资源站绑定", "pan-accounts", False,
        is_set(settings, "hdhaven_access_token") or is_set(settings, "hdhaven_token"),
        "订阅解锁与签到依赖资源站授权")
    add("jying", "聚影登录", "pan-accounts", False, is_set(settings, "jying_token"),
        "聚影资源解锁与签到需要登录 Token")
    tg_done = is_set(settings, "tg_bot_token") and bool(sget(settings, "tg_chat_id", "").strip())
    add("tg", "Telegram 通知", "notify", False, tg_done,
        "Bot Token 与 Chat ID 齐备后才能收到通知")
    add("unlock", "自动解锁门控", "subs", False, not _subs_view(settings)["unlock_paused"],
        "门控暂停时只通知不解锁（自动解锁关闭或上限为 0）")
    qb_done = bool(sget(settings, "qb_username", "").strip()) or is_set(settings, "qb_password")
    add("qb", "qBittorrent 账号", "downloader", False, qb_done,
        "下载联动与自动归档需要 qB 账号")
    pending = [i for i in items if not i["done"]]
    required_pending = [i for i in pending if i["required"]]
    done_count = len(items) - len(pending)
    return {
        "items": items,
        "pending": pending,
        "required_pending": required_pending,
        "ready": not pending,
        "required_ready": not required_pending,
        "done_count": done_count,
        "total": len(items),
        "percent": round(done_count * 100 / len(items)) if items else 100,
    }


# ---------------------------------------------------------------------------
# 第二轮：导入 / 导出 / 快照回滚
#
# 导出格式（自描述 JSON）：
#   {"format": "tesee-settings-export", "version": 1, "exported_at": <iso>,
#    "encrypted": false, "settings": {key: value | "__REDACTED__"},
#    "sensitive_keys": [已脱敏的敏感键...]}
# 加密导出时 "encrypted": true，敏感键明文只出现在 Fernet 密文段里：
#   "kdf": {"name": "pbkdf2-sha256", "iterations": 260000, "salt": <b64>},
#   "cipher": {"name": "fernet", "token": <b64>}   # 明文为 {key: value} JSON
# 永不导出：session_secret、web_password_hash、运行时状态键。
# 导入：白名单 + 逐项类型/范围校验；"__REDACTED__" 跳过；导入前自动快照；
# 回滚：恢复最近一次快照（回滚前再快照当前状态，可再次回滚撤销）。
# ---------------------------------------------------------------------------

EXPORT_FORMAT = "tesee-settings-export"
EXPORT_VERSION = 1
REDACTED = "__REDACTED__"
SNAPSHOT_FORMAT = "tesee-settings-snapshot"
_PBKDF2_EXPORT_ITER = 260_000

_EXPORT_EXCLUDED = {"session_secret", "web_password_hash", "mp_subtitle_last_auto_date",
                    "last_backup_at"}
_EXPORT_EXTRA_KEYS = {
    "scheduler_autostart", "subs_interval_sec", "radar_interval_sec",
    "unlock_per_run_max", "checkin_time", "guangya_phone",
}
EXPORTABLE_KEYS = frozenset(
    (set(DEFAULT_SETTINGS) | set(TG_EVENT_KEYS.values()) | _EXPORT_EXTRA_KEYS)
    - _EXPORT_EXCLUDED)

_INT_RANGES: dict[str, tuple[int, int]] = {
    "poll_interval_sec": (10, 86400), "max_files_per_run": (1, 10000),
    "unlock_daily_max": (0, 100000), "unlock_max_per_run": (0, 1000),
    "unlock_per_run_max": (0, 1000), "unlock_max_points_per_item": (0, 10 ** 9),
    "unlock_min_balance_reserve": (0, 10 ** 9), "transfer_delay_sec": (0, 86400),
    "p115_offline_daily_max": (0, 10000), "transfer_retry_max": (0, 100),
    "transfer_retry_base_sec": (0, 86400), "transfer_retry_max_delay_sec": (0, 604800),
    "subs_poll_interval_sec": (60, 604800), "subs_interval_sec": (60, 604800),
    "radar_poll_interval_sec": (60, 604800), "radar_interval_sec": (60, 604800),
    "tg_poll_interval_sec": (1, 3600), "checkin_hour": (0, 23), "checkin_minute": (0, 59),
    "hdhaven_daily_max": (1, 100000), "hdhaven_direct_max_points": (0, 100000),
    "subtitle_daily_max": (0, 10000),
    "subtitle_auto_hour": (0, 23), "qb_poll_interval_sec": (30, 86400),
    "qb_archive_task_id": (0, 10 ** 9), "log_retention_days": (0, 3650),
    "url_cache_expire": (0, 2592000),
}
_FLOAT_RANGES: dict[str, tuple[float, float]] = {
    "drive_min_interval_sec": (0.3, 60.0), "subtitle_interval_sec": (0.0, 3600.0),
    "candidate_score_weight_resolution": (0.0, 1000.0),
    "candidate_score_weight_subtitle": (0.0, 1000.0),
    "candidate_score_weight_size": (0.0, 1000.0),
    "candidate_score_weight_source": (0.0, 1000.0),
    "guangya_token_expires_at": (0.0, 4102444800.0),
}
_ENUM_VALUES: dict[str, tuple[str, ...]] = {
    "log_level": LOG_LEVELS,
    "ua_strategy": ("client", "fixed"),
    "subtitle_provider": ("opensubtitles", "shooter"),
}
_BOOL_KEYS = frozenset({
    "auto_unlock", "checkin_enabled", "tesee_scheduler_enabled", "scheduler_autostart",
    "tg_notify_enabled", "subtitle_auto_enabled", "mp_discover_douban_enabled",
    "qb_archive_enabled", "prefetch_next_episode",
} | set(TG_EVENT_KEYS.values()))
_TIME_KEYS = {"daily_briefing_time", "checkin_time"}


def validate_import_value(key: str, value: Any) -> tuple[bool, str, str]:
    """导入逐项校验：返回 (ok, 规范化字符串值, 失败原因)。不回显敏感值。"""
    sensitive = is_sensitive_key(key)
    max_len = 65536 if sensitive else 4096
    if isinstance(value, bool):
        if key in _BOOL_KEYS:
            return True, "1" if value else "0", ""
        return False, "", "布尔值不适用于该键"
    if isinstance(value, (int, float)):
        text = str(int(value)) if float(value).is_integer() else str(value)
    elif isinstance(value, str):
        text = value.strip()
    else:
        return False, "", "值类型不支持（须为字符串/数字/布尔）"
    if len(text) > max_len:
        return False, "", f"值过长（上限 {max_len} 字符）"
    if key in _BOOL_KEYS:
        lowered = text.lower()
        if lowered in ("1", "true", "yes", "on"):
            return True, "1", ""
        if lowered in ("0", "false", "no", "off", ""):
            return True, "0", ""
        return False, "", "开关值须为 0/1"
    if key in _INT_RANGES:
        parsed = _to_int(text)
        low, high = _INT_RANGES[key]
        if parsed is None or not (low <= parsed <= high):
            return False, "", f"须为 {low}–{high} 之间的整数"
        return True, str(parsed), ""
    if key in _FLOAT_RANGES:
        low, high = _FLOAT_RANGES[key]
        try:
            number = float(text)
        except (TypeError, ValueError):
            return False, "", "须为数字"
        if not (low <= number <= high):
            return False, "", f"须在 {low}–{high} 之间"
        return True, str(number), ""
    if key in _ENUM_VALUES:
        candidate = text.upper() if key == "log_level" else text.lower()
        if candidate not in _ENUM_VALUES[key]:
            return False, "", f"取值须为 {'/'.join(_ENUM_VALUES[key])}"
        return True, candidate, ""
    if key in _TIME_KEYS:
        match = re.match(r"^(\d{1,2}):(\d{2})$", text)
        if not match or int(match.group(1)) > 23 or int(match.group(2)) > 59:
            return False, "", "时刻格式应为 HH:MM"
        return True, f"{int(match.group(1)):02d}:{int(match.group(2)):02d}", ""
    return True, text, ""


def _derive_export_fernet(passphrase: str, salt: bytes) -> Any:
    import base64
    import hashlib

    from cryptography.fernet import Fernet

    dk = hashlib.pbkdf2_hmac(
        "sha256", passphrase.encode("utf-8"), salt, _PBKDF2_EXPORT_ITER, dklen=32)
    return Fernet(base64.urlsafe_b64encode(dk))


def build_export(settings: Any, passphrase: str | None = None) -> dict[str, Any]:
    """构建导出文档：敏感键默认脱敏占位；给口令时敏感段 Fernet 加密。"""
    import base64
    import json as _json
    from datetime import datetime, timezone

    plain: dict[str, str] = {}
    sensitive_values: dict[str, str] = {}
    for key in sorted(EXPORTABLE_KEYS):
        if is_sensitive_key(key):
            value = sget_secret(settings, key)
            if value:
                sensitive_values[key] = value
                plain[key] = REDACTED
            else:
                plain[key] = ""
        else:
            plain[key] = sget(settings, key, "")
    doc: dict[str, Any] = {
        "format": EXPORT_FORMAT,
        "version": EXPORT_VERSION,
        "exported_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "encrypted": False,
        "settings": plain,
        "sensitive_keys": sorted(sensitive_values),
    }
    if passphrase:
        salt = secrets.token_bytes(16)
        fernet = _derive_export_fernet(passphrase, salt)
        token = fernet.encrypt(_json.dumps(sensitive_values, ensure_ascii=False).encode("utf-8"))
        doc["encrypted"] = True
        doc["kdf"] = {"name": "pbkdf2-sha256", "iterations": _PBKDF2_EXPORT_ITER,
                      "salt": base64.b64encode(salt).decode("ascii")}
        doc["cipher"] = {"name": "fernet", "token": token.decode("ascii")}
    return doc


def parse_import_document(doc: Any, passphrase: str | None = None) -> dict[str, Any]:
    """解析导入文档 → {key: 原始值}（加密段已解密合并）。格式/口令错误抛 ValueError。"""
    import base64
    import json as _json

    if not isinstance(doc, dict):
        raise ValueError("导入内容不是 JSON 对象")
    if doc.get("format") != EXPORT_FORMAT:
        raise ValueError("不是 Tesee 设置导出文件（format 不匹配）")
    if doc.get("version") != EXPORT_VERSION:
        raise ValueError(f"导出版本不支持：{doc.get('version')}")
    values = doc.get("settings")
    if not isinstance(values, dict):
        raise ValueError("导出文件缺少 settings 对象")
    merged: dict[str, Any] = dict(values)
    if doc.get("encrypted"):
        if not passphrase:
            raise ValueError("该导出文件已加密，请输入导出时设置的口令")
        try:
            salt = base64.b64decode(str(doc["kdf"]["salt"]))
            token = str(doc["cipher"]["token"]).encode("ascii")
            fernet = _derive_export_fernet(passphrase, salt)
            decrypted = _json.loads(fernet.decrypt(token).decode("utf-8"))
        except ValueError:
            raise
        except Exception as exc:
            raise ValueError("口令不正确或加密段已损坏") from exc
        if not isinstance(decrypted, dict):
            raise ValueError("加密段内容损坏")
        merged.update(decrypted)
    return merged


def create_settings_snapshot(db: Any, settings: Any, source: str) -> int:
    """把当前 settings 原始行写入快照表，返回快照 id。"""
    import json as _json

    from .db import create_settings_snapshot as _create

    payload = {"format": SNAPSHOT_FORMAT, "version": 1, "rows": settings.snapshot_raw()}
    return _create(db, source, _json.dumps(payload, ensure_ascii=False))


def apply_import(settings: Any, db: Any, values: dict[str, Any],
                 source: str = "import") -> dict[str, Any]:
    """应用导入：先快照，再逐项校验写入。返回逐项报告（不含敏感值）。"""
    snapshot_id = create_settings_snapshot(db, settings, source)
    report: list[dict[str, Any]] = []
    for key in sorted(values):
        value = values[key]
        if key not in EXPORTABLE_KEYS:
            report.append({"key": key, "status": "failed", "reason": "键不在白名单内"})
            continue
        if isinstance(value, str) and value == REDACTED:
            report.append({"key": key, "status": "skipped", "reason": "脱敏占位，保留现值"})
            continue
        ok, normalized, reason = validate_import_value(key, value)
        if not ok:
            report.append({"key": key, "status": "failed", "reason": reason})
            continue
        if is_sensitive_key(key):
            sset_secret(settings, key, normalized)
        else:
            sset(settings, key, normalized)
        report.append({"key": key, "status": "applied", "reason": ""})
    counts = {"applied": 0, "skipped": 0, "failed": 0}
    for entry in report:
        counts[entry["status"]] += 1
    return {"snapshot_id": snapshot_id, "report": report, "counts": counts}


def rollback_latest_snapshot(settings: Any, db: Any) -> dict[str, Any]:
    """一键回滚最近一次快照：回滚前先快照当前状态（可再次回滚撤销）。"""
    import json as _json

    from .db import latest_settings_snapshot

    snap = latest_settings_snapshot(db)
    if snap is None:
        return {"ok": False, "error": "尚无快照可回滚"}
    try:
        payload = _json.loads(str(snap.get("payload_json") or "{}"))
        rows = payload["rows"]
        if payload.get("format") != SNAPSHOT_FORMAT or not isinstance(rows, dict):
            raise ValueError("snapshot format")
    except Exception:
        return {"ok": False, "error": "最近快照已损坏，无法回滚"}
    pre_id = create_settings_snapshot(db, settings, "pre-rollback")
    audit_source_var.set("settings/rollback")
    settings.restore_raw({str(k): str(v) for k, v in rows.items()})
    return {"ok": True, "snapshot_id": snap.get("id"), "snapshot_ts": snap.get("ts"),
            "snapshot_source": snap.get("source"), "pre_rollback_snapshot_id": pre_id}


def _export_response(doc: dict[str, Any]) -> Response:
    import json as _json
    from datetime import datetime, timezone

    stamp = datetime.now(timezone.utc).strftime("%Y%m%d-%H%M%S")
    suffix = "-encrypted" if doc.get("encrypted") else ""
    return Response(
        content=_json.dumps(doc, ensure_ascii=False, indent=2),
        media_type="application/json",
        headers={"Content-Disposition": f'attachment; filename="tesee-settings-{stamp}{suffix}.json"'},
    )


@router.get("/settings/export")
async def settings_export_plain(request: Request):
    """导出设置（敏感键脱敏占位）。登录后可用（全局会话中间件）。"""
    return _export_response(build_export(_settings(request)))


@router.post("/settings/export")
async def settings_export_encrypted(request: Request, passphrase: str = Form("")):
    """带口令导出：敏感段经 PBKDF2+Fernet 加密；口令为空等同脱敏导出。"""
    return _export_response(build_export(_settings(request), passphrase or None))


@router.post("/settings/import")
async def settings_import(request: Request, file: UploadFile | None = File(None),
                          payload_text: str = Form(""), passphrase: str = Form("")):
    """导入设置：上传文件或粘贴 JSON；先快照再逐项校验应用，返回逐项报告。"""
    import json as _json

    raw = ""
    if file is not None and getattr(file, "filename", ""):
        data = await file.read()
        if len(data) > 2 * 1024 * 1024:
            return JSONResponse({"ok": False, "error": "导入文件超过 2MB 上限"}, status_code=400)
        raw = data.decode("utf-8", errors="replace")
    elif payload_text.strip():
        raw = payload_text
    if not raw.strip():
        return JSONResponse({"ok": False, "error": "请上传导出文件或粘贴 JSON 内容"}, status_code=400)
    try:
        doc = _json.loads(raw)
    except Exception:
        return JSONResponse({"ok": False, "error": "JSON 解析失败"}, status_code=400)
    try:
        values = parse_import_document(doc, passphrase or None)
    except ValueError as exc:
        return JSONResponse({"ok": False, "error": str(exc)}, status_code=400)
    result = apply_import(_settings(request), _db(request), values, source="import")
    return JSONResponse({"ok": True, **result})


@router.post("/settings/rollback")
async def settings_rollback(request: Request):
    """一键回滚到最近一次快照（导入前自动生成）。"""
    result = rollback_latest_snapshot(_settings(request), _db(request))
    return JSONResponse(result, status_code=200 if result.get("ok") else 400)


# ---------------------------------------------------------------------------
# 设置中心页
# ---------------------------------------------------------------------------

@router.get("/settings")
async def settings_center_page(request: Request):
    settings = _settings(request)
    pan = drive_account_statuses(settings)
    secret_keys = (
        "tmdb_api_key", "ai_api_key", "emby_api_key", "tg_bot_token",
        "opensubtitles_api_key", "opensubtitles_password", "qb_password",
        "guangya_refresh_token", "guangya_access_token", "p123_password", "p123_token",
        "hdhaven_app_key", "hdhaven_access_token", "jying_password", "jying_token",
    )
    secret_set = {key: is_set(settings, key) for key in secret_keys}
    # 光鸭粘贴 access_token 历史写入 guangya_token 键：任一已设置即视为已设置
    secret_set["guangya_access_token"] = (
        secret_set["guangya_access_token"] or is_set(settings, "guangya_token"))
    redia_runtime = getattr(request.app.state, "redia", None)
    try:
        from .db import latest_settings_snapshot, list_settings_audit

        settings_audit = list_settings_audit(_db(request), 20)
        _snap = latest_settings_snapshot(_db(request))
        latest_snapshot = (
            {"id": _snap["id"], "ts": _snap["ts"], "source": _snap["source"]}
            if _snap else None)
    except Exception:
        settings_audit, latest_snapshot = [], None
    # 会话列表（账户安全）/ 性能小面板 / 备份区（系统）
    current_session_id = _current_session_id(request)
    sessions_view: list[dict[str, Any]] = []
    store = _session_store(request)
    if store is not None:
        for row in store.list_sessions():
            sessions_view.append({
                **row,
                "is_current": str(row.get("id") or "") == current_session_id,
            })
    try:
        from .perf import perf_summary

        perf_view = perf_summary(
            _db(request), getattr(request.app.state, "perf_metrics", None))
    except Exception:
        perf_view = {"requests_1h": 0, "avg_ms": None, "slow_1h": 0, "slow_top10": []}
    try:
        from .backup import list_backups

        backups_view = list_backups(request.app.state.data_dir)
    except Exception:
        backups_view = []
    return _render(
        request, "settings.html",
        completeness=compute_completeness(settings, pan),
        settings_audit=settings_audit,
        latest_snapshot=latest_snapshot,
        # 账户与安全
        current_username=_username(request),
        sessions=sessions_view,
        current_session_id=current_session_id,
        # 网盘账号
        pan=pan,
        hdhaven=_hdhaven_view(request, settings),
        jying=_jying_view(settings),
        secret_set=secret_set,
        guangya_phone=sget(settings, "guangya_phone", ""),
        sms_session=request.query_params.get("sms_session", ""),
        hdhaven_app_id=sget(settings, "hdhaven_app_id", ""),
        hdhaven_api_base=sget(settings, "hdhaven_api_base", "https://hdhaven.com/api/openapi/v1"),
        hdhaven_daily_max=sget_int(settings, "hdhaven_daily_max", 200),
        hdhaven_direct_max_points=sget_int(settings, "hdhaven_direct_max_points", 0),
        jying_username=sget(settings, "jying_username", ""),
        p123_username=sget(settings, "p123_username", ""),
        # 媒体服务
        tmdb_set=secret_set["tmdb_api_key"],
        ai_set=secret_set["ai_api_key"],
        emby_set=secret_set["emby_api_key"],
        ai_base_url=sget(settings, "ai_base_url", ""),
        ai_model=sget(settings, "ai_model", ""),
        emby_url=sget(settings, "emby_url", ""),
        opensubtitles_set=secret_set["opensubtitles_api_key"],
        opensubtitles_username=sget(settings, "opensubtitles_username", ""),
        opensubtitles_password_set=secret_set["opensubtitles_password"],
        subtitle_provider=sget(settings, "subtitle_provider", "opensubtitles"),
        subtitle_auto_enabled=sget_bool(settings, "subtitle_auto_enabled", False),
        subtitle_daily_max=sget_int(settings, "subtitle_daily_max", 20),
        subtitle_languages=sget(settings, "subtitle_languages", "zh-CN,zh-TW,en"),
        subtitle_interval_sec=sget(settings, "subtitle_interval_sec", "3"),
        subtitle_auto_hour=sget_int(settings, "subtitle_auto_hour", 3),
        mp_discover_douban_enabled=sget_bool(settings, "mp_discover_douban_enabled", True),
        # 下载器
        qb_url=sget(settings, "qb_url", "http://127.0.0.1:9090"),
        qb_username=sget(settings, "qb_username", ""),
        qb_password_set=secret_set["qb_password"],
        qb_download_dir=sget(settings, "qb_download_dir", ""),
        qb_archive_enabled=sget_bool(settings, "qb_archive_enabled", False),
        qb_archive_task_id=sget_int(settings, "qb_archive_task_id", 0),
        qb_poll_interval_sec=sget_int(settings, "qb_poll_interval_sec", 60),
        tasks=_list_tasks(request),
        # 通知
        tg_set=secret_set["tg_bot_token"],
        tg_chat_id=sget(settings, "tg_chat_id", ""),
        tg_allowed_user_ids=sget(settings, "tg_allowed_user_ids", ""),
        tg_link_bot_enabled=sget_bool(settings, "tg_link_bot_enabled", False),
        tg_admin_ids=sget(settings, "tg_admin_ids", ""),
        tg_link_bot_last_poll_at=sget(
            settings, "tg_link_bot_last_poll_at", ""),
        tg_link_bot_last_message_at=sget(
            settings, "tg_link_bot_last_message_at", ""),
        tg_link_bot_recent=_tg_link_bot_recent(settings),
        tg_notify_enabled=sget_bool(settings, "tg_notify_enabled", True),
        tg_events=[
            {"event": event, "key": TG_EVENT_KEYS[event], "label": label,
             "enabled": tg_event_enabled(settings, event)}
            for event, label in TG_EVENT_LABELS
        ],
        tg_notify_fail_302=tg_event_enabled(settings, "fail_302"),
        # 媒体服务端（自建）
        **_media_server_view(request, settings),
        # 归档触发（CloudDrive2 webhook / 轮询）
        **_archive_trigger_view(request, settings),
        # 下载暂存上云（CD2 替代三期）
        **_staging_view(request, settings),
        # 播放
        ua_strategy=sget(settings, "ua_strategy", "client"),
        ua_fixed=sget(settings, "ua_fixed", ""),
        url_cache_expire=sget(settings, "url_cache_expire", "1800"),
        drive_min_interval_sec=sget(settings, "drive_min_interval_sec", "0.35"),
        prefetch_next_episode=sget_bool(settings, "prefetch_next_episode", True),
        redia_ready=redia_runtime is not None,
        # 订阅
        s=_subs_view(settings),
        # 授权
        license_status=_license_status_view(request),
        feature_labels=_license_feature_labels(),
        # 系统
        tesee_scheduler_enabled=sget_bool(settings, "tesee_scheduler_enabled", True),
        poll_interval_sec=sget_int(settings, "poll_interval_sec", 60),
        max_files_per_run=sget_int(settings, "max_files_per_run", 20),
        log_level=sget(settings, "log_level", "INFO") or "INFO",
        log_levels=LOG_LEVELS,
        log_retention_days=sget_int(settings, "log_retention_days", 90),
        cleanup_items=_cleanup_view(request, settings),
        maintenance_last_run=sget(settings, "maintenance_last_run", ""),
        perf=perf_view,
        backup_password_set=is_set(settings, "backup_password"),
        last_backup_at=sget(settings, "last_backup_at", ""),
        backups=backups_view,
    )


# ---------------------------------------------------------------------------
# 媒体服务端（自建）：分组视图与保存端点（/settings/media-server/*）
# ---------------------------------------------------------------------------

def _cleanup_view(request: Request, settings: Any) -> list[dict[str, Any]]:
    """日志与数据清理小节视图：每项将删行数/字节预览。"""
    from .maintenance import cleanup_inventory
    from .mediaserver.image_maint import human_bytes

    try:
        items = cleanup_inventory(
            _db(request), request.app.state.data_dir, settings)
    except Exception:
        logger.exception("清理清单构建失败")
        return []
    for item in items:
        item["bytes_text"] = human_bytes(int(item.get("bytes") or 0))
    return items


def _ms_runtime(request: Request) -> Any:
    return getattr(request.app.state, "mediaserver", None)


def _ms_scan_status_view(runtime: Any) -> dict[str, Any]:
    """runtime.scan_status() 的安全视图：{library_id(str): 状态文案, "_all": 文案}。"""
    view: dict[str, Any] = {"_all": ""}
    if runtime is None:
        return view
    try:
        status = runtime.scan_status()
    except Exception:
        return view
    if status is None:
        return view
    if isinstance(status, str):
        view["_all"] = status
        return view
    if isinstance(status, dict):
        labels = {"running": "扫描中", "done": "已完成", "error": "失败",
                  "idle": "空闲", "started": "已启动",
                  "already_running": "扫描中"}

        def _fmt(value: Any) -> str:
            if isinstance(value, dict):
                parts = []
                state = value.get("state") or value.get("status") or ""
                if state:
                    parts.append(labels.get(str(state), str(state)))
                progress = value.get("progress") if isinstance(
                    value.get("progress"), dict) else {}
                if progress and str(state) == "running":
                    phase_labels = {"listing": "列举中", "upsert": "入库中",
                                    "deleting": "清理中"}
                    phase = phase_labels.get(
                        str(progress.get("phase") or ""), "")
                    root_name = str(progress.get("root") or "").rstrip(
                        "/").rsplit("/", 1)[-1]
                    bits = [b for b in (root_name, phase) if b]
                    if progress.get("dirs_done") not in (None, ""):
                        bits.append(f"已处理 {progress['dirs_done']}")
                    if progress.get("roots_total"):
                        bits.append(
                            f"根 {int(progress.get('roots_done') or 0) + 1}"
                            f"/{progress['roots_total']}")
                    if bits:
                        parts.append(" · ".join(bits))
                report = value.get("report") if isinstance(
                    value.get("report"), dict) else {}
                for key, label in (("scanned", "扫描"), ("added", "新增"),
                                   ("updated", "更新"), ("removed", "移除"),
                                   ("total", "共"), ("items", "条目")):
                    raw = value.get(key, report.get(key))
                    if raw not in (None, ""):
                        parts.append(f"{label} {raw}")
                if value.get("error"):
                    parts.append(str(value["error"]))
                if value.get("finished_at"):
                    parts.append(f"完成于 {value['finished_at']}")
                return " · ".join(parts) or "—"
            return labels.get(str(value), str(value))

        libraries = status.get("libraries")
        if isinstance(libraries, dict):
            for key, value in libraries.items():
                view[str(key)] = _fmt(value)
            if status.get("running"):
                view["_all"] = "扫描中"
            elif libraries:
                view["_all"] = "空闲"
            return view
        nested = False
        for key, value in status.items():
            if isinstance(value, (dict, str)) and str(key).isdigit():
                view[str(key)] = _fmt(value)
                nested = True
        if not nested:
            lib_id = status.get("library_id")
            if lib_id is not None:
                view[str(lib_id)] = _fmt(status)
            view["_all"] = _fmt(status)
        return view
    view["_all"] = str(status)
    return view


def _ms_import_report_view(report: Any) -> dict[str, Any] | None:
    """把 runtime 的 Emby 导入报告规整为模板可渲染的结构。

    契约：report 含 libraries / totals{...} / unmapped / warnings；
    libraries 可能是 [{name, items/count, ...}] 或 {name: count}。
    """
    if not isinstance(report, dict):
        return None
    libraries: list[dict[str, Any]] = []
    raw_libs = report.get("libraries")
    if isinstance(raw_libs, dict):
        for name, value in raw_libs.items():
            if isinstance(value, dict):
                libraries.append({"name": str(name), **value})
            else:
                libraries.append({"name": str(name), "items": value})
    elif isinstance(raw_libs, (list, tuple)):
        for entry in raw_libs:
            row = _ms_row(entry)
            if row is not None:
                libraries.append(row)
    totals_raw = report.get("totals") if isinstance(report.get("totals"), dict) else {}
    total_labels = {
        "movies": "电影", "series": "剧集", "seasons": "季", "episodes": "集",
        "items": "条目", "playstates": "播放状态", "play_states": "播放状态",
        "images_found": "图片命中", "images_missing": "图片缺失",
        "images_local": "图片本地拷贝", "images_downloaded": "图片下载",
        "images_failed": "图片失败", "images_replaced": "图片缩图替换",
        "images_replacement_failed": "缩图替换失败",
        "image_bytes_reclaimed": "图片回收空间",
        "image_hit_rate": "图片命中率", "users": "用户",
    }
    totals: dict[str, Any] = {}
    for key, value in totals_raw.items():
        if str(key) == "image_bytes_reclaimed":
            try:
                value = f"{int(value) / 1024 / 1024:.1f} MB"
            except (TypeError, ValueError):
                pass
        totals[total_labels.get(str(key), str(key))] = value
    found = _to_int(totals_raw.get("images_found"), None)
    missing = _to_int(totals_raw.get("images_missing"), None)
    if found is not None and missing is not None and (found + missing) > 0:
        totals["图片命中率"] = f"{found * 100 // (found + missing)}%"
    imported_raw = report.get("imported") if isinstance(
        report.get("imported"), dict) else {}
    imported_labels = {
        "libraries": "媒体库", "items": "条目", "playstates": "播放状态",
        "subtitles": "字幕", "users_created": "新建用户",
        "images_local": "图片本地拷贝", "images_downloaded": "图片下载",
        "images_failed": "图片失败", "images_replaced": "图片缩图替换",
        "images_replacement_failed": "缩图替换失败",
        "image_bytes_reclaimed": "图片回收空间",
    }
    imported: dict[str, Any] = {}
    for key, value in imported_raw.items():
        if isinstance(value, (list, tuple)):
            value = len(value)
        if str(key) == "image_bytes_reclaimed":
            try:
                value = f"{int(value) / 1024 / 1024:.1f} MB"
            except (TypeError, ValueError):
                pass
        imported[imported_labels.get(str(key), str(key))] = value
    unmapped_raw = report.get("unmapped") or []
    unmapped: list[str] = []
    if isinstance(unmapped_raw, (list, tuple)):
        for entry in unmapped_raw[:50]:
            row = _ms_row(entry)
            if row is not None:
                label = (row.get("name") or row.get("path") or row.get("id")
                         or row.get("reason") or "")
                reason = row.get("reason") or ""
                examples = row.get("examples")
                text = f"{label}（{reason}）" if reason and label != reason \
                    else str(label)
                if isinstance(examples, (list, tuple)) and examples:
                    shown = "、".join(str(e) for e in examples[:3])
                    text += f"：{shown}" + (
                        f" 等 {len(examples)} 条" if len(examples) > 3 else "")
                unmapped.append(text)
            else:
                unmapped.append(str(entry))
    warnings = [str(w) for w in (report.get("warnings") or [])][:50]
    return {
        "libraries": libraries,
        "totals": totals,
        "imported": imported,
        "unmapped": unmapped,
        "unmapped_total": len(unmapped_raw) if isinstance(unmapped_raw, (list, tuple)) else 0,
        "warnings": warnings,
        "dry_run": bool(report.get("dry_run")),
    }


MS_AUTO_SCAN_CHOICES = (0, 1, 3, 6, 12, 24)


def _ms_auto_scan_result_text(settings: Any) -> str:
    """上次自动扫描结果文案：时间 · 扫描库数 · 新增条目数（或跳过原因）。"""
    import json as _json

    last_at = sget(settings, "media_auto_scan_last_at", "")
    if not last_at:
        return "尚未执行"
    result: dict[str, Any] = {}
    try:
        parsed = _json.loads(
            sget(settings, "media_auto_scan_last_result", "") or "{}")
        if isinstance(parsed, dict):
            result = parsed
    except (TypeError, ValueError):
        result = {}
    skipped = str(result.get("skipped") or "")
    if skipped == "load":
        return f"{last_at} · 因系统负载高跳过（load {result.get('load', '?')}）"
    if skipped == "disabled":
        return f"{last_at} · 媒体服务端未启用，已跳过"
    if skipped == "license":
        return f"{last_at} · 授权未激活，已跳过"
    return (f"{last_at} · 扫描 {result.get('libraries', 0)} 个库"
            f" · 新增 {result.get('added', 0)} 条")


def _media_server_view(request: Request, settings: Any) -> dict[str, Any]:
    db = _db(request)
    runtime = _ms_runtime(request)
    scan_view = _ms_scan_status_view(runtime)
    libraries: list[dict[str, Any]] = []
    users: list[dict[str, Any]] = []
    api_keys: list[dict[str, Any]] = []
    ms_error = ""
    try:
        for lib in ms_list_libraries(db):
            lib_id = lib.get("id")
            roots = db.ms_library_roots(lib) \
                if hasattr(db, "ms_library_roots") else [
                    str(lib.get("path") or "")]
            coverage = {}
            if hasattr(db, "ms_library_root_coverage"):
                try:
                    coverage = db.ms_library_root_coverage(int(lib_id))
                except Exception:
                    coverage = {}
            libraries.append({
                **lib,
                "lib_type": str(lib.get("lib_type") or lib.get("type")
                                or lib.get("collection_type") or "mixed"),
                "root_paths": roots,
                "root_paths_text": "\n".join(roots),
                "uncovered_count": int(coverage.get("uncovered") or 0),
                "item_count": (lib.get("item_count")
                               if lib.get("item_count") is not None
                               else ms_library_item_count(db, lib_id)),
                "scan_status": scan_view.get(str(lib_id)) or "",
            })
        for user in ms_list_users(db):
            users.append({
                "id": user.get("id"),
                "name": str(user.get("name") or user.get("username") or ""),
                "is_admin": bool(user.get("is_admin")),
                "has_password": bool(user.get("password_hash")
                                     or user.get("has_password")),
            })
        for key in ms_list_api_keys(db):
            api_keys.append({
                "id": key.get("id"),
                "name": str(key.get("name") or ""),
                "created_at": str(key.get("created_at") or ""),
                "last_used_at": str(key.get("last_used_at") or ""),
                "revoked": bool(key.get("revoked")),
            })
    except Exception as exc:
        ms_error = f"媒体服务端数据读取失败：{exc}"
        logger.exception("媒体服务端设置视图构建失败")
    import_state = getattr(request.app.state, "ms_import_state", None) or {}
    # 新生成的 API Key 明文只显示一次：取出后立即清除暂存
    new_api_key = getattr(request.app.state, "ms_new_api_key", None)
    if new_api_key is not None:
        request.app.state.ms_new_api_key = None
    auto_scan_hours = sget_int(settings, "media_auto_scan_hours", 6)
    if auto_scan_hours not in MS_AUTO_SCAN_CHOICES:
        auto_scan_hours = 6
    people_status: dict[str, Any] = {}
    status_fn = getattr(runtime, "people_backfill_status", None) \
        if runtime is not None else None
    if callable(status_fn):
        try:
            people_status = status_fn() or {}
        except Exception:
            people_status = {}
    elif hasattr(db, "ms_people_stats"):
        try:
            people_status = db.ms_people_stats() or {}
        except Exception:
            people_status = {}
    people_text = ""
    if people_status:
        people_text = (
            f"作品 {people_status.get('works', 0)} 部"
            f" · 已拉取 {people_status.get('fetched', 0)}"
            f" · 待拉取 {people_status.get('pending', 0)}"
            f" · 人物 {people_status.get('people', 0)} 位"
            f" · 链接 {people_status.get('links', 0)} 条"
            + (" · 回填运行中" if people_status.get("running") else ""))
    return {
        "ms_enabled": sget_bool(settings, "media_server_enabled", True),
        "ms_port": sget_int(settings, "media_server_port", 8140),
        "ms_name": sget(settings, "media_server_name", "Tesee") or "Tesee",
        "ms_server_id": sget(settings, "media_server_id", ""),
        "ms_runtime_ready": runtime is not None,
        "ms_runtime_port": getattr(runtime, "port", None) if runtime else None,
        "ms_scan_status_all": scan_view.get("_all", ""),
        "ms_auto_scan_hours": auto_scan_hours,
        "ms_image_size_mode": (
            sget(settings, "media_image_size_mode", "sized")
            .strip().lower()
            if sget(settings, "media_image_size_mode", "sized")
            .strip().lower() in ("sized", "compact", "original")
            else "sized"),
        "ms_image_webp": sget_bool(settings, "media_image_webp", True),
        **_ms_image_maint_view(request, settings),
        "ms_auto_scan_choices": MS_AUTO_SCAN_CHOICES,
        "ms_auto_scan_last": _ms_auto_scan_result_text(settings),
        "ms_auto_scan_next_at": sget(settings, "media_auto_scan_next_at", ""),
        "ms_people_status": people_status,
        "ms_people_status_text": people_text,
        "ms_api_keys": api_keys,
        "ms_new_api_key": new_api_key,
        "ms_libraries": libraries,
        "ms_users": users,
        "ms_lib_types": MS_LIB_TYPES,
        "ms_lib_type_labels": MS_LIB_TYPE_LABELS,
        "ms_error": ms_error,
        "ms_import_running": bool(import_state.get("running")),
        "ms_import_report": _ms_import_report_view(
            getattr(request.app.state, "ms_import_report", None)),
        "ms_import_error": str(import_state.get("error") or ""),
        "ms_import_db_path": str(import_state.get("db_path")
                                 or "/data/emby-import/library.db"),
        "ms_import_metadata_dir": str(import_state.get("metadata_dir")
                                      or "/data/emby-import/metadata"),
        "ms_import_target_user": str(import_state.get("target_user") or ""),
        "ms_scan_api_guangya": sget_bool(
            settings, "media_scan_api_guangya", True),
        "ms_guangya_mount_prefix": sget(
            settings, "media_guangya_mount_prefix", "/media/光鸭云盘")
        or "/media/光鸭云盘",
        "ms_scan_api_115": sget_bool(
            settings, "media_scan_api_115", True),
        "ms_p115_mount_prefix": sget(
            settings, "media_p115_mount_prefix", "/media/115open")
        or "/media/115open",
        "ms_p115_compare_running": bool(
            (getattr(request.app.state, "ms_p115_compare_state", None)
             or {}).get("running")),
        "ms_p115_compare_report": getattr(
            request.app.state, "ms_p115_compare_report", None),
        "ms_p115_compare_last_at": sget(
            settings, "p115_compare_last_at", ""),
        "ms_p115_compare_last_result": sget(
            settings, "p115_compare_last_result", ""),
        "ms_compare_running": bool(
            (getattr(request.app.state, "ms_compare_state", None)
             or {}).get("running")),
        "ms_compare_report": getattr(
            request.app.state, "ms_compare_report", None),
        "ms_compare_last_at": sget(
            settings, "guangya_compare_last_at", ""),
        "ms_compare_last_result": sget(
            settings, "guangya_compare_last_result", ""),
    }


def _ms_image_maint_view(
    request: Request, settings: Any,
) -> dict[str, Any]:
    """图片统计/孤儿/WebP 小节视图（只读 settings 缓存，不全盘扫）。"""
    from .mediaserver.image_maint import human_bytes, load_image_stats_cache
    from .mediaserver.tmdb_meta import webp_supported

    stats = load_image_stats_cache(settings)
    stats_view: dict[str, Any] = {}
    if stats:
        stats_view = {
            **stats,
            "total_bytes_text": human_bytes(int(stats.get("total_bytes") or 0)),
            "orphan_bytes_text": human_bytes(int(stats.get("orphan_bytes") or 0)),
            "referenced_bytes_text": human_bytes(
                int(stats.get("referenced_bytes") or 0)),
            "by_kind_rows": [
                {"kind": k, "files": v.get("files", 0),
                 "bytes_text": human_bytes(int(v.get("bytes") or 0))}
                for k, v in sorted((stats.get("by_kind") or {}).items())],
            "by_ext_rows": [
                {"ext": k, "files": v.get("files", 0),
                 "bytes_text": human_bytes(int(v.get("bytes") or 0))}
                for k, v in sorted((stats.get("by_ext") or {}).items())],
            "by_dir_rows": [
                {"dir": k, "files": v.get("files", 0),
                 "bytes_text": human_bytes(int(v.get("bytes") or 0))}
                for k, v in sorted(
                    (stats.get("by_dir") or {}).items(),
                    key=lambda kv: -int(kv[1].get("bytes") or 0))[:8]],
        }
    try:
        webp_prog = settings.get_json("image_webp_progress", None) or {}
    except Exception:
        webp_prog = {}
    if not isinstance(webp_prog, dict):
        webp_prog = {}
    sample = webp_prog.get("sample") or {}
    webp_view = {
        **webp_prog,
        "bytes_reclaimed_text": human_bytes(
            int(webp_prog.get("bytes_reclaimed") or 0)),
        "sample_text": (
            f"抽样 {sample.get('sampled', 0)} 张："
            f"{human_bytes(int(sample.get('bytes_before') or 0))} → "
            f"{human_bytes(int(sample.get('bytes_after') or 0))}"
            f"（省 {sample.get('saved_pct', 0)}%）"
            if sample.get("sampled") else ""),
    }
    return {
        "ms_image_stats": stats_view,
        "ms_webp_supported": webp_supported(),
        "ms_webp_progress": webp_view,
        "ms_webp_running": bool(webp_prog.get("running")),
    }


@router.post("/settings/media-server/save")
async def settings_media_server_save(request: Request):
    form = await request.form()
    settings = _settings(request)
    enabled = "1" if str(form.get("media_server_enabled") or "").strip().lower() \
        in ("1", "true", "yes", "on") else "0"
    port = _to_int(str(form.get("media_server_port") or "").strip(), None)
    if port is None or not (1 <= port <= 65535):
        return _redirect_anchor("media-server", err="端口须为 1–65535 的整数")
    name = str(form.get("media_server_name") or "").strip() or "Tesee"
    auto_scan_raw = form.get("media_auto_scan_hours")
    auto_scan_hours = None
    if auto_scan_raw is not None and str(auto_scan_raw).strip() != "":
        auto_scan_hours = _to_int(str(auto_scan_raw).strip(), None)
        if auto_scan_hours not in MS_AUTO_SCAN_CHOICES:
            return _redirect_anchor(
                "media-server",
                err="自动扫描间隔须为 0（关）/1/3/6/12/24 小时之一")
    image_size_mode_raw = form.get("media_image_size_mode")
    image_size_mode = None
    if image_size_mode_raw is not None \
            and str(image_size_mode_raw).strip() != "":
        image_size_mode = str(image_size_mode_raw).strip().lower()
        if image_size_mode not in ("sized", "compact", "original"):
            return _redirect_anchor(
                "media-server",
                err="图片尺寸模式须为 sized（展示尺寸）/compact（省空间）"
                    "/original（原图）")
    mount_prefix = str(
        form.get("media_guangya_mount_prefix") or "").strip()
    if mount_prefix and not mount_prefix.startswith("/"):
        return _redirect_anchor(
            "media-server", err="光鸭挂载前缀须为绝对路径（以 / 开头）")
    p115_mount_prefix = str(
        form.get("media_p115_mount_prefix") or "").strip()
    if p115_mount_prefix and not p115_mount_prefix.startswith("/"):
        return _redirect_anchor(
            "media-server", err="115 挂载前缀须为绝对路径（以 / 开头）")
    old_enabled = sget(settings, "media_server_enabled", "1")
    old_port = sget_int(settings, "media_server_port", 8140)
    sset(settings, "media_server_enabled", enabled)
    sset(settings, "media_server_port", str(port))
    sset(settings, "media_server_name", name)
    if auto_scan_hours is not None:
        sset(settings, "media_auto_scan_hours", str(auto_scan_hours))
    if image_size_mode is not None:
        sset(settings, "media_image_size_mode", image_size_mode)
    if "media_image_webp_present" in form:
        sset(settings, "media_image_webp",
             "1" if str(form.get("media_image_webp") or "")
             .strip().lower() in ("1", "true", "yes", "on") else "0")
    if "media_scan_api_guangya_present" in form:
        sset(settings, "media_scan_api_guangya",
             "1" if str(form.get("media_scan_api_guangya") or "")
             .strip().lower() in ("1", "true", "yes", "on") else "0")
    if mount_prefix:
        sset(settings, "media_guangya_mount_prefix",
             "/" + mount_prefix.strip("/"))
    if "media_scan_api_115_present" in form:
        sset(settings, "media_scan_api_115",
             "1" if str(form.get("media_scan_api_115") or "")
             .strip().lower() in ("1", "true", "yes", "on") else "0")
    if p115_mount_prefix:
        sset(settings, "media_p115_mount_prefix",
             "/" + p115_mount_prefix.strip("/"))
    if not sget(settings, "media_server_id", ""):
        import uuid

        sset(settings, "media_server_id", uuid.uuid4().hex)
    if enabled != old_enabled or port != old_port:
        return _redirect_anchor(
            "media-server",
            msg="媒体服务端设置已保存：开关/端口变更需重启 Tesee 后生效"
                "（监听端口在启动时绑定）")
    return _redirect_anchor("media-server", msg="媒体服务端设置已保存")


@router.post("/settings/media-server/images/scan")
async def settings_ms_images_scan(request: Request):
    """孤儿图片扫描（只读）：刷新统计缓存并报告孤儿数/字节。"""
    import asyncio

    from .mediaserver.image_maint import (
        human_bytes, refresh_image_stats_cache)

    settings = _settings(request)
    try:
        stats = await asyncio.to_thread(
            refresh_image_stats_cache, _db(request),
            request.app.state.data_dir, settings)
    except Exception as exc:
        logger.exception("孤儿图片扫描失败")
        return _redirect_anchor("media-server", err=f"扫描失败：{exc}")
    return _redirect_anchor(
        "media-server",
        msg=f"扫描完成：共 {stats.get('total_files', 0)} 张图片"
            f"（{human_bytes(int(stats.get('total_bytes') or 0))}），"
            f"孤儿 {stats.get('orphan_files', 0)} 张"
            f"（{human_bytes(int(stats.get('orphan_bytes') or 0))}）")


@router.post("/settings/media-server/images/delete-orphans")
async def settings_ms_images_delete_orphans(request: Request):
    """直接删除孤儿图片（先落盘 manifest 备查，删后报回收）。"""
    import asyncio

    from .mediaserver.image_maint import (
        delete_orphans, human_bytes, refresh_image_stats_cache)

    settings = _settings(request)
    try:
        result = await asyncio.to_thread(
            delete_orphans, _db(request),
            request.app.state.data_dir)
        await asyncio.to_thread(
            refresh_image_stats_cache, _db(request),
            request.app.state.data_dir, settings)
    except Exception as exc:
        logger.exception("孤儿图片删除失败")
        return _redirect_anchor("media-server", err=f"删除失败：{exc}")
    msg = (f"已删除孤儿图片 {result['deleted']} 张，回收 "
           f"{human_bytes(int(result['bytes_reclaimed']))}；"
           f"删除清单已存 {Path(str(result['manifest'])).name}")
    if result["failed"]:
        msg += f"；{len(result['failed'])} 张删除失败已跳过（见清单）"
    return _redirect_anchor("media-server", msg=msg)


@router.post("/settings/media-server/images/webp/start")
async def settings_ms_images_webp_start(request: Request):
    """启动存量图片批量转 WebP（后台线程，进度落 settings）。"""
    import asyncio

    from .mediaserver.image_maint import run_webp_batch
    from .mediaserver.tmdb_meta import webp_supported

    settings = _settings(request)
    if not webp_supported():
        return _redirect_anchor(
            "media-server",
            err="Pillow 无 WebP 支持，批量转换不可用（新下载亦降级）")
    existing = getattr(request.app.state, "image_webp_task", None)
    if existing is not None and not existing.done():
        return _redirect_anchor("media-server", msg="WebP 批量转换已在运行")
    sset(settings, "image_webp_stop", "0")

    async def _run() -> None:
        try:
            await asyncio.to_thread(
                run_webp_batch, _db(request),
                request.app.state.data_dir, settings)
        except Exception:
            logger.exception("WebP 批量转换失败")

    request.app.state.image_webp_task = asyncio.create_task(_run())
    return _redirect_anchor(
        "media-server",
        msg="WebP 批量转换已启动：先抽样测收益，再逐张转换"
            "（转后更小才替换），进度见下方小节")


@router.post("/settings/media-server/images/webp/stop")
async def settings_ms_images_webp_stop(request: Request):
    sset(_settings(request), "image_webp_stop", "1")
    return _redirect_anchor(
        "media-server", msg="已请求停止 WebP 转换（当前文件处理完后停）")


@router.post("/settings/system/cleanup")
async def settings_system_cleanup(request: Request):
    """日志与数据清理：item=<key> 单项，item=all 全部。"""
    import asyncio

    from .maintenance import run_cleanup
    from .mediaserver.image_maint import human_bytes

    form = await request.form()
    item = str(form.get("item") or "all").strip()
    settings = _settings(request)
    keys = None if item == "all" else [item]
    try:
        results = await asyncio.to_thread(
            run_cleanup, _db(request), request.app.state.data_dir,
            settings, keys)
    except Exception as exc:
        logger.exception("数据清理失败")
        return _redirect_anchor("system", err=f"清理失败：{exc}")
    labels = {
        "log_files": "日志文件", "history": "归档历史",
        "transfers": "转存记录", "staging": "暂存记录",
        "discover_cache": "发现页缓存", "redia_cache": "直链缓存",
        "orphan_manifests": "孤儿删除清单",
    }
    parts = []
    for key, res in results.items():
        text = f"{labels.get(key, key)} {res['deleted']}"
        if res.get("bytes"):
            text += f"（{human_bytes(int(res['bytes']))}）"
        parts.append(text)
    return _redirect_anchor(
        "system", msg="清理完成：" + ("；".join(parts) if parts else "无可清理项"))


def _ms_library_form(form: Any) -> tuple[dict[str, Any] | None, str]:
    name = str(form.get("name") or "").strip()
    lib_type = str(form.get("lib_type") or "mixed").strip().lower()
    if lib_type not in MS_LIB_TYPES:
        lib_type = "mixed"
    if not name:
        return None, "媒体库名称不能为空"
    # 多根：一行一个根路径（root_paths）；旧单行 path 字段兼容
    roots: list[str] = []
    raw_roots = str(form.get("root_paths") or "")
    for line in raw_roots.splitlines():
        root = line.strip().rstrip("/")
        if root and root not in roots:
            roots.append(root)
    if not roots:
        path = str(form.get("path") or "").strip().rstrip("/")
        if path:
            roots = [path]
    if not roots:
        return None, "媒体库根路径不能为空（每行一个）"
    for root in roots:
        if not root.startswith("/"):
            return None, f"根路径须为绝对路径：{root}"
    data = {
        "name": name, "path": roots[0], "root_paths": roots,
        "lib_type": lib_type,
        "type": lib_type, "collection_type": lib_type,
    }
    return data, ""


async def _ms_root_warnings(request: Request, roots: list[str]) -> list[str]:
    """保存前根可达性检查：挂载根查目录、光鸭根查 API；只警告不拦截。"""
    from pathlib import Path as _Path

    from .mediaserver.guangya_scan import (
        cloud_rel_path,
        detect_guangya_prefix,
        guangya_api_base,
    )

    settings = _settings(request)
    warnings: list[str] = []
    runtime = getattr(request.app.state, "mediaserver", None)
    for root in roots:
        from .mediaserver.p115_scan import detect_p115_prefix

        p115_prefix = detect_p115_prefix(root, settings)
        if p115_prefix is not None and runtime is not None:
            try:
                from .mediaserver.p115_scan import (
                    _resolve_dir_id_version,
                    p115_api_base,
                )

                client = runtime._p115_client()
                await _resolve_dir_id_version(
                    client, cloud_rel_path(root, p115_prefix),
                    api_base=p115_api_base(p115_prefix, settings))
            except Exception as exc:  # noqa: BLE001
                warnings.append(
                    f"115 根 {root} API 不可达（{exc}），已保存，"
                    "扫描时将跳过该根且不删除其条目")
            continue
        prefix = detect_guangya_prefix(root, settings)
        if prefix is not None and runtime is not None:
            try:
                from .mediaserver.guangya_scan import _resolve_dir_id

                client = runtime._guangya_client()
                await _resolve_dir_id(
                    client, cloud_rel_path(root, prefix),
                    api_base=guangya_api_base(prefix, settings))
            except Exception as exc:  # noqa: BLE001
                warnings.append(
                    f"光鸭根 {root} API 不可达（{exc}），已保存，"
                    "扫描时将跳过该根且不删除其条目")
            continue
        if not _Path(root).is_dir():
            warnings.append(
                f"根路径 {root} 目录不存在，已保存，"
                "扫描时将跳过该根且不删除其条目")
    return warnings


@router.post("/settings/media-server/libraries")
async def settings_media_server_library_create(request: Request):
    form = await request.form()
    data, err = _ms_library_form(form)
    if err:
        return _redirect_anchor("media-server", err=err)
    try:
        ms_create_library(_db(request), data or {})
    except Exception as exc:
        logger.exception("媒体库创建失败")
        return _redirect_anchor("media-server", err=f"媒体库创建失败：{exc}")
    warnings = await _ms_root_warnings(
        request, list((data or {}).get("root_paths") or []))
    msg = "媒体库已添加，可点「立即扫描」入库"
    if warnings:
        msg += "；注意：" + "；".join(warnings)
    return _redirect_anchor("media-server", msg=msg)


@router.post("/settings/media-server/libraries/{library_id}/update")
async def settings_media_server_library_update(request: Request, library_id: int):
    form = await request.form()
    data, err = _ms_library_form(form)
    if err:
        return _redirect_anchor("media-server", err=err)
    try:
        ms_update_library(_db(request), library_id, data or {})
    except Exception as exc:
        logger.exception("媒体库更新失败")
        return _redirect_anchor("media-server", err=f"媒体库更新失败：{exc}")
    warnings = await _ms_root_warnings(
        request, list((data or {}).get("root_paths") or []))
    msg = "媒体库已更新"
    if warnings:
        msg += "；注意：" + "；".join(warnings)
    return _redirect_anchor("media-server", msg=msg)


@router.post("/settings/media-server/libraries/{library_id}/delete")
async def settings_media_server_library_delete(request: Request, library_id: int):
    try:
        ms_delete_library(_db(request), library_id)
    except Exception as exc:
        logger.exception("媒体库删除失败")
        return _redirect_anchor("media-server", err=f"媒体库删除失败：{exc}")
    return _redirect_anchor("media-server", msg="媒体库已删除")


@router.post("/settings/media-server/libraries/{library_id}/scan")
async def settings_media_server_library_scan(request: Request, library_id: int):
    runtime = _ms_runtime(request)
    if runtime is None:
        return _redirect_anchor(
            "media-server",
            err="媒体服务端运行时未就绪，无法扫描（请确认已启用并重启 Tesee）")
    try:
        result = runtime.scan_library_async(library_id)
        if inspect.isawaitable(result):
            result = await result
    except Exception as exc:
        logger.exception("媒体库扫描启动失败")
        return _redirect_anchor("media-server", err=f"扫描启动失败：{exc}")
    if isinstance(result, dict) and result.get("status") == "already_running":
        return _redirect_anchor(
            "media-server",
            msg="该媒体库正在扫描中，已排队：当前扫描结束后自动补跑一次"
                "（进度见扫描状态，刷新页面查看）")
    return _redirect_anchor(
        "media-server", msg="扫描已启动，进度见各媒体库的扫描状态（刷新页面查看）")


@router.post("/settings/media-server/people-backfill")
async def settings_media_server_people_backfill(request: Request):
    runtime = _ms_runtime(request)
    starter = getattr(runtime, "start_people_backfill", None) \
        if runtime is not None else None
    if not callable(starter):
        return _redirect_anchor(
            "media-server",
            err="媒体服务端运行时未就绪，无法启动演职员回填")
    try:
        started = starter()
    except Exception as exc:
        logger.exception("演职员回填启动失败")
        return _redirect_anchor(
            "media-server", err=f"演职员回填启动失败：{exc}")
    if started:
        return _redirect_anchor(
            "media-server",
            msg="演职员回填已启动，进度见下方回填状态（刷新页面查看）")
    return _redirect_anchor(
        "media-server", msg="演职员回填正在运行中，进度见下方回填状态")


@router.post("/settings/media-server/users")
async def settings_media_server_user_create(request: Request):
    form = await request.form()
    name = str(form.get("name") or form.get("username") or "").strip()
    password = str(form.get("password") or "")
    if not name:
        return _redirect_anchor("media-server", err="媒体用户名不能为空")
    if len(password) < 4:
        return _redirect_anchor("media-server", err="媒体用户密码至少 4 位")
    try:
        password_hash = await asyncio.to_thread(hash_password, password)
        ms_create_user(_db(request), {
            "name": name, "username": name, "password_hash": password_hash,
        })
    except Exception as exc:
        logger.exception("媒体用户创建失败")
        return _redirect_anchor("media-server", err=f"媒体用户创建失败：{exc}")
    return _redirect_anchor("media-server", msg="媒体用户已添加")


@router.post("/settings/media-server/users/{user_id}/password")
async def settings_media_server_user_password(request: Request, user_id: int):
    form = await request.form()
    password = str(form.get("password") or "")
    if len(password) < 4:
        return _redirect_anchor("media-server", err="新密码至少 4 位")
    try:
        password_hash = await asyncio.to_thread(hash_password, password)
        ms_update_user(_db(request), user_id, {"password_hash": password_hash})
    except Exception as exc:
        logger.exception("媒体用户改密失败")
        return _redirect_anchor("media-server", err=f"改密失败：{exc}")
    return _redirect_anchor("media-server", msg="媒体用户密码已更新")


@router.post("/settings/media-server/users/{user_id}/delete")
async def settings_media_server_user_delete(request: Request, user_id: int):
    try:
        ms_delete_user(_db(request), user_id)
    except Exception as exc:
        logger.exception("媒体用户删除失败")
        return _redirect_anchor("media-server", err=f"媒体用户删除失败：{exc}")
    return _redirect_anchor("media-server", msg="媒体用户已删除")


@router.post("/settings/media-server/api-keys")
async def settings_media_server_api_key_create(request: Request):
    form = await request.form()
    name = str(form.get("name") or "").strip()
    if not name:
        return _redirect_anchor("media-server", err="API Key 名称不能为空")
    try:
        _key_id, raw_key = ms_create_api_key(_db(request), name)
    except Exception as exc:
        logger.exception("API Key 生成失败")
        return _redirect_anchor("media-server", err=f"API Key 生成失败：{exc}")
    # 明文只暂存于内存供下一次设置页渲染显示一次，绝不落库/写日志/进 URL
    request.app.state.ms_new_api_key = {"name": name, "key": raw_key}
    return _redirect_anchor(
        "media-server", msg="API Key 已生成，明文仅显示一次，请立即复制保存")


@router.post("/settings/media-server/api-keys/{key_id}/revoke")
async def settings_media_server_api_key_revoke(request: Request, key_id: int):
    try:
        ms_revoke_api_key(_db(request), key_id)
    except Exception as exc:
        logger.exception("API Key 吊销失败")
        return _redirect_anchor("media-server", err=f"API Key 吊销失败：{exc}")
    return _redirect_anchor("media-server", msg="API Key 已吊销")


# ---------------------------------------------------------------------------
# 归档触发（CloudDrive2 webhook / 定时轮询）：分组视图与保存端点
# ---------------------------------------------------------------------------

def _tg_link_bot_recent(settings: Any) -> list[dict[str, Any]]:
    """TG 收链接机器人最近转存记录（settings JSON，最多展示 5 条）。"""
    import json as _json

    try:
        items = _json.loads(sget(settings, "tg_link_bot_recent", "[]") or "[]")
    except (TypeError, ValueError):
        return []
    if not isinstance(items, list):
        return []
    return [item for item in items if isinstance(item, dict)][:5]


def _archive_trigger_view(request: Request, settings: Any) -> dict[str, Any]:
    from .archive_trigger import SOURCE_LABELS

    db = _db(request)
    coordinator = getattr(request.app.state, "archive_trigger", None)
    status: dict[str, Any] = {}
    if coordinator is not None:
        try:
            status = coordinator.status() or {}
        except Exception:
            logger.exception("归档触发状态读取失败")
            status = {}
    task_states = status.get("tasks") or {}
    rows: list[dict[str, Any]] = []
    try:
        tasks = db.list_tasks()
    except Exception:
        tasks = []
    for task in tasks:
        task_id = task.get("id")
        state = task_states.get(str(task_id)) or {}
        interval = task.get("interval_minutes")
        source = str(task.get("last_trigger_source") or "")
        rows.append({
            "id": task_id,
            "name": str(task.get("name") or ""),
            "enabled": bool(task.get("enabled")),
            "dry_run": bool(task.get("dry_run")),
            "interval_minutes": 5 if interval is None else int(interval),
            "last_trigger_at": str(task.get("last_trigger_at") or ""),
            "last_trigger_source": source,
            "last_trigger_label": SOURCE_LABELS.get(source, source),
            "running": bool(state.get("running")),
            "pending": bool(state.get("pending")),
        })
    prefix_map_text = sget(settings, "cd2_path_prefix_map", "")
    try:
        import json as _json

        parsed_map = _json.loads(prefix_map_text or "{}")
        if isinstance(parsed_map, dict) and parsed_map:
            prefix_map_text = _json.dumps(
                parsed_map, ensure_ascii=False, indent=2)
    except (TypeError, ValueError):
        pass
    return {
        "cd2_forward_url": sget(settings, "cd2_webhook_forward_url", ""),
        "cd2_forward_enabled": bool(
            sget(settings, "cd2_webhook_forward_url", "").strip()),
        "cd2_token_set": is_set(settings, "cd2_webhook_token"),
        "cd2_prefix_map": prefix_map_text,
        "cd2_webhook_last_at": sget(settings, "cd2_webhook_last_at", ""),
        "cd2_webhook_last_tasks": status.get("webhook_last_tasks") or [],
        "cd2_tasks": rows,
        "archive_api_guangya": sget_bool(
            settings, "archive_api_guangya", True),
        "gy_compare_running": bool(
            (getattr(request.app.state, "gy_compare_state", None)
             or {}).get("running")),
        "gy_compare_report": getattr(
            request.app.state, "gy_compare_report", None),
        "gy_compare_last_at": sget(settings, "gy_compare_last_at", ""),
        "gy_compare_last_result": sget(
            settings, "gy_compare_last_result", ""),
        "archive_api_115": sget_bool(
            settings, "archive_api_115", True),
        "p115_compare_running": bool(
            (getattr(request.app.state, "p115_compare_state", None)
             or {}).get("running")),
        "p115_compare_report": getattr(
            request.app.state, "p115_compare_report", None),
        "p115_compare_last_at": sget(
            settings, "p115_archive_compare_last_at", ""),
        "p115_compare_last_result": sget(
            settings, "p115_archive_compare_last_result", ""),
    }


@router.post("/settings/archive-trigger/save")
async def settings_archive_trigger_save(request: Request):
    form = await request.form()
    settings = _settings(request)
    forward_url = str(form.get("cd2_webhook_forward_url") or "").strip()
    if forward_url and not forward_url.startswith(("http://", "https://")):
        return _redirect_anchor(
            "archive-trigger", err="转发地址须以 http:// 或 https:// 开头")
    prefix_map_raw = str(form.get("cd2_path_prefix_map") or "").strip()
    if prefix_map_raw:
        import json as _json

        try:
            parsed = _json.loads(prefix_map_raw)
            if not isinstance(parsed, dict) or not parsed:
                raise ValueError("not a non-empty object")
        except (TypeError, ValueError):
            return _redirect_anchor(
                "archive-trigger",
                err='路径前缀映射须为 JSON 对象，如 '
                    '{"/115open": "/CloudNAS/115open"}')
    sset(settings, "cd2_webhook_forward_url", forward_url)
    if prefix_map_raw:
        sset(settings, "cd2_path_prefix_map", prefix_map_raw)
    if str(form.get("cd2_webhook_token_clear") or "") == "1":
        sset_secret(settings, "cd2_webhook_token", "")
    else:
        token = str(form.get("cd2_webhook_token") or "")
        if token:
            sset_secret(settings, "cd2_webhook_token", token)
    if "archive_api_guangya_present" in form:
        sset(settings, "archive_api_guangya",
             "1" if str(form.get("archive_api_guangya") or "")
             .strip().lower() in ("1", "true", "yes", "on") else "0")
    if "archive_api_115_present" in form:
        sset(settings, "archive_api_115",
             "1" if str(form.get("archive_api_115") or "")
             .strip().lower() in ("1", "true", "yes", "on") else "0")
    return _redirect_anchor("archive-trigger", msg="归档触发设置已保存")


async def _run_gy_compare(request: Request) -> None:
    """后台 GY 对照：光鸭任务挂载计划 vs API 计划（只算计划不执行）。"""
    from datetime import datetime, timezone

    from .guangya_archive import compare_archive_plans, guangya_archive_prefix
    from .parser import extract_tmdb_hint
    from .recognize import recognize

    state = request.app.state.gy_compare_state
    settings = _settings(request)
    db = _db(request)
    try:
        from .ai import AIClient
        from .tmdb import TMDBClient
        from .tesee.clients.guangya import GuangyaClient

        client = GuangyaClient(settings)
        tmdb = TMDBClient(sget_secret(settings, "tmdb_api_key"))
        reports: list[dict] = []
        for task in db.list_tasks():
            if guangya_archive_prefix(task, settings) is None:
                continue
            use_ai = str(task.get("use_ai", 1)).strip().lower() not in (
                "0", "false", "no", "off")
            ai = AIClient(
                sget(settings, "ai_base_url", ""),
                sget(settings, "ai_model", ""),
                sget_secret(settings, "ai_api_key"),
            ) if use_ai else None

            async def _recognizer(name: str, path: str, _ai=ai,
                                  _use_ai=use_ai):
                return await recognize(
                    name, extract_tmdb_hint(path), tmdb, _ai,
                    use_ai=_use_ai)

            try:
                reports.append(await compare_archive_plans(
                    task, settings, client, _recognizer))
            except Exception as exc:  # noqa: BLE001
                reports.append({
                    "ok": False,
                    "task_name": str(task.get("name") or ""),
                    "error": str(exc),
                })
        if not reports:
            reports = [{"ok": False, "task_name": "（无光鸭任务）",
                        "error": "没有 watch_dir 位于光鸭前缀下的归档任务"}]
        request.app.state.gy_compare_report = reports
        parts = []
        for rep in reports:
            if not rep.get("ok"):
                parts.append(
                    f"{rep.get('task_name') or '任务'}：失败（{rep.get('error')}）")
            else:
                parts.append(
                    f"{rep.get('task_name')}：挂载 {rep.get('mount_count', 0)} / "
                    f"API {rep.get('api_count', 0)}，仅挂载 "
                    f"{rep.get('only_mount_count', 0)}、仅API "
                    f"{rep.get('only_api_count', 0)}、计划不一致 "
                    f"{rep.get('plan_mismatch_count', 0)}"
                    + ("，一致" if rep.get("consistent") else "，有差异"))
        sset(settings, "gy_compare_last_at",
             datetime.now(timezone.utc).astimezone().isoformat(
                 timespec="seconds"))
        sset(settings, "gy_compare_last_result", "；".join(parts))
    except Exception as exc:  # noqa: BLE001
        logger.exception("GY 对照失败")
        state["error"] = f"GY 对照失败：{exc}"
    finally:
        state["running"] = False


@router.post("/settings/archive-trigger/gy-compare")
async def settings_archive_trigger_gy_compare(request: Request):
    state = getattr(request.app.state, "gy_compare_state", None)
    if state is None:
        state = {"running": False, "error": ""}
        request.app.state.gy_compare_state = state
    if state.get("running"):
        return _redirect_anchor(
            "archive-trigger", err="GY 对照正在运行，请稍后再看结果")
    state["running"] = True
    state["error"] = ""
    asyncio.create_task(_run_gy_compare(request))
    return _redirect_anchor(
        "archive-trigger",
        msg="GY 对照已在后台启动（逐个识别待归档文件，需一些时间），"
            "完成后本节显示结果")


@router.get("/settings/archive-trigger/gy-compare/status")
async def settings_archive_trigger_gy_compare_status(request: Request):
    state = getattr(request.app.state, "gy_compare_state", None) or {}
    return JSONResponse({
        "running": bool(state.get("running")),
        "error": str(state.get("error") or ""),
        "has_report": bool(
            getattr(request.app.state, "gy_compare_report", None)),
    })


async def _run_p115_archive_compare(request: Request) -> None:
    """后台 115 对照：115 任务挂载计划 vs API 计划（只算计划不执行）。"""
    from datetime import datetime, timezone

    from .p115_archive import compare_archive_plans, p115_archive_prefix
    from .parser import extract_tmdb_hint
    from .recognize import recognize

    state = request.app.state.p115_compare_state
    settings = _settings(request)
    db = _db(request)
    try:
        from .ai import AIClient
        from .tmdb import TMDBClient
        from .tesee.clients.p115 import P115Client

        client = P115Client(settings)
        tmdb = TMDBClient(sget_secret(settings, "tmdb_api_key"))
        reports: list[dict] = []
        for task in db.list_tasks():
            if p115_archive_prefix(task, settings) is None:
                continue
            use_ai = str(task.get("use_ai", 1)).strip().lower() not in (
                "0", "false", "no", "off")
            ai = AIClient(
                sget(settings, "ai_base_url", ""),
                sget(settings, "ai_model", ""),
                sget_secret(settings, "ai_api_key"),
            ) if use_ai else None

            async def _recognizer(name: str, path: str, _ai=ai,
                                  _use_ai=use_ai):
                return await recognize(
                    name, extract_tmdb_hint(path), tmdb, _ai,
                    use_ai=_use_ai)

            try:
                reports.append(await compare_archive_plans(
                    task, settings, client, _recognizer))
            except Exception as exc:  # noqa: BLE001
                reports.append({
                    "ok": False,
                    "task_name": str(task.get("name") or ""),
                    "error": str(exc),
                })
        if not reports:
            reports = [{"ok": False, "task_name": "（无 115 任务）",
                        "error": "没有 watch_dir 位于 115 前缀下的归档任务"}]
        request.app.state.p115_compare_report = reports
        parts = []
        for rep in reports:
            if not rep.get("ok"):
                parts.append(
                    f"{rep.get('task_name') or '任务'}：失败（{rep.get('error')}）")
            else:
                parts.append(
                    f"{rep.get('task_name')}：挂载 {rep.get('mount_count', 0)} / "
                    f"API {rep.get('api_count', 0)}，仅挂载 "
                    f"{rep.get('only_mount_count', 0)}、仅API "
                    f"{rep.get('only_api_count', 0)}、计划不一致 "
                    f"{rep.get('plan_mismatch_count', 0)}"
                    + ("，一致" if rep.get("consistent") else "，有差异"))
        sset(settings, "p115_archive_compare_last_at",
             datetime.now(timezone.utc).astimezone().isoformat(
                 timespec="seconds"))
        sset(settings, "p115_archive_compare_last_result", "；".join(parts))
    except Exception as exc:  # noqa: BLE001
        logger.exception("115 归档对照失败")
        state["error"] = f"115 对照失败：{exc}"
    finally:
        state["running"] = False


@router.post("/settings/archive-trigger/p115-compare")
async def settings_archive_trigger_p115_compare(request: Request):
    state = getattr(request.app.state, "p115_compare_state", None)
    if state is None:
        state = {"running": False, "error": ""}
        request.app.state.p115_compare_state = state
    if state.get("running"):
        return _redirect_anchor(
            "archive-trigger", err="115 对照正在运行，请稍后再看结果")
    state["running"] = True
    state["error"] = ""
    asyncio.create_task(_run_p115_archive_compare(request))
    return _redirect_anchor(
        "archive-trigger",
        msg="115 对照已在后台启动（逐个识别待归档文件，需一些时间），"
            "完成后本节显示结果")


@router.get("/settings/archive-trigger/p115-compare/status")
async def settings_archive_trigger_p115_compare_status(request: Request):
    state = getattr(request.app.state, "p115_compare_state", None) or {}
    return JSONResponse({
        "running": bool(state.get("running")),
        "error": str(state.get("error") or ""),
        "has_report": bool(
            getattr(request.app.state, "p115_compare_report", None)),
    })


@router.post("/settings/archive-trigger/tasks/{task_id}/interval")
async def settings_archive_trigger_task_interval(
        request: Request, task_id: int):
    form = await request.form()
    interval = _to_int(str(form.get("interval_minutes") or "").strip(), None)
    if interval is None or not (0 <= interval <= 1440):
        return _redirect_anchor(
            "archive-trigger", err="轮询间隔须为 0–1440 的整数分钟（0=关）")
    try:
        _db(request).update_task(task_id, {"interval_minutes": interval})
    except Exception as exc:
        logger.exception("归档任务间隔更新失败")
        return _redirect_anchor(
            "archive-trigger", err=f"间隔更新失败：{exc}")
    return _redirect_anchor("archive-trigger", msg="轮询间隔已更新")


# --- 下载暂存上云（CD2 替代三期） ---------------------------------------------

def _staging_view(request: Request, settings: Any) -> dict[str, Any]:
    from .staging_uploader import staging_status

    try:
        status = staging_status(_db(request), settings)
    except Exception:
        logger.exception("暂存上云状态读取失败")
        status = {}
    return {"staging": status}


@router.post("/settings/staging/save")
async def settings_staging_save(request: Request):
    form = await request.form()
    settings = _settings(request)
    staging_dir = str(form.get("staging_dir") or "").strip() or "/data/staging"
    if not staging_dir.startswith("/"):
        return _redirect_anchor("staging", err="暂存目录须为绝对路径")
    target_dir = str(form.get("staging_target_dir") or "").strip() or "Tesee"
    interval = _to_int(str(form.get("staging_interval_sec") or "").strip(), None)
    if interval is None or not (10 <= interval <= 86400):
        return _redirect_anchor("staging", err="扫描间隔须为 10–86400 秒")
    stable = _to_int(str(form.get("staging_stable_sec") or "").strip(), None)
    if stable is None or not (0 <= stable <= 86400):
        return _redirect_anchor("staging", err="稳定秒数须为 0–86400 秒")
    min_free = _to_int(str(form.get("staging_min_free_gb") or "").strip(), None)
    if min_free is None or not (0 <= min_free <= 10000):
        return _redirect_anchor("staging", err="最小剩余空间须为 0–10000 GB")
    max_attempts = _to_int(
        str(form.get("staging_max_attempts") or "").strip(), None)
    if max_attempts is None or not (1 <= max_attempts <= 50):
        return _redirect_anchor("staging", err="最大重试次数须为 1–50")
    sset(settings, "staging_enabled",
         "1" if form.get("staging_enabled") else "0")
    sset(settings, "staging_dir", staging_dir)
    sset(settings, "staging_target_dir", target_dir)
    sset(settings, "staging_interval_sec", str(interval))
    sset(settings, "staging_stable_sec", str(stable))
    sset(settings, "staging_min_free_gb", str(min_free))
    sset(settings, "staging_max_attempts", str(max_attempts))
    return _redirect_anchor("staging", msg="暂存上云设置已保存（下一轮扫描生效）")


@router.post("/settings/staging/retry")
async def settings_staging_retry(request: Request):
    from .staging_uploader import reset_failed

    form = await request.form()
    upload_id = _to_int(str(form.get("upload_id") or "").strip(), None)
    try:
        count = reset_failed(_db(request), upload_id)
    except Exception as exc:
        logger.exception("暂存上云重试重置失败")
        return _redirect_anchor("staging", err=f"重试重置失败：{exc}")
    if count:
        return _redirect_anchor(
            "staging", msg=f"已重置 {count} 个失败文件，下一轮扫描重试")
    return _redirect_anchor("staging", msg="没有可重试的失败文件")


@router.post("/settings/staging/run")
async def settings_staging_run(request: Request):
    import asyncio

    from .staging_uploader import run_staging_once

    async def _run() -> None:
        try:
            await run_staging_once(
                _db(request), _settings(request))
        except Exception:
            logger.exception("暂存上云手动运行失败")

    asyncio.create_task(_run())
    return _redirect_anchor("staging", msg="已触发一轮暂存扫描，稍后刷新查看状态")


# --- Emby 数据迁移 -------------------------------------------------------------
# 预检（dry-run）同步执行并立即渲染报告；正式导入可能达 5 万条目级，
# 放后台线程执行，设置页经 /settings/media-server/import/status 轮询状态。

def _ms_import_form(form: Any) -> tuple[str, str | None, str]:
    db_path = str(form.get("emby_db_path") or "").strip() \
        or "/data/emby-import/library.db"
    metadata_dir = str(form.get("metadata_dir") or "").strip() or None
    target_user = str(form.get("target_user") or "").strip()
    return db_path, metadata_dir, target_user


def _ms_import_remember(request: Request, db_path: str,
                        metadata_dir: str | None, target_user: str) -> None:
    state = getattr(request.app.state, "ms_import_state", None)
    if not isinstance(state, dict):
        state = {}
        request.app.state.ms_import_state = state
    state.update({"db_path": db_path, "metadata_dir": metadata_dir or "",
                  "target_user": target_user})


@router.post("/settings/media-server/import/dry-run")
async def settings_media_server_import_dry_run(request: Request):
    runtime = _ms_runtime(request)
    if runtime is None or not callable(getattr(runtime, "emby_import_report", None)):
        return _redirect_anchor(
            "media-server", err="媒体服务端运行时未就绪，无法预检 Emby 数据")
    form = await request.form()
    db_path, metadata_dir, target_user = _ms_import_form(form)
    _ms_import_remember(request, db_path, metadata_dir, target_user)
    try:
        report = await asyncio.to_thread(
            runtime.emby_import_report, db_path, metadata_dir)
    except Exception as exc:
        logger.exception("Emby 导入预检失败")
        return _redirect_anchor("media-server", err=f"预检失败：{exc}")
    if isinstance(report, dict):
        report.setdefault("dry_run", True)
    request.app.state.ms_import_report = report
    return _redirect_anchor(
        "media-server", msg="预检完成：报告见下方「Emby 数据迁移」，确认无误后可正式导入")


@router.post("/settings/media-server/import")
async def settings_media_server_import(request: Request):
    runtime = _ms_runtime(request)
    if runtime is None or not callable(getattr(runtime, "import_emby", None)):
        return _redirect_anchor(
            "media-server", err="媒体服务端运行时未就绪，无法导入 Emby 数据")
    state = getattr(request.app.state, "ms_import_state", None)
    if isinstance(state, dict) and state.get("running"):
        return _redirect_anchor("media-server", err="已有导入正在进行，请等待完成")
    form = await request.form()
    db_path, metadata_dir, target_user = _ms_import_form(form)
    _ms_import_remember(request, db_path, metadata_dir, target_user)
    state = request.app.state.ms_import_state
    state.update({"running": True, "error": ""})
    request.app.state.ms_import_report = None

    def _run() -> None:
        try:
            report = runtime.import_emby(
                db_path, metadata_dir=metadata_dir,
                target_user=target_user or None, dry_run=False)
            request.app.state.ms_import_report = report
        except Exception as exc:  # 后台线程：错误落状态供页面呈现
            logger.exception("Emby 正式导入失败")
            state["error"] = f"导入失败：{exc}"
        finally:
            state["running"] = False

    import threading

    threading.Thread(target=_run, name="emby-import", daemon=True).start()
    return _redirect_anchor(
        "media-server",
        msg="Emby 导入已在后台启动（条目多时需数分钟），本页会自动刷新进度；"
            "导入完成后请为导入的用户设置密码")


@router.get("/settings/media-server/import/status")
async def settings_media_server_import_status(request: Request):
    state = getattr(request.app.state, "ms_import_state", None) or {}
    report = getattr(request.app.state, "ms_import_report", None)
    return JSONResponse({
        "running": bool(state.get("running")),
        "error": str(state.get("error") or ""),
        "has_report": isinstance(report, dict),
    })


# ---------------------------------------------------------------------------
# 光鸭对照校验（CD2 替代一期双跑对照）
# ---------------------------------------------------------------------------

def _compare_summary_text(reports: list[dict]) -> str:
    parts = []
    for rep in reports:
        if rep.get("error"):
            parts.append(f"{rep.get('library_name') or '库'}：失败（{rep['error']}）")
            continue
        parts.append(
            f"{rep.get('library_name') or '库'}：API {rep.get('api_count', 0)} / "
            f"挂载 {rep.get('mount_count', 0)}，仅API {rep.get('only_api_count', 0)}、"
            f"仅挂载 {rep.get('only_mount_count', 0)}、"
            f"大小不一致 {rep.get('size_mismatch_count', 0)}"
            + ("，一致" if rep.get("consistent") else "，有差异"))
    return "；".join(parts)


async def _run_guangya_compare(request: Request) -> None:
    """后台对照：对全部光鸭库跑 API 列表 vs 挂载遍历，结果存 app.state
    与 settings（摘要）。挂载遍历在线程内执行，不阻塞事件循环。"""
    from datetime import datetime, timezone

    from .mediaserver.guangya_scan import (
        compare_guangya_library,
        detect_guangya_prefix,
    )

    state = request.app.state.ms_compare_state
    settings = _settings(request)
    db = _db(request)
    runtime = getattr(request.app.state, "mediaserver", None)
    try:
        if runtime is not None:
            client = runtime._guangya_client()
        else:
            from .tesee.clients.guangya import GuangyaClient

            client = GuangyaClient(settings)
        reports: list[dict] = []
        for library in ms_list_libraries(db):
            for root in db.ms_library_roots(library):
                prefix = detect_guangya_prefix(root, settings)
                if prefix is None:
                    continue
                root_library = dict(library)
                root_library["path"] = root
                try:
                    rep = await compare_guangya_library(
                        client, root_library, prefix, settings=settings)
                    rep["library_name"] = (
                        f"{library.get('name') or '库'}（{root}）")
                    reports.append(rep)
                except Exception as exc:  # noqa: BLE001 - 单根失败不中断
                    reports.append({
                        "library_id": int(library.get("id") or 0),
                        "library_name": (
                            f"{library.get('name') or '库'}（{root}）"),
                        "error": str(exc),
                    })
        if not reports:
            reports = [{"library_name": "（无光鸭库）",
                        "error": "没有路径位于光鸭挂载前缀下的媒体库"}]
        request.app.state.ms_compare_report = reports
        sset(settings, "guangya_compare_last_at",
             datetime.now(timezone.utc).astimezone().isoformat(
                 timespec="seconds"))
        sset(settings, "guangya_compare_last_result",
             _compare_summary_text(reports))
    except Exception as exc:  # noqa: BLE001
        logger.exception("光鸭对照校验失败")
        state["error"] = f"对照校验失败：{exc}"
    finally:
        state["running"] = False


@router.post("/settings/media-server/guangya-compare")
async def settings_media_server_guangya_compare(request: Request):
    state = getattr(request.app.state, "ms_compare_state", None)
    if state is None:
        state = {"running": False, "error": ""}
        request.app.state.ms_compare_state = state
    if state.get("running"):
        return _redirect_anchor(
            "media-server", err="光鸭对照校验正在运行，请稍后再看结果")
    state["running"] = True
    state["error"] = ""
    asyncio.create_task(_run_guangya_compare(request))
    return _redirect_anchor(
        "media-server",
        msg="光鸭对照校验已在后台启动（挂载遍历 5 万级文件需数分钟），"
            "完成后本节显示差异报告")


@router.get("/settings/media-server/guangya-compare/status")
async def settings_media_server_guangya_compare_status(request: Request):
    state = getattr(request.app.state, "ms_compare_state", None) or {}
    return JSONResponse({
        "running": bool(state.get("running")),
        "error": str(state.get("error") or ""),
        "has_report": bool(
            getattr(request.app.state, "ms_compare_report", None)),
    })


# ---------------------------------------------------------------------------
# 115 对照校验（CD2 替代二期双跑对照，stem 级）
# ---------------------------------------------------------------------------

def _p115_compare_summary_text(reports: list[dict]) -> str:
    parts = []
    for rep in reports:
        if rep.get("error"):
            parts.append(f"{rep.get('library_name') or '库'}：失败（{rep['error']}）")
            continue
        parts.append(
            f"{rep.get('library_name') or '库'}：API {rep.get('api_count', 0)} / "
            f"挂载 {rep.get('mount_count', 0)}，匹配 {rep.get('matched_count', 0)}、"
            f"仅API {rep.get('only_api_count', 0)}、"
            f"仅挂载 {rep.get('only_mount_count', 0)}"
            + ("，一致" if rep.get("consistent") else "，有差异"))
    return "；".join(parts)


async def _run_p115_compare(request: Request) -> None:
    """后台对照：对全部 115 库跑 API 列表 vs 挂载遍历（stem 级）。"""
    from datetime import datetime, timezone

    from .mediaserver.p115_scan import (
        compare_p115_library,
        detect_p115_prefix,
    )

    state = request.app.state.ms_p115_compare_state
    settings = _settings(request)
    db = _db(request)
    runtime = getattr(request.app.state, "mediaserver", None)
    try:
        if runtime is not None:
            client = runtime._p115_client()
            store = runtime._p115_snapshot_store()
        else:
            from .tesee.clients.p115 import P115Client

            client = P115Client(settings)
            store = None
        reports: list[dict] = []
        for library in ms_list_libraries(db):
            for root in db.ms_library_roots(library):
                prefix = detect_p115_prefix(root, settings)
                if prefix is None:
                    continue
                root_library = dict(library)
                root_library["path"] = root
                try:
                    rep = await compare_p115_library(
                        client, root_library, prefix, settings=settings,
                        snapshot_store=store)
                    rep["library_name"] = (
                        f"{library.get('name') or '库'}（{root}）")
                    reports.append(rep)
                except Exception as exc:  # noqa: BLE001 - 单根失败不中断
                    reports.append({
                        "library_id": int(library.get("id") or 0),
                        "library_name": (
                            f"{library.get('name') or '库'}（{root}）"),
                        "error": str(exc),
                    })
        if not reports:
            reports = [{"library_name": "（无 115 库）",
                        "error": "没有路径位于 115 挂载前缀下的媒体库"}]
        request.app.state.ms_p115_compare_report = reports
        sset(settings, "p115_compare_last_at",
             datetime.now(timezone.utc).astimezone().isoformat(
                 timespec="seconds"))
        sset(settings, "p115_compare_last_result",
             _p115_compare_summary_text(reports))
    except Exception as exc:  # noqa: BLE001
        logger.exception("115 对照校验失败")
        state["error"] = f"对照校验失败：{exc}"
    finally:
        state["running"] = False


@router.post("/settings/media-server/p115-compare")
async def settings_media_server_p115_compare(request: Request):
    state = getattr(request.app.state, "ms_p115_compare_state", None)
    if state is None:
        state = {"running": False, "error": ""}
        request.app.state.ms_p115_compare_state = state
    if state.get("running"):
        return _redirect_anchor(
            "media-server", err="115 对照校验正在运行，请稍后再看结果")
    state["running"] = True
    state["error"] = ""
    asyncio.create_task(_run_p115_compare(request))
    return _redirect_anchor(
        "media-server",
        msg="115 对照校验已在后台启动（首次列举需建快照，挂载遍历亦需时间），"
            "完成后本节显示差异报告")


@router.get("/settings/media-server/p115-compare/status")
async def settings_media_server_p115_compare_status(request: Request):
    state = getattr(request.app.state, "ms_p115_compare_state", None) or {}
    return JSONResponse({
        "running": bool(state.get("running")),
        "error": str(state.get("error") or ""),
        "has_report": bool(
            getattr(request.app.state, "ms_p115_compare_report", None)),
    })


# ---------------------------------------------------------------------------
# 账户与安全
# ---------------------------------------------------------------------------

async def _change_password(settings: Any, current_password: str, new_password: str,
                     confirm_password: str, request: Request | None = None) -> tuple[bool, str]:
    stored = sget(settings, "web_password_hash", "")
    # argon2 验证/哈希走线程池，避免低 CPU 容器上阻塞事件循环。
    if not await asyncio.to_thread(verify_password, current_password or "", stored):
        return False, "当前密码不正确"
    if len(new_password or "") < 8:
        return False, "新密码至少 8 位"
    if new_password != confirm_password:
        return False, "两次输入的新密码不一致"
    sset(settings, "web_password_hash", await asyncio.to_thread(hash_password, new_password))
    if request is not None:
        _kick_other_sessions(request)  # 改密码后删除其他会话
    return True, "密码已修改"


@router.post("/settings/security")
async def settings_security_save(request: Request, new_username: str = Form(""),
                                 current_password: str = Form(""),
                                 new_password: str = Form(""),
                                 confirm_password: str = Form("")):
    settings = _settings(request)
    stored = sget(settings, "web_password_hash", "")
    if not await asyncio.to_thread(verify_password, current_password or "", stored):
        return _redirect_anchor("security", err="当前密码不正确")
    username = _username(request)
    candidate = (new_username or "").strip()
    if candidate and candidate != username:
        sset(settings, "web_username", candidate)
        username = candidate
    if new_password:
        if len(new_password) < 8:
            return _redirect_anchor("security", err="新密码至少 8 位")
        if new_password != confirm_password:
            return _redirect_anchor("security", err="两次输入的新密码不一致")
        sset(settings, "web_password_hash", await asyncio.to_thread(hash_password, new_password))
        _kick_other_sessions(request)  # 改密码后删除其他会话
        return _set_session(request, _redirect_anchor("security", msg="账户已更新，密码已修改，其他会话已下线"), username)
    return _set_session(request, _redirect_anchor("security", msg="账户已更新"), username)


@router.post("/settings/security/sessions/kick-others")
async def settings_sessions_kick_others(request: Request):
    """踢下线其他会话：删除除当前会话外的全部会话行。"""
    removed = _kick_other_sessions(request)
    return _redirect_anchor(
        "security", msg=f"已踢下线其他会话（{removed} 个）" if removed else "没有其他会话")


@router.post("/settings/password")
async def settings_password_compat(request: Request, current_password: str = Form(""),
                                   new_password: str = Form(""),
                                   confirm_password: str = Form("")):
    """兼容旧「修改密码」端点（语义与原主应用一致）。"""
    ok, msg = await _change_password(_settings(request), current_password, new_password, confirm_password, request=request)
    if not ok:
        return _redirect_anchor("security", err=msg)
    return _set_session(request, _redirect_anchor("security", msg=msg), _username(request))


# ---------------------------------------------------------------------------
# 旧 POST /settings 兼容（原主设置表单字段）
# ---------------------------------------------------------------------------

@router.post("/settings")
async def settings_legacy_submit(request: Request, tmdb_api_key: str = Form(""),
                                 ai_base_url: str = Form(""), ai_model: str = Form(""),
                                 ai_api_key: str = Form(""), emby_url: str = Form(""),
                                 emby_api_key: str = Form(""), tg_bot_token: str = Form(""),
                                 tg_chat_id: str = Form(""), poll_interval_sec: str = Form(""),
                                 max_files_per_run: str = Form(""),
                                 current_password: str = Form(""), new_password: str = Form(""),
                                 confirm_password: str = Form("")):
    settings = _settings(request)
    poll_v = _to_int(poll_interval_sec)
    max_v = _to_int(max_files_per_run)
    if poll_interval_sec.strip() and (poll_v is None or poll_v < 10 or poll_v > 86400):
        return _redirect_anchor("system", err="轮询间隔须为 10–86400 秒之间的整数")
    if max_files_per_run.strip() and (max_v is None or max_v < 1 or max_v > 10000):
        return _redirect_anchor("system", err="每轮最大文件数须为 1–10000 之间的整数")
    if tmdb_api_key.strip():
        sset_secret(settings, "tmdb_api_key", tmdb_api_key.strip())
    if ai_api_key.strip():
        sset_secret(settings, "ai_api_key", ai_api_key.strip())
    if emby_api_key.strip():
        sset_secret(settings, "emby_api_key", emby_api_key.strip())
    if tg_bot_token.strip():
        sset_secret(settings, "tg_bot_token", tg_bot_token.strip())
    sset(settings, "ai_base_url", ai_base_url.strip())
    sset(settings, "ai_model", ai_model.strip())
    sset(settings, "emby_url", emby_url.strip())
    sset(settings, "tg_chat_id", tg_chat_id.strip())
    if poll_v is not None:
        sset(settings, "poll_interval_sec", str(poll_v))
    if max_v is not None:
        sset(settings, "max_files_per_run", str(max_v))
    if new_password:
        ok, msg = await _change_password(settings, current_password, new_password, confirm_password, request=request)
        if not ok:
            return _redirect_anchor("security", err=f"设置已保存，但密码修改失败：{msg}")
        return _set_session(
            request, _redirect_anchor("media", msg="设置已保存，密码已修改"), _username(request))
    return _redirect_anchor("media", msg="设置已保存")


# ---------------------------------------------------------------------------
# 媒体服务
# ---------------------------------------------------------------------------

@router.post("/settings/media")
async def settings_media_save(request: Request):
    form = await request.form()
    settings = _settings(request)

    def _form(key: str) -> str:
        return str(form.get(key) or "").strip()

    def _flag(key: str) -> str:
        return "1" if str(form.get(key) or "").strip().lower() in ("1", "true", "yes", "on") else "0"

    if _form("tmdb_api_key"):
        sset_secret(settings, "tmdb_api_key", _form("tmdb_api_key"))
    sset(settings, "ai_base_url", _form("ai_base_url"))
    sset(settings, "ai_model", _form("ai_model"))
    if _form("ai_api_key"):
        sset_secret(settings, "ai_api_key", _form("ai_api_key"))
    sset(settings, "emby_url", _form("emby_url"))
    if _form("emby_api_key"):
        sset_secret(settings, "emby_api_key", _form("emby_api_key"))

    if _form("opensubtitles_api_key"):
        sset_secret(settings, "opensubtitles_api_key", _form("opensubtitles_api_key"))
    sset(settings, "opensubtitles_username", _form("opensubtitles_username"))
    if _form("opensubtitles_password"):
        sset_secret(settings, "opensubtitles_password", _form("opensubtitles_password"))
    provider = _form("subtitle_provider").lower()
    sset(settings, "subtitle_provider",
         provider if provider in ("opensubtitles", "shooter") else "opensubtitles")
    sset(settings, "subtitle_auto_enabled", _flag("subtitle_auto_enabled"))
    daily_max = _to_int(_form("subtitle_daily_max"), 20)
    sset(settings, "subtitle_daily_max", str(max(0, daily_max or 0)))
    sset(settings, "subtitle_languages", _form("subtitle_languages") or "zh-CN,zh-TW,en")
    sset(settings, "subtitle_interval_sec", _form("subtitle_interval_sec") or "3")
    auto_hour = _to_int(_form("subtitle_auto_hour"), 3)
    sset(settings, "subtitle_auto_hour", str(min(23, max(0, auto_hour or 0))))
    sset(settings, "mp_discover_douban_enabled", _flag("mp_discover_douban_enabled"))
    return _redirect_anchor("media", msg="媒体服务设置已保存")


# ---------------------------------------------------------------------------
# 下载器
# ---------------------------------------------------------------------------

@router.post("/settings/downloader")
async def settings_downloader_save(request: Request):
    form = await request.form()
    settings = _settings(request)

    def _form(key: str) -> str:
        return str(form.get(key) or "").strip()

    def _flag(key: str) -> str:
        return "1" if str(form.get(key) or "").strip().lower() in ("1", "true", "yes", "on") else "0"

    sset(settings, "qb_url", _form("qb_url"))
    sset(settings, "qb_username", _form("qb_username"))
    if _form("qb_password"):
        sset_secret(settings, "qb_password", _form("qb_password"))
    sset(settings, "qb_download_dir", _form("qb_download_dir"))
    sset(settings, "qb_archive_enabled", _flag("qb_archive_enabled"))
    sset(settings, "qb_archive_task_id", str(_to_int(_form("qb_archive_task_id"), 0) or 0))
    poll = _to_int(_form("qb_poll_interval_sec"), 60)
    sset(settings, "qb_poll_interval_sec", str(max(30, poll or 60)))
    return _redirect_anchor("downloader", msg="下载器设置已保存")


# ---------------------------------------------------------------------------
# 通知
# ---------------------------------------------------------------------------

@router.post("/settings/notify")
async def settings_notify_save(request: Request):
    form = await request.form()
    settings = _settings(request)

    def _form(key: str) -> str:
        return str(form.get(key) or "").strip()

    def _flag(key: str) -> str:
        return "1" if str(form.get(key) or "").strip().lower() in ("1", "true", "yes", "on") else "0"

    if _form("tg_bot_token"):
        sset_secret(settings, "tg_bot_token", _form("tg_bot_token"))
    sset(settings, "tg_chat_id", _form("tg_chat_id"))
    sset(settings, "tg_allowed_user_ids", _form("tg_allowed_user_ids"))
    if "tg_link_bot_present" in form:
        sset(settings, "tg_link_bot_enabled", _flag("tg_link_bot_enabled"))
        admin_ids = _form("tg_admin_ids")
        if admin_ids:
            import re as _re

            parts = [p.strip() for p in _re.split(r"[,，\s]+", admin_ids)
                     if p.strip()]
            if not all(p.lstrip("-").isdigit() for p in parts):
                return _redirect_anchor(
                    "notify", err="机器人管理员 ID 须为逗号分隔的数字 ID")
        sset(settings, "tg_admin_ids", admin_ids)
    sset(settings, "tg_notify_enabled", _flag("tg_notify_enabled"))
    for _event, _label in TG_EVENT_LABELS:
        key = TG_EVENT_KEYS[_event]
        sset(settings, key, _flag(key))
    return _redirect_anchor("notify", msg="通知设置已保存")


@router.post("/settings/notify/tg-test")
async def settings_notify_tg_test(request: Request):
    settings = _settings(request)
    ok = await tg_send(sget_secret(settings, "tg_bot_token"),
                       sget(settings, "tg_chat_id", ""), "Tesee 通知测试：通道正常。")
    if ok:
        return _redirect_anchor("notify", msg="TG 测试消息已发送")
    return _redirect_anchor("notify", err="TG 测试失败，请检查 token 与 chat id")


# ---------------------------------------------------------------------------
# 播放
# ---------------------------------------------------------------------------

@router.post("/settings/playback")
async def settings_playback_save(request: Request, url_cache_expire: str = Form("1800"),
                                 ua_strategy: str = Form("client"), ua_fixed: str = Form(""),
                                 drive_min_interval_sec: str = Form("0.35"),
                                 tg_notify_fail_302: str | None = Form(None),
                                 prefetch_next_episode: str | None = Form(None)):
    settings = _settings(request)
    try:
        expire = max(0, int(float(url_cache_expire or 1800)))
    except (TypeError, ValueError):
        return _redirect_anchor("playback", err="直链缓存秒数格式不正确")
    try:
        interval = float(drive_min_interval_sec or 0.35)
    except (TypeError, ValueError):
        return _redirect_anchor("playback", err="网盘请求间隔格式不正确")
    sset(settings, "url_cache_expire", str(expire))
    sset(settings, "ua_strategy", "fixed" if ua_strategy == "fixed" else "client")
    sset(settings, "ua_fixed", (ua_fixed or "").strip())
    sset(settings, "drive_min_interval_sec", str(max(0.3, interval)))
    sset(settings, "tg_notify_fail_302", "1" if tg_notify_fail_302 else "0")
    sset(settings, "prefetch_next_episode", "1" if prefetch_next_episode else "0")
    runtime = getattr(request.app.state, "redia", None)
    if runtime is not None:
        try:
            runtime.url_cache.default_expire = float(expire)
        except Exception:
            pass
        try:
            runtime.p115._throttle.min_interval = max(0.3, interval)
        except Exception:
            pass
    return _redirect_anchor("playback", msg="播放设置已保存")


# ---------------------------------------------------------------------------
# 订阅（门控语义与追更设置页一致）
# ---------------------------------------------------------------------------

@router.post("/settings/subs")
async def settings_subs_save(request: Request):
    form = await request.form()
    settings = _settings(request)

    def _int_field(name: str) -> int | None:
        raw = str(form.get(name) or "").strip()
        if raw == "":
            return None
        value = _to_int(raw)
        return value if value is not None and value >= 0 else -1

    for name in ("unlock_daily_max", "unlock_max_per_run", "unlock_max_points_per_item",
                 "unlock_min_balance_reserve", "transfer_delay_sec", "p115_offline_daily_max",
                 "transfer_retry_max", "transfer_retry_base_sec"):
        value = _int_field(name)
        if value is None:
            continue
        if value < 0:
            return _redirect_anchor("subs", err=f"{name} 须为非负整数")
        sset(settings, name, str(value))
    per_run = _int_field("unlock_max_per_run")
    if per_run is not None and per_run >= 0:
        sset(settings, "unlock_per_run_max", str(per_run))

    for minute_key, sec_keys in (
        ("subs_interval_minutes", ("subs_poll_interval_sec", "subs_interval_sec")),
        ("radar_interval_minutes", ("radar_poll_interval_sec", "radar_interval_sec")),
    ):
        minutes = _to_int(form.get(minute_key))
        if minutes is None:
            continue
        if minutes <= 0:
            return _redirect_anchor("subs", err="调度间隔须为正整数（分钟）")
        for key in sec_keys:
            sset(settings, key, str(minutes * 60))

    checkin_time = str(form.get("checkin_time") or "").strip()
    if checkin_time:
        match = re.match(r"^(\d{1,2}):(\d{2})$", checkin_time)
        if not match or int(match.group(1)) > 23 or int(match.group(2)) > 59:
            return _redirect_anchor("subs", err="签到时刻格式应为 HH:MM")
        hh, mm = int(match.group(1)), int(match.group(2))
        sset(settings, "checkin_hour", str(hh))
        sset(settings, "checkin_minute", str(mm))
        sset(settings, "checkin_time", f"{hh:02d}:{mm:02d}")

    for key in ("guangya_target_dir", "guangya_offline_dir", "p115_target_dir",
                "p115_offline_dir", "p123_target_dir", "p123_offline_dir",
                "candidate_source_priority"):
        if form.get(key) is not None:
            sset(settings, key, str(form.get(key) or "").strip())

    briefing_time = str(form.get("daily_briefing_time") or "").strip()
    if briefing_time:
        match = re.match(r"^(\d{1,2}):(\d{2})$", briefing_time)
        if not match or int(match.group(1)) > 23 or int(match.group(2)) > 59:
            return _redirect_anchor("subs", err="简报时刻格式应为 HH:MM")
        sset(settings, "daily_briefing_time",
             f"{int(match.group(1)):02d}:{int(match.group(2)):02d}")

    for key in ("candidate_score_weight_resolution", "candidate_score_weight_subtitle",
                "candidate_score_weight_size", "candidate_score_weight_source"):
        raw = str(form.get(key) or "").strip()
        if raw == "":
            continue
        try:
            value = float(raw)
        except ValueError:
            return _redirect_anchor("subs", err="候选评分权重须为非负数")
        if value < 0:
            return _redirect_anchor("subs", err="候选评分权重须为非负数")
        sset(settings, key, str(value))

    # 复选框：未勾选即 0（门控语义：auto_unlock 关或上限为 0 即暂停）
    sset(settings, "auto_unlock", "1" if form.get("auto_unlock") else "0")
    sset(settings, "checkin_enabled", "1" if form.get("checkin_enabled") else "0")
    sset(settings, "tg_notify_daily_briefing",
         "1" if form.get("tg_notify_daily_briefing") else "0")
    return _redirect_anchor("subs", msg="订阅设置已保存")


# ---------------------------------------------------------------------------
# 系统
# ---------------------------------------------------------------------------

@router.post("/settings/system")
async def settings_system_save(request: Request):
    form = await request.form()
    settings = _settings(request)

    poll_v = _to_int(form.get("poll_interval_sec"))
    if poll_v is None or poll_v < 10 or poll_v > 86400:
        return _redirect_anchor("system", err="轮询间隔须为 10–86400 秒之间的整数")
    max_v = _to_int(form.get("max_files_per_run"))
    if max_v is None or max_v < 1 or max_v > 10000:
        return _redirect_anchor("system", err="每轮最大文件数须为 1–10000 之间的整数")
    retention = _to_int(form.get("log_retention_days"), 90)
    if retention is None or retention < 0:
        return _redirect_anchor("system", err="日志保留天数须为非负整数")
    level = str(form.get("log_level") or "INFO").strip().upper()
    if level not in LOG_LEVELS:
        return _redirect_anchor("system", err="日志级别不正确")

    sset(settings, "poll_interval_sec", str(poll_v))
    sset(settings, "max_files_per_run", str(max_v))
    sset(settings, "log_retention_days", str(retention))
    sset(settings, "log_level", level)
    # 备份口令：填了才更新（加密落库）；勾选清除则置空（自动备份变明文）
    backup_password = str(form.get("backup_password") or "")
    if str(form.get("backup_password_clear") or ""):
        sset_secret(settings, "backup_password", "")
    elif backup_password:
        sset_secret(settings, "backup_password", backup_password)
    scheduler_on = "1" if form.get("tesee_scheduler_enabled") else "0"
    sset(settings, "tesee_scheduler_enabled", scheduler_on)
    sset(settings, "scheduler_autostart", scheduler_on)
    try:
        numeric = getattr(logging, level)
        logging.getLogger().setLevel(numeric)
        logging.getLogger("mymedia").setLevel(numeric)
    except Exception:
        pass
    return _redirect_anchor("system", msg="系统设置已保存（调度总开关重启后生效）")


# ---------------------------------------------------------------------------
# 整站备份（.tesee-backup：DB 快照 + 设置导出 + manifest，口令整包加密）
# ---------------------------------------------------------------------------

@router.post("/settings/system/backup/export")
async def settings_backup_export(request: Request, password: str = Form("")):
    """导出备份包下载。口令留空时用已保存的 backup_password（未保存则明文）。"""
    from datetime import datetime, timezone

    from .backup import build_backup_package, read_secret_key

    settings = _settings(request)
    effective = password or sget_secret(settings, "backup_password")
    package = await asyncio.to_thread(
        build_backup_package,
        _db(request).path, build_export(settings), effective or None,
        secret_key=read_secret_key(request.app.state.data_dir))
    sset(settings, "last_backup_at",
         datetime.now(timezone.utc).isoformat(timespec="seconds"))
    stamp = datetime.now().strftime("%Y%m%d-%H%M%S")
    return Response(
        content=package,
        media_type="application/octet-stream",
        headers={"Content-Disposition":
                 f'attachment; filename="tesee-backup-{stamp}.tesee-backup"'},
    )


@router.post("/settings/system/backup/run")
async def settings_backup_run(request: Request):
    """立即备份到服务器 data/backups/（与每日 03:30 自动备份同口径，保留 7 份）。"""
    from .backup import BackupError, run_auto_backup

    settings = _settings(request)
    try:
        result = await asyncio.to_thread(
            run_auto_backup,
            _db(request).path, request.app.state.data_dir, settings,
            settings_export=build_export(settings))
    except BackupError as exc:
        return _redirect_anchor("system", err=f"备份失败：{exc}")
    except Exception:
        logger.exception("立即备份失败")
        return _redirect_anchor("system", err="备份失败，请查看日志")
    kind = "加密" if result.get("encrypted") else "明文"
    return _redirect_anchor("system", msg=f"备份完成（{kind}）：{result.get('path', '')}")


@router.post("/settings/system/backup/restore")
async def settings_backup_restore(request: Request, file: UploadFile = File(...),
                                  password: str = Form("")):
    """恢复备份：解密校验 → 当前 DB 快照留底 → 替换 DB → 提示重启。"""
    from .backup import BackupError, restore_backup

    data = await file.read()
    if len(data) > 512 * 1024 * 1024:
        return _redirect_anchor("system", err="备份文件超过 512MB 上限")
    if not data:
        return _redirect_anchor("system", err="请选择备份文件")
    db = _db(request)
    try:
        result = await asyncio.to_thread(
            restore_backup, data, password or None, db.path,
            request.app.state.data_dir / "backups", db,
            data_dir=request.app.state.data_dir)
    except BackupError as exc:
        return _redirect_anchor("system", err=f"恢复失败：{exc}")
    except Exception:
        logger.exception("备份恢复失败")
        return _redirect_anchor("system", err="恢复失败，请查看日志")
    if result.get("secret_key_restored"):
        msg = "恢复完成（含凭据密钥，旧密钥已留底）；请重启服务使全部运行时生效"
    elif (result.get("manifest") or {}).get("includes_secret_key"):
        msg = "恢复完成；请重启服务使全部运行时生效"
    else:
        msg = ("恢复完成，恢复前快照已留底；此备份不含凭据密钥，"
               "换机恢复后网盘登录等凭据需重新填写；请重启服务")
    return _redirect_anchor("system", msg=msg)


# ---------------------------------------------------------------------------
# 网盘账号保存（登录动作复用 /p115 与 /tesee/accounts 既有端点）
# ---------------------------------------------------------------------------

@router.post("/settings/pan/guangya/token")
async def settings_guangya_token_save(request: Request, guangya_refresh_token: str = Form(""),
                                      guangya_access_token: str = Form("")):
    settings = _settings(request)
    if guangya_refresh_token.strip():
        sset_secret(settings, "guangya_refresh_token", guangya_refresh_token.strip())
    if guangya_access_token.strip():
        # 与追更账号绑定页一致：粘贴的 access_token 写入 guangya_token
        sset_secret(settings, "guangya_token", guangya_access_token.strip())
    return _redirect_anchor("pan-accounts", msg="光鸭令牌已保存，可点「测试连接」确认")


@router.post("/settings/pan/p123/save")
async def settings_p123_save(request: Request, p123_username: str = Form(""),
                             p123_password: str = Form(""), p123_token: str = Form("")):
    settings = _settings(request)
    sset(settings, "p123_username", (p123_username or "").strip())
    if p123_password:
        sset_secret(settings, "p123_password", p123_password)
    if p123_token.strip():
        sset_secret(settings, "p123_token", p123_token.strip())
    return _redirect_anchor("pan-accounts", msg="123 账号已保存")


@router.post("/settings/pan/hdhaven/save")
async def settings_hdhaven_save(request: Request, hdhaven_app_id: str = Form(""),
                                hdhaven_app_key: str = Form(""),
                                hdhaven_access_token: str = Form(""),
                                hdhaven_api_base: str = Form(""),
                                hdhaven_daily_max: str = Form(""),
                                hdhaven_direct_max_points: str = Form("")):
    settings = _settings(request)
    sset(settings, "hdhaven_app_id", (hdhaven_app_id or "").strip())
    if hdhaven_api_base.strip():
        sset(settings, "hdhaven_api_base", hdhaven_api_base.strip())
    daily = _to_int(hdhaven_daily_max)
    if daily is not None and daily > 0:
        sset(settings, "hdhaven_daily_max", str(daily))
    direct_max = _to_int(hdhaven_direct_max_points)
    if direct_max is not None and direct_max >= 0:
        sset(settings, "hdhaven_direct_max_points", str(direct_max))
    if hdhaven_app_key.strip():
        sset_secret(settings, "hdhaven_app_key", hdhaven_app_key.strip())
    if hdhaven_access_token.strip():
        sset_secret(settings, "hdhaven_access_token", hdhaven_access_token.strip())
    return _redirect_anchor("pan-accounts", msg="资源站应用设置已保存")


@router.post("/settings/pan/jying/save")
async def settings_jying_save(request: Request, jying_username: str = Form(""),
                              jying_password: str = Form(""), jying_token: str = Form("")):
    settings = _settings(request)
    sset(settings, "jying_username", (jying_username or "").strip())
    if jying_password:
        sset_secret(settings, "jying_password", jying_password)
    if jying_token.strip():
        sset_secret(settings, "jying_token", jying_token.strip())
    return _redirect_anchor("pan-accounts", msg="聚影账号已保存")


@router.post("/settings/pan/jying/login")
async def settings_jying_login(request: Request):
    client = _tesee_client(request, "jying")
    if client is None or not callable(getattr(client, "login", None)):
        return _redirect_anchor("pan-accounts", err="聚影客户端未就绪")
    try:
        result = client.login()
        if inspect.isawaitable(result):
            await _call_client(request, result, timeout=30.0)
    except Exception as exc:
        return _redirect_anchor("pan-accounts", err=f"聚影登录失败：{str(exc)[:200]}")
    return _redirect_anchor("pan-accounts", msg="聚影登录成功")
