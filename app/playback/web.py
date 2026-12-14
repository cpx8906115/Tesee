"""播放 Web 层：播放记录 / 直链缓存 / 播放设置（/playback）。

复用主应用的登录守卫、会话与模板环境；运行时句柄取 ``app.state.playback``。
115 登录入口在主应用 /p115（与秒传同一会话），本页只显示状态；
光鸭短信登录在本页，写入与追更共用的令牌键。
凭据纪律：cookie/令牌只经 SettingsStore 加密存取，页面绝不回显明文。
"""

from __future__ import annotations

import logging
from datetime import datetime, timezone
from typing import Any

from fastapi import APIRouter, Form, Request
from fastapi.responses import RedirectResponse

from ..web_util import redirect_to, render_page

logger = logging.getLogger("mymedia.playback.web")

router = APIRouter(prefix="/playback")

RESULT_LABELS = {
    "redirect": "302 直链",
    "proxy": "代理转发",
    "failed": "直链失败回退",
    "error": "错误",
}



# ---------------------------------------------------------------------------
# 通用辅助（与主应用同风格，不反向依赖 app.main）
# ---------------------------------------------------------------------------


def _settings(request: Request) -> Any:
    return request.app.state.settings


def _db(request: Request) -> Any:
    return request.app.state.db


def _runtime(request: Request) -> Any:
    return getattr(request.app.state, "playback", None)


def _redirect(path: str, msg: str | None = None, err: str | None = None) -> RedirectResponse:
    return redirect_to(path, msg, err)


def _render(request: Request, name: str, status_code: int = 200, **ctx: Any):
    return render_page(request, name, status_code,
                       extra_base={"result_labels": RESULT_LABELS}, **ctx)


@router.get("")
async def playback_root(request: Request):
    """旧反代服务器页入口：反代链已删除，跳转播放记录。"""
    return _redirect("/playback/records")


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
    count_fn = getattr(db, "count_play_records", None)
    total = count_fn(result=result) if callable(count_fn) else None
    if total is not None:
        total_pages = max(1, (int(total) + RECORDS_PER_PAGE - 1) // RECORDS_PER_PAGE)
        page = min(page, total_pages)
    offset = (page - 1) * RECORDS_PER_PAGE
    try:
        records = db.list_play_records(
            limit=RECORDS_PER_PAGE, result=result, offset=offset)
    except TypeError:  # 旧 DB 对象无 offset 参数：拉取后切片兜底
        records = db.list_play_records(
            limit=RECORDS_PER_PAGE + offset, result=result)[offset:]
    if total is None:
        total_pages = page + 1 if len(records) == RECORDS_PER_PAGE else page
        total = (page - 1) * RECORDS_PER_PAGE + len(records)
    for rec in records:
        rec["created_fmt"] = _fmt_local_time(rec.get("created"))
    page_numbers = list(range(max(1, page - 2), min(total_pages, page + 2) + 1))
    return _render(request, "play_records.html", records=records,
                   result=result or "", page=page, total_pages=total_pages,
                   total=total, per_page=RECORDS_PER_PAGE,
                   page_numbers=page_numbers,
                   has_prev=page > 1, has_next=page < total_pages)


@router.post("/records/clear")
async def records_clear(request: Request):
    form = await request.form()
    result = str(form.get("result") or "") or None
    deleted = _db(request).clear_play_records(result=result)
    target = "/playback/records" + (f"?result={result}" if result else "")
    return _redirect(target, msg=f"已清空 {deleted} 条播放记录")


@router.post("/records/{record_id}/delete")
async def record_delete(request: Request, record_id: int):
    form = await request.form()
    result = str(form.get("result") or "") or None
    ok = _db(request).delete_play_record(record_id)
    target = "/playback/records" + (f"?result={result}" if result else "")
    if ok:
        return _redirect(target, msg="已删除该条播放记录")
    return _redirect(target, err="记录不存在或已删除")


@router.get("/cache")
async def cache_page(request: Request):
    db = _db(request)
    db.url_cache_prune_expired(datetime.now(timezone.utc).timestamp())
    entries = db.url_cache_list(limit=200)
    now_ts = datetime.now(timezone.utc).timestamp()
    for entry in entries:
        entry["remaining_sec"] = max(0, int(float(entry.get("expires_at") or 0) - now_ts))
    return _render(request, "url_cache.html", entries=entries)


@router.post("/cache/clear")
async def cache_clear(request: Request):
    removed = _db(request).url_cache_clear()
    return _redirect("/playback/cache", msg=f"已清理 {removed} 条直链缓存")


@router.post("/cache/delete")
async def cache_delete(request: Request, cache_key: str = Form("")):
    _db(request).url_cache_delete(cache_key)
    return _redirect("/playback/cache", msg="已删除该条缓存")


