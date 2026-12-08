"""MP 子包通用工具：设置读写（兼容 SettingsStore 与 dict mock）、标题归一化。"""

from __future__ import annotations

import re
from typing import Any


def sget(settings: Any, key: str, default: str = "") -> str:
    if settings is None:
        return default
    if isinstance(settings, dict):
        value = settings.get(key, default)
        return default if value is None else str(value)
    fn = getattr(settings, "get", None)
    if callable(fn):
        try:
            value = fn(key, default)
        except TypeError:
            try:
                value = fn(key)
            except Exception:
                return default
        except Exception:
            return default
        return default if value is None else str(value)
    return default


def sget_secret(settings: Any, key: str) -> str:
    if settings is None:
        return ""
    if isinstance(settings, dict):
        value = settings.get(key, "")
        return "" if value is None else str(value)
    fn = getattr(settings, "get_secret", None)
    if callable(fn):
        try:
            value = fn(key)
            return "" if value is None else str(value)
        except Exception:
            pass
    return sget(settings, key, "")


def sset(settings: Any, key: str, value: Any) -> None:
    if settings is None:
        return
    if isinstance(settings, dict):
        settings[key] = "" if value is None else str(value)
        return
    fn = getattr(settings, "set", None)
    if callable(fn):
        fn(key, value)


def sset_secret(settings: Any, key: str, value: str) -> None:
    if settings is None:
        return
    if isinstance(settings, dict):
        settings[key] = value
        return
    fn = getattr(settings, "set_secret", None)
    if callable(fn):
        fn(key, value)
        return
    sset(settings, key, value)


def sget_int(settings: Any, key: str, default: int = 0) -> int:
    fn = getattr(settings, "get_int", None)
    if callable(fn) and not isinstance(settings, dict):
        try:
            return int(fn(key, default))
        except Exception:
            pass
    raw = sget(settings, key, "")
    try:
        return int(float(raw)) if raw != "" else default
    except (TypeError, ValueError):
        return default


def sget_bool(settings: Any, key: str, default: bool = False) -> bool:
    fn = getattr(settings, "get_bool", None)
    if callable(fn) and not isinstance(settings, dict):
        try:
            return bool(fn(key, default))
        except Exception:
            pass
    raw = sget(settings, key, "").strip().lower()
    if raw == "":
        return default
    return raw in ("1", "true", "yes", "on", "y")


def sget_float(settings: Any, key: str, default: float = 0.0) -> float:
    raw = sget(settings, key, "")
    try:
        return float(raw) if raw != "" else default
    except (TypeError, ValueError):
        return default


def is_set(settings: Any, key: str) -> bool:
    fn = getattr(settings, "is_set", None)
    if callable(fn) and not isinstance(settings, dict):
        try:
            return bool(fn(key))
        except Exception:
            pass
    return bool(sget_secret(settings, key))


def truthy(value: Any, default: bool = False) -> bool:
    if value is None:
        return default
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        return value.strip().lower() in ("1", "true", "yes", "on", "y", "ok")
    return bool(value)


def to_int(value: Any, default: int | None = None) -> int | None:
    try:
        if value is None or (isinstance(value, str) and value.strip() == ""):
            return default
        return int(float(value))
    except Exception:
        return default


def normalize_title(text: str) -> str:
    """标题归一化：小写、去空格标点，只留字母数字与 CJK（匹配打分用）。"""
    lowered = str(text or "").lower()
    return re.sub(r"[^0-9a-z\u4e00-\u9fff]+", "", lowered)


def poster_url(poster_path: str, size: str = "w342") -> str:
    p = str(poster_path or "")
    if p.startswith(("http://", "https://")):
        return p
    if p.startswith("/"):
        return f"https://image.tmdb.org/t/p/{size}{p}"
    return ""


async def tg_notify(settings: Any, event: str, text: str) -> bool:
    """按 tg_notify_* 分事件开关发送 TG 通知；失败静默返回 False。"""
    try:
        from ..notify import tg_event_enabled, tg_send

        if not tg_event_enabled(settings, event):
            return False
        return await tg_send(
            sget_secret(settings, "tg_bot_token"),
            sget(settings, "tg_chat_id"),
            text,
        )
    except Exception:
        return False
