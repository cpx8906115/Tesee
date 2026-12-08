"""网盘账号中心后端：115 / 光鸭 / 123 登录状态的统一数据源。

约定：
- 本模块只读 settings 中已保存的登录态与最近验证记录，绝不发网络请求
  （状态接口须快）；真实探活在设置中心网盘分组的「测试连接」动作里完成，
  探活结果回写 ``p115_check_ok/p115_check_at``、``guangya_verified_at``、
  ``p123_verified_at`` 后在此统一呈现；
- 账号管理入口已统一到设置中心 ``/settings#pan-accounts``；``/accounts``
  旧入口 303 跳转至此。登录动作复用既有端点：115 扫码 ``/p115/qr/*``，
  光鸭/123 扫码与短信 ``/tesee/accounts/{pan}/qr/*`` 与 ``/sms/*``，
  状态数据与本模块同源；
- 凭据只判断「是否已设置」，绝不回显明文。
"""

from __future__ import annotations

import logging
import time
from typing import Any

from fastapi import APIRouter, Request

logger = logging.getLogger("mymedia.accounts")

router = APIRouter()


def _sget(settings: Any, key: str, default: str = "") -> str:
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


def _sget_secret(settings: Any, key: str) -> str:
    try:
        value = settings.get_secret(key)
    except Exception:
        value = _sget(settings, key, "")
    return "" if value is None else str(value)


def _p115_status(settings: Any) -> dict[str, Any]:
    userid = _sget(settings, "p115_userid", "")
    login_at = _sget(settings, "p115_login_at", "")
    check_at = _sget(settings, "p115_check_at", "")
    last_verified = check_at or login_at
    if not _sget_secret(settings, "p115_cookie").strip():
        return {
            "key": "p115", "label": "115 网盘", "configured": False, "ok": False,
            "state": "logged_out", "state_label": "未登录", "level": "warn",
            "message": "尚未登录 115（秒传/转存/播放直链共用同一会话）",
            "last_verified": last_verified, "userid": userid,
            "login_url": "/settings#pan-accounts",
        }
    if _sget(settings, "p115_check_ok", "") == "0":
        return {
            "key": "p115", "label": "115 网盘", "configured": True, "ok": False,
            "state": "expired", "state_label": "登录可能已失效", "level": "error",
            "message": "上次检测未通过，请到 115 账号页重新扫码",
            "last_verified": last_verified, "userid": userid,
            "login_url": "/settings#pan-accounts",
        }
    return {
        "key": "p115", "label": "115 网盘", "configured": True, "ok": True,
        "state": "logged_in", "state_label": "已登录", "level": "ok",
        "message": "115 登录态已保存（秒传/转存/播放直链共用）",
        "last_verified": last_verified, "userid": userid,
        "login_url": "/settings#pan-accounts",
    }


def _guangya_status(settings: Any, now_ts: float) -> dict[str, Any]:
    access = _sget_secret(settings, "guangya_access_token").strip() \
        or _sget_secret(settings, "guangya_token").strip()
    refresh = _sget_secret(settings, "guangya_refresh_token").strip()
    last_verified = _sget(settings, "guangya_verified_at", "")
    try:
        expires_at = float(_sget(settings, "guangya_token_expires_at", "") or 0)
    except (TypeError, ValueError):
        expires_at = 0.0
    base = {
        "key": "guangya", "label": "光鸭云盘",
        "last_verified": last_verified,
        "token_expires_at": int(expires_at) if expires_at else None,
        "login_url": "/settings#pan-accounts",
    }
    if not access and not refresh:
        return {**base, "configured": False, "ok": False,
                "state": "logged_out", "state_label": "未登录", "level": "warn",
                "message": "光鸭未登录（设置中心网盘分组短信/扫码登录）"}
    if access and expires_at and expires_at <= now_ts and not refresh:
        return {**base, "configured": True, "ok": False,
                "state": "expired", "state_label": "登录已失效", "level": "error",
                "message": "光鸭令牌已过期且无刷新令牌，请重新登录"}
    return {**base, "configured": True, "ok": True,
            "state": "logged_in", "state_label": "已登录", "level": "ok",
            "message": "光鸭令牌已保存（转存/播放直链共用，过期自动刷新）"}


def _p123_status(settings: Any) -> dict[str, Any]:
    token = _sget_secret(settings, "p123_token").strip()
    username = _sget(settings, "p123_username", "").strip()
    password_set = bool(_sget_secret(settings, "p123_password").strip())
    last_verified = _sget(settings, "p123_verified_at", "")
    base = {
        "key": "p123", "label": "123 云盘",
        "last_verified": last_verified, "username": username,
        "login_url": "/settings#pan-accounts",
    }
    if not token and not (username and password_set):
        return {**base, "configured": False, "ok": False,
                "state": "logged_out", "state_label": "未登录", "level": "warn",
                "message": "123 未登录（设置中心网盘分组扫码/短信/密码登录）"}
    return {**base, "configured": True, "ok": True,
            "state": "logged_in", "state_label": "已登录", "level": "ok",
            "message": "123 登录态已保存"}


def drive_account_statuses(settings: Any) -> dict[str, dict[str, Any]]:
    """三网盘登录状态统一查询（无网络请求）：{p115/guangya/p123: 状态}。"""
    now_ts = time.time()
    return {
        "p115": _p115_status(settings),
        "guangya": _guangya_status(settings, now_ts),
        "p123": _p123_status(settings),
    }


def drives_level(statuses: dict[str, dict[str, Any]]) -> str:
    """网盘组聚合 level：任一已配置但失效=error；任一未配置=warn；全好=ok。"""
    levels = [str(s.get("level") or "ok") for s in statuses.values()]
    if "error" in levels:
        return "error"
    if "warn" in levels:
        return "warn"
    return "ok"


# ---------------------------------------------------------------------------
# /accounts 旧入口：设置中心重构后统一跳转 /settings#pan-accounts。
# 本模块保留 drive_account_statuses / drives_level 供设置中心与状态接口复用；
# accounts.html 模板保留但不再渲染（旧链接经此跳转进入设置中心网盘分组）。
# ---------------------------------------------------------------------------

@router.get("/accounts")
async def accounts_page(request: Request):
    from urllib.parse import urlencode

    from fastapi.responses import RedirectResponse

    qs: dict[str, str] = {}
    for key in ("msg", "err"):
        value = request.query_params.get(key, "")
        if value:
            qs[key] = value
    url = "/settings" + (("?" + urlencode(qs)) if qs else "") + "#pan-accounts"
    return RedirectResponse(url, status_code=303)
