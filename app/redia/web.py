"""播放 Web 层：反代服务器 / 播放记录 / 直链缓存 / 播放设置（/playback）。

复用主应用的登录守卫、会话与模板环境；运行时句柄取 ``app.state.redia``。
115 登录入口在主应用 /p115（与秒传同一会话），本页只显示状态；
光鸭短信登录在本页，写入与追更共用的令牌键。
凭据纪律：cookie/令牌只经 SettingsStore 加密存取，页面绝不回显明文。
"""

from __future__ import annotations

import json
import logging
from datetime import datetime, timezone
from typing import Any
from urllib.parse import urlencode

from fastapi import APIRouter, Form, Request
from fastapi.responses import RedirectResponse

from ..notify import tg_send
from .drives.base import DriveError
from .strm import DRIVES, default_mappings, parse_mappings

logger = logging.getLogger("mymedia.redia.web")

router = APIRouter(prefix="/playback")

RESULT_LABELS = {
    "redirect": "302 直链",
    "proxy": "代理转发",
    "failed": "直链失败回退",
    "error": "错误",
}

TG_EVENT_FIELDS = (
    ("tg_notify_archive", "归档完成"),
    ("tg_notify_unlock", "解锁"),
    ("tg_notify_transfer", "转存"),
    ("tg_notify_checkin", "签到"),
    ("tg_notify_fail_302", "直链失败"),
    ("tg_notify_proxy_start", "反代启动"),
)


# ---------------------------------------------------------------------------
# 通用辅助（与主应用同风格，不反向依赖 app.main）
# ---------------------------------------------------------------------------

def _settings(request: Request) -> Any:
    return request.app.state.settings


def _db(request: Request) -> Any:
    return request.app.state.db


def _runtime(request: Request) -> Any:
    return getattr(request.app.state, "redia", None)


def _redirect(path: str, msg: str | None = None, err: str | None = None) -> RedirectResponse:
    qs: dict[str, str] = {}
    if msg:
        qs["msg"] = msg
    if err:
        qs["err"] = err
    url = path + (("?" + urlencode(qs)) if qs else "")
    return RedirectResponse(url, status_code=303)


def _redirect_settings(anchor: str, msg: str | None = None, err: str | None = None,
                       extra: dict[str, str] | None = None) -> RedirectResponse:
    """跳回设置中心对应分组（播放设置已统一归置到 /settings）。"""
    qs: dict[str, str] = dict(extra or {})
    if msg:
        qs["msg"] = msg
    if err:
        qs["err"] = err
    url = "/settings" + (("?" + urlencode(qs)) if qs else "") + f"#{anchor}"
    return RedirectResponse(url, status_code=303)


def _render(request: Request, name: str, status_code: int = 200, **ctx: Any):
    templates = request.app.state.templates
    settings = _settings(request)
    try:
        username = settings.get("web_username", "admin") or "admin"
    except Exception:
        username = "admin"
    from ..status import ui_status_context

    base: dict[str, Any] = {
        "username": username,
        "current_path": request.url.path,
        "msg": request.query_params.get("msg", ""),
        "err": request.query_params.get("err", ""),
        "result_labels": RESULT_LABELS,
        "ui_status": ui_status_context(request),
    }
    base.update(ctx)
    return templates.TemplateResponse(request, name, base, status_code=status_code)


def _mappings_to_text(mappings_json: str) -> str:
    lines = []
    for rule in parse_mappings(mappings_json):
        right = f"{rule.to_prefix} @{rule.drive}" if rule.to_prefix else rule.drive
        lines.append(f"{rule.from_prefix} => {right}")
    return "\n".join(lines)


