"""MP 子包通用工具：设置读写（兼容 SettingsStore 与 dict mock）、标题归一化。"""

from __future__ import annotations

from typing import Any
from ..settings_util import TRUTHY_OK_Y, is_set, normalize_title, sget, sget_bool, sget_float
from ..settings_util import sget_int, sget_secret, sset as _sset_util, sset_secret, to_int, truthy as _truthy_util

# 转出供 mp/pt 子包统一从 .common 导入
__all__ = [
    "is_set", "normalize_title", "sget", "sget_bool", "sget_float", "sget_int",
    "sget_secret", "sset", "sset_secret", "to_int", "truthy",
]


def sset(settings: Any, key: str, value: Any) -> None:
    _sset_util(settings, key, value, dict_mode="str")


def truthy(value: Any, default: bool = False) -> bool:
    return _truthy_util(value, default, true_values=TRUTHY_OK_Y)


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
