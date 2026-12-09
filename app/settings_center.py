"""设置中心：全部设置统一归置到 /settings 单页分组。

分组（锚点）：
- #security     账户与安全（管理员用户名 / 改密码）
- #pan-accounts 网盘账号（115 扫码、光鸭短信/扫码、123、积分资源站、聚影）
- #media        媒体服务（TMDB / Emby / AI / OpenSubtitles / 字幕与发现）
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
  资源站绑定走 /oauth/hdhaven/start；本模块只新增令牌/账号保存与分组保存端点。
- 旧 POST /settings 与 POST /settings/password 保留兼容（旧表单/旧测试），
  语义与原主应用实现一致，保存后跳回对应分组锚点。
"""

from __future__ import annotations

import asyncio
import inspect
import logging
import re
import secrets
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
    return sget(_settings(request), "web_username", "")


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
    """积分资源站只读状态（不发网络请求；探活走「测试连接」）。"""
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
    "hdhaven_daily_max": (1, 100000), "subtitle_daily_max": (0, 10000),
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
        tg_notify_enabled=sget_bool(settings, "tg_notify_enabled", True),
        tg_events=[
            {"event": event, "key": TG_EVENT_KEYS[event], "label": label,
             "enabled": tg_event_enabled(settings, event)}
            for event, label in TG_EVENT_LABELS
        ],
        tg_notify_fail_302=tg_event_enabled(settings, "fail_302"),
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
        log_retention_days=sget_int(settings, "log_retention_days", 30),
        perf=perf_view,
        backup_password_set=is_set(settings, "backup_password"),
        last_backup_at=sget(settings, "last_backup_at", ""),
        backups=backups_view,
    )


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
    retention = _to_int(form.get("log_retention_days"), 30)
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

    from .backup import build_backup_package

    settings = _settings(request)
    effective = password or sget_secret(settings, "backup_password")
    package = await asyncio.to_thread(
        build_backup_package,
        _db(request).path, build_export(settings), effective or None)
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
            request.app.state.data_dir / "backups", db)
    except BackupError as exc:
        return _redirect_anchor("system", err=f"恢复失败：{exc}")
    except Exception:
        logger.exception("备份恢复失败")
        return _redirect_anchor("system", err="恢复失败，请查看日志")
    return _redirect_anchor(
        "system",
        msg="恢复完成，恢复前快照已留底；请重启服务使全部运行时生效")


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
                                hdhaven_daily_max: str = Form("")):
    settings = _settings(request)
    sset(settings, "hdhaven_app_id", (hdhaven_app_id or "").strip())
    if hdhaven_api_base.strip():
        sset(settings, "hdhaven_api_base", hdhaven_api_base.strip())
    daily = _to_int(hdhaven_daily_max)
    if daily is not None and daily > 0:
        sset(settings, "hdhaven_daily_max", str(daily))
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