def _parse_mappings_text(text: str) -> tuple[list[dict], str]:
    """每行 ``from => [to] drive``；返回 (规则列表, 错误信息)。"""
    rules: list[dict] = []
    for raw_line in (text or "").splitlines():
        line = raw_line.strip()
        if not line:
            continue
        if "=>" not in line:
            return [], f"映射行格式不正确：{line}（应为「源前缀 => 网盘」，如 /CloudNAS/115open/ => 115）"
        from_part, right = line.split("=>", 1)
        from_prefix = from_part.strip()
        right = right.strip()
        drive = ""
        to_prefix = ""
        if "@" in right:
            to_prefix, drive = right.rsplit("@", 1)
            to_prefix = to_prefix.strip()
            drive = drive.strip()
        elif right in DRIVES:
            drive = right
        else:
            parts = right.rsplit(None, 1)
            if len(parts) == 2 and parts[1] in DRIVES:
                to_prefix, drive = parts[0].strip(), parts[1]
        if not from_prefix or drive not in DRIVES:
            return [], f"映射行格式不正确：{line}（网盘须为 115 或 guangya）"
        rules.append({"from": from_prefix, "to": to_prefix, "drive": drive})
    return rules, ""


# ---------------------------------------------------------------------------
# 反代服务器
# ---------------------------------------------------------------------------

@router.get("")
async def servers_page(request: Request):
    runtime = _runtime(request)
    servers: list[dict[str, Any]] = []
    if runtime is not None:
        manager = runtime.manager
        for server in _db(request).list_redia_servers():
            entry = dict(server)
            entry["listen_status"] = manager.status.get(int(server["id"]), "未启动")
            entry["mappings_text"] = _mappings_to_text(
                str(server.get("mappings_json") or "[]"))
            servers.append(entry)
    return _render(request, "redia_servers.html", servers=servers,
                   redia_ready=runtime is not None)


@router.get("/servers/new")
async def server_new_page(request: Request):
    return _render(request, "redia_server_form.html", server=None,
                   mappings_text=_mappings_to_text(json.dumps(default_mappings())))


@router.get("/servers/{server_id}/edit")
async def server_edit_page(request: Request, server_id: int):
    server = _db(request).get_redia_server(server_id)
    if server is None:
        return _redirect("/playback", err="服务器不存在")
    return _render(request, "redia_server_form.html", server=server,
                   mappings_text=_mappings_to_text(str(server.get("mappings_json") or "[]")))


async def _save_server(request: Request, server_id: int | None, form: dict) -> Any:
    runtime = _runtime(request)
    if runtime is None:
        return _redirect("/playback", err="播放模块未就绪")
    db = _db(request)
    name = str(form.get("name") or "").strip()
    backend_url = str(form.get("backend_url") or "").strip().rstrip("/")
    kind = str(form.get("kind") or "emby")
    if kind not in ("emby", "generic"):
        kind = "generic"
    try:
        listen_port = int(float(form.get("listen_port") or 0))
    except (TypeError, ValueError):
        listen_port = 0
    if not name or not backend_url:
        return _redirect("/playback", err="名称与后端地址不能为空")
    if not backend_url.startswith(("http://", "https://")):
        return _redirect("/playback", err="后端地址须以 http:// 或 https:// 开头")
    if not (1 <= listen_port <= 65535):
        return _redirect("/playback", err="监听端口须在 1-65535 之间")
    for other in db.list_redia_servers():
        if int(other.get("listen_port") or 0) == listen_port \
                and int(other["id"]) != (server_id or 0):
            return _redirect(
                "/playback",
                err=f"端口 {listen_port} 已被「{other.get('name')}」占用")
    mappings, error = _parse_mappings_text(str(form.get("mappings_text") or ""))
    if error:
        return _redirect("/playback", err=error)
    data: dict[str, Any] = {
        "name": name,
        "kind": kind,
        "backend_url": backend_url,
        "listen_port": listen_port,
        "mappings_json": mappings,
        "direct_enabled": 1 if form.get("direct_enabled") else 0,
        "fallback_proxy": 1 if form.get("fallback_proxy") else 0,
        "enabled": 1 if form.get("enabled") else 0,
    }
    api_key = str(form.get("emby_api_key") or "").strip()
    if api_key:
        data["emby_api_key"] = api_key
    elif server_id is None:
        data["emby_api_key"] = ""
    if server_id is None:
        server_id = db.create_redia_server(data)
    else:
        db.update_redia_server(server_id, data)
    manager = runtime.manager
    ok = await manager.restart_server(int(server_id))
    status = manager.status.get(int(server_id), "")
    if data["enabled"] and not ok:
        return _redirect("/playback", err=f"服务器已保存，但监听启动失败：{status}")
    return _redirect("/playback", msg=f"服务器已保存（{status or '未启用'}）")


