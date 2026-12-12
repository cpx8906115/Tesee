"""通知：Emby 媒体库刷新 + Telegram 消息。

两者均失败返回 False 不抛异常；token 永不进日志/异常文本。

TG 分事件开关：归档完成/解锁/转存/签到等各有独立开关
（``tg_notify_archive`` 等），判定走 :func:`tg_event_enabled`：
分开关已落库时以分开关为准，未设置时回落旧总开关 ``tg_notify_enabled``
（默认开）。迁移脚本会把旧总开关值映射写入各分开关。
"""

from __future__ import annotations

from typing import Any

import httpx

#: TG 分事件开关键名（事件 -> 设置键）。
TG_EVENT_KEYS = {
    "archive": "tg_notify_archive",
    "unlock": "tg_notify_unlock",
    "transfer": "tg_notify_transfer",
    "checkin": "tg_notify_checkin",
    "pt_checkin": "tg_notify_pt_checkin",
    "new_candidate": "tg_notify_new_candidate",
    "daily_briefing": "tg_notify_daily_briefing",
    "subtitle": "tg_notify_subtitle",
    "download": "tg_notify_download",
    "library_scan": "tg_notify_library_scan",
    "license": "tg_notify_license",
    # 暂存上云（含空间告警/恢复、上云失败）：独立开关，不再误挂
    # download（下载归档）开关。
    "staging": "tg_notify_staging",
    # 自动备份失败告警。
    "backup": "tg_notify_backup",
}

_TRUE_VALUES = {"1", "true", "yes", "on", "y"}
_FALSE_VALUES = {"0", "false", "no", "off", "n"}


def _stored_raw(settings: Any, key: str) -> str | None:
    """取设置键的落库原值；未落库返回 None（与默认值回落区分）。"""
    if settings is None:
        return None
    if isinstance(settings, dict):
        if key not in settings:
            return None
        value = settings.get(key)
        return None if value is None else str(value)
    raw_fn = getattr(settings, "_raw", None)
    if callable(raw_fn):
        try:
            value = raw_fn(key)
            return None if value is None else str(value)
        except Exception:
            pass
    for attr in ("db", "_db"):
        db = getattr(settings, attr, None)
        query_one = getattr(db, "query_one", None) if db is not None else None
        if callable(query_one):
            try:
                row = query_one("SELECT value FROM settings WHERE key=?", (key,))
            except Exception:
                continue
            if row is None:
                return None
            value = row.get("value") if isinstance(row, dict) else None
            return None if value is None else str(value)
    get_fn = getattr(settings, "get", None)
    if callable(get_fn):
        try:
            value = get_fn(key, "")
        except TypeError:
            try:
                value = get_fn(key)
            except Exception:
                return None
        except Exception:
            return None
        if value is None or str(value) == "":
            return None
        return str(value)
    return None


def _parse_bool(raw: str | None, default: bool) -> bool:
    if raw is None:
        return default
    text = str(raw).strip().lower()
    if text in _TRUE_VALUES:
        return True
    if text in _FALSE_VALUES:
        return False
    return default


def tg_event_enabled(settings: Any, event: str, default: bool = True) -> bool:
    """某事件的 TG 通知是否开启。

    ``event`` 可传事件名（archive/unlock/transfer/checkin 等）
    或完整设置键名。分开关落库非空时以分开关为准；
    否则回落总开关 ``tg_notify_enabled``；总开关也未落库时取 ``default``。
    """
    key = TG_EVENT_KEYS.get(str(event), str(event))
    raw = _stored_raw(settings, key)
    if raw is not None and str(raw).strip() != "":
        return _parse_bool(raw, default)
    master = _stored_raw(settings, "tg_notify_enabled")
    if master is not None and str(master).strip() != "":
        return _parse_bool(master, default)
    return default


async def emby_refresh(
    base_url: str, api_key: str, client: httpx.AsyncClient | None = None
) -> bool:
    """POST /emby/Library/Refresh 触发 Emby 全库刷新。"""
    base = (base_url or "").strip().rstrip("/")
    key = (api_key or "").strip()
    if not base or not key:
        return False
    url = f"{base}/emby/Library/Refresh"
    headers = {"X-Emby-Token": key}
    try:
        if client is not None:
            resp = await client.post(url, headers=headers)
        else:
            from .http_pool import get_shared_client

            own = get_shared_client("notify", timeout=15.0)
            resp = await own.post(url, headers=headers, timeout=15.0)
        return resp.status_code in (200, 204)
    except Exception:
        return False


async def tg_send(
    token: str, chat_id: str, text: str, client: httpx.AsyncClient | None = None
) -> bool:
    """POST Telegram Bot API sendMessage。"""
    bot_token = (token or "").strip()
    target = str(chat_id or "").strip()
    if not bot_token or not target:
        return False
    url = f"https://api.telegram.org/bot{bot_token}/sendMessage"
    payload = {"chat_id": target, "text": str(text or "")}
    try:
        if client is not None:
            resp = await client.post(url, json=payload)
        else:
            from .http_pool import get_shared_client

            own = get_shared_client("notify", timeout=15.0)
            resp = await own.post(url, json=payload, timeout=15.0)
        if resp.status_code != 200:
            return False
        try:
            data = resp.json()
        except Exception:
            return True
        if isinstance(data, dict) and "ok" in data:
            return bool(data["ok"])
        return True
    except Exception:
        return False


async def tg_send_photo(
    token: str, chat_id: str, photo: str, caption: str = "",
    client: httpx.AsyncClient | None = None,
) -> bool:
    """POST Telegram Bot API sendPhoto（photo 为 URL 或 file_id）。

    caption 上限 1024 字符，超长截断。失败返回 False 不抛异常。
    """
    bot_token = str(token or "").strip()
    target = str(chat_id or "").strip()
    photo_url = str(photo or "").strip()
    if not bot_token or not target or not photo_url:
        return False
    url = f"https://api.telegram.org/bot{bot_token}/sendPhoto"
    payload = {
        "chat_id": target,
        "photo": photo_url,
        "caption": str(caption or "")[:1024],
    }
    try:
        if client is not None:
            resp = await client.post(url, json=payload)
        else:
            from .http_pool import get_shared_client

            own = get_shared_client("notify", timeout=20.0)
            resp = await own.post(url, json=payload, timeout=20.0)
        if resp.status_code != 200:
            return False
        try:
            data = resp.json()
        except Exception:
            return True
        if isinstance(data, dict) and "ok" in data:
            return bool(data["ok"])
        return True
    except Exception:
        return False