@router.post("/servers/new")
async def server_create(request: Request, name: str = Form(""), kind: str = Form("emby"),
                        backend_url: str = Form(""), listen_port: str = Form(""),
                        emby_api_key: str = Form(""), mappings_text: str = Form(""),
                        direct_enabled: str | None = Form(None),
                        fallback_proxy: str | None = Form(None),
                        enabled: str | None = Form(None)):
    return await _save_server(request, None, {
        "name": name, "kind": kind, "backend_url": backend_url,
        "listen_port": listen_port, "emby_api_key": emby_api_key,
        "mappings_text": mappings_text, "direct_enabled": direct_enabled,
        "fallback_proxy": fallback_proxy, "enabled": enabled,
    })


@router.post("/servers/{server_id}/edit")
async def server_update(request: Request, server_id: int, name: str = Form(""),
                        kind: str = Form("emby"), backend_url: str = Form(""),
                        listen_port: str = Form(""), emby_api_key: str = Form(""),
                        mappings_text: str = Form(""),
                        direct_enabled: str | None = Form(None),
                        fallback_proxy: str | None = Form(None),
                        enabled: str | None = Form(None)):
    if _db(request).get_redia_server(server_id) is None:
        return _redirect("/playback", err="服务器不存在")
    return await _save_server(request, server_id, {
        "name": name, "kind": kind, "backend_url": backend_url,
        "listen_port": listen_port, "emby_api_key": emby_api_key,
        "mappings_text": mappings_text, "direct_enabled": direct_enabled,
        "fallback_proxy": fallback_proxy, "enabled": enabled,
    })


@router.post("/servers/{server_id}/delete")
async def server_delete(request: Request, server_id: int):
    runtime = _runtime(request)
    if runtime is not None:
        await runtime.manager.stop_server(server_id)
    _db(request).delete_redia_server(server_id)
    return _redirect("/playback", msg="服务器已删除")


@router.post("/servers/{server_id}/restart")
async def server_restart(request: Request, server_id: int):
    runtime = _runtime(request)
    if runtime is None:
        return _redirect("/playback", err="播放模块未就绪")
    ok = await runtime.manager.restart_server(server_id)
    status = runtime.manager.status.get(server_id, "")
    if ok:
        return _redirect("/playback", msg=f"监听已重启（{status}）")
    return _redirect("/playback", err=f"监听重启失败：{status or '服务器未启用'}")


# ---------------------------------------------------------------------------
# 播放记录 / 直链缓存
# ---------------------------------------------------------------------------

RECORDS_PER_PAGE = 50


def _fmt_local_time(value: Any) -> str:
    """UTC ISO 时间 -> 本地 'MM-DD HH:MM:SS'；解析失败原样返回。"""
    text = str(value or "")
    if not text:
        return ""
    try:
        from datetime import datetime

        parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
        if parsed.tzinfo is not None:
            parsed = parsed.astimezone()
        return parsed.strftime("%m-%d %H:%M:%S")
    except (TypeError, ValueError):
        return text


@router.get("/records")
async def records_page(request: Request):
    result = request.query_params.get("result", "") or None
    db = _db(request)
    try:
        page = max(1, int(request.query_params.get("page", "1") or 1))
    except ValueError:
        page = 1
    count_fn = getattr(db, "count_redia_play_records", None)
    total = count_fn(result=result) if callable(count_fn) else None
    if total is not None:
        total_pages = max(1, (int(total) + RECORDS_PER_PAGE - 1) // RECORDS_PER_PAGE)
        page = min(page, total_pages)
    offset = (page - 1) * RECORDS_PER_PAGE
    try:
        records = db.list_redia_play_records(
            limit=RECORDS_PER_PAGE, result=result, offset=offset)
    except TypeError:  # 旧 DB 对象无 offset 参数：拉取后切片兜底
        records = db.list_redia_play_records(
            limit=RECORDS_PER_PAGE + offset, result=result)[offset:]
    if total is None:
        total_pages = page + 1 if len(records) == RECORDS_PER_PAGE else page
        total = (page - 1) * RECORDS_PER_PAGE + len(records)
    for rec in records:
        rec["created_fmt"] = _fmt_local_time(rec.get("created"))
    page_numbers = list(range(max(1, page - 2), min(total_pages, page + 2) + 1))
    return _render(request, "redia_records.html", records=records,
                   result=result or "", page=page, total_pages=total_pages,
                   total=total, per_page=RECORDS_PER_PAGE,
                   page_numbers=page_numbers,
                   has_prev=page > 1, has_next=page < total_pages)


@router.post("/records/clear")
async def records_clear(request: Request):
    form = await request.form()
    result = str(form.get("result") or "") or None
    deleted = _db(request).clear_redia_play_records(result=result)
    target = "/playback/records" + (f"?result={result}" if result else "")
    return _redirect(target, msg=f"已清空 {deleted} 条播放记录")


@router.post("/records/{record_id}/delete")
async def record_delete(request: Request, record_id: int):
    form = await request.form()
    result = str(form.get("result") or "") or None
    ok = _db(request).delete_redia_play_record(record_id)
    target = "/playback/records" + (f"?result={result}" if result else "")
    if ok:
        return _redirect(target, msg="已删除该条播放记录")
    return _redirect(target, err="记录不存在或已删除")


@router.get("/cache")
async def cache_page(request: Request):
    db = _db(request)
    db.redia_cache_prune_expired(datetime.now(timezone.utc).timestamp())
    entries = db.redia_cache_list(limit=200)
    now_ts = datetime.now(timezone.utc).timestamp()
    for entry in entries:
        entry["remaining_sec"] = max(0, int(float(entry.get("expires_at") or 0) - now_ts))
    return _render(request, "redia_cache.html", entries=entries)


@router.post("/cache/clear")
async def cache_clear(request: Request):
    removed = _db(request).redia_cache_clear()
    return _redirect("/playback/cache", msg=f"已清理 {removed} 条直链缓存")


@router.post("/cache/delete")
async def cache_delete(request: Request, cache_key: str = Form("")):
    _db(request).redia_cache_delete(cache_key)
    return _redirect("/playback/cache", msg="已删除该条缓存")


# ---------------------------------------------------------------------------
# 播放设置（已统一归置到设置中心 /settings#playback 与 #pan-accounts；
# GET 旧页 303 跳转，POST 保存与短信/测试端点保留兼容，保存后跳回设置中心）
# ---------------------------------------------------------------------------

@router.get("/settings")
async def settings_page(request: Request):
    """旧播放设置页：已统一归置到设置中心播放分组，303 跳转（保留 msg/err/sms_session）。"""
    extra: dict[str, str] = {}
    sms_session = request.query_params.get("sms_session", "")
    if sms_session:
        extra["sms_session"] = sms_session
    anchor = "pan-accounts" if sms_session else "playback"
    return _redirect_settings(
        anchor,
        msg=request.query_params.get("msg") or None,
        err=request.query_params.get("err") or None,
        extra=extra,
    )


@router.post("/settings")
async def settings_save(request: Request, url_cache_expire: str = Form("1800"),
                        ua_strategy: str = Form("client"), ua_fixed: str = Form(""),
                        drive_min_interval_sec: str = Form("0.35"),
                        tg_notify_archive: str | None = Form(None),
                        tg_notify_unlock: str | None = Form(None),
                        tg_notify_transfer: str | None = Form(None),
                        tg_notify_checkin: str | None = Form(None),
                        tg_notify_fail_302: str | None = Form(None),
                        tg_notify_proxy_start: str | None = Form(None)):
    settings = _settings(request)
    try:
        expire = max(0, int(float(url_cache_expire or 1800)))
    except (TypeError, ValueError):
        return _redirect_settings("playback", err="直链缓存秒数格式不正确")
    try:
        interval = float(drive_min_interval_sec or 0.35)
    except (TypeError, ValueError):
        return _redirect_settings("playback", err="网盘请求间隔格式不正确")
    settings.set("url_cache_expire", str(expire))
    settings.set("ua_strategy", "fixed" if ua_strategy == "fixed" else "client")
    settings.set("ua_fixed", (ua_fixed or "").strip())
    settings.set("drive_min_interval_sec", str(max(0.3, interval)))
    form_values = {
        "tg_notify_archive": tg_notify_archive,
        "tg_notify_unlock": tg_notify_unlock,
        "tg_notify_transfer": tg_notify_transfer,
        "tg_notify_checkin": tg_notify_checkin,
        "tg_notify_fail_302": tg_notify_fail_302,
        "tg_notify_proxy_start": tg_notify_proxy_start,
    }
    for key, _label in TG_EVENT_FIELDS:
        settings.set(key, "1" if form_values.get(key) else "0")
    runtime = _runtime(request)
    if runtime is not None:
        runtime.url_cache.default_expire = float(expire)
        try:
            runtime.p115._throttle.min_interval = max(0.3, interval)
        except Exception:
            pass
    return _redirect_settings("playback", msg="播放设置已保存")


@router.post("/settings/tg-test")
async def settings_tg_test(request: Request):
    settings = _settings(request)
    ok = await tg_send(settings.get_secret("tg_bot_token", ""),
                       settings.get("tg_chat_id", ""), "Tesee 通知测试：通道正常。")
    if ok:
        return _redirect_settings("notify", msg="TG 测试消息已发送")
    return _redirect_settings("notify", err="TG 测试失败，请检查 token 与 chat id")


@router.post("/settings/p115/test")
async def p115_test(request: Request):
    runtime = _runtime(request)
    if runtime is None:
        return _redirect_settings("pan-accounts", err="播放模块未就绪")
    result = await runtime.p115.check_login()
    if not result.get("ok"):
        return _redirect_settings("pan-accounts",
                                  err=str(result.get("message") or "115 测试失败"))
    try:
        root = await runtime.p115.list_root()
        return _redirect_settings("pan-accounts",
                                  msg=f"{result.get('message')}，根目录 {len(root)} 项")
    except DriveError as exc:
        return _redirect_settings("pan-accounts",
                                  err=f"115 登录正常但列根目录失败：{exc}")


@router.post("/settings/guangya/sms/send")
async def guangya_sms_send(request: Request, phone: str = Form("")):
    runtime = _runtime(request)
    if runtime is None:
        return _redirect_settings("pan-accounts", err="播放模块未就绪")
    try:
        result = await runtime.guangya.send_sms_code(phone)
    except DriveError as exc:
        return _redirect_settings("pan-accounts", err=str(exc))
    return _redirect_settings(
        "pan-accounts", msg=str(result.get("message") or "验证码已发送"),
        extra={"sms_session": str(result["session_id"])})


@router.post("/settings/guangya/sms/login")
async def guangya_sms_login(request: Request, session_id: str = Form(""),
                            code: str = Form("")):
    runtime = _runtime(request)
    if runtime is None:
        return _redirect_settings("pan-accounts", err="播放模块未就绪")
    try:
        result = await runtime.guangya.login_sms(session_id, code)
    except DriveError as exc:
        return _redirect_settings("pan-accounts", err=str(exc))
    return _redirect_settings("pan-accounts",
                              msg=str(result.get("message") or "光鸭登录成功"))


@router.post("/settings/guangya/test")
async def guangya_test(request: Request):
    runtime = _runtime(request)
    if runtime is None:
        return _redirect_settings("pan-accounts", err="播放模块未就绪")
    result = await runtime.guangya.check_login()
    if not result.get("ok"):
        return _redirect_settings("pan-accounts",
                                  err=str(result.get("message") or "光鸭测试失败"))
    try:
        root = await runtime.guangya.list_root()
        return _redirect_settings("pan-accounts",
                                  msg=f"{result.get('message')}，根目录 {len(root)} 项")
    except DriveError as exc:
        return _redirect_settings("pan-accounts",
                                  err=f"光鸭登录正常但列根目录失败：{exc}")
