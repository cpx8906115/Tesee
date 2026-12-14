"""全局状态聚合 + 仪表盘时间线（后端数据接口，界面渲染由前端步骤完成）。

- ``GET /api/status``：登录后可访问的轻量 JSON，聚合归档/同步/秒传/
  追更/播放/网盘/待处理计数，每组带 ``level``（ok/running/warn/error）
  供前端状态点使用。全部为本地 DB 查询；积分余额用最近一次已知值
  （签到总积分/解锁后余额中较新者）并标注时间，不发外部请求。
- ``recent_timeline``：归档历史/解锁记录/播放记录/转存记录合并排序，
  统一结构（时间/类型/标题/结果），仪表盘与状态接口共用。
"""

from __future__ import annotations

import asyncio
import copy
import hashlib
import logging
import threading
import time
from datetime import datetime, timedelta, timezone
from typing import Any, Callable

from fastapi import APIRouter, Request
from fastapi.responses import JSONResponse, Response

from .accounts import drive_account_statuses, drives_level
from .playback.runtime import today_play_stats

logger = logging.getLogger("mymedia.status")

router = APIRouter()

from .settings_util import LEVEL_ORDER, worst_level as _worst_level  # noqa: E402,F401

# ---------------------------------------------------------------------------
# /api/status 进程内 TTL 缓存（性能：状态聚合含数十次 SQLite 查询，
# 前端 30 秒轮询 + 每页首屏渲染都会触发；10 秒内复用同一结果，
# 并发请求经 asyncio.Lock 防击穿，只重算一次）。
# 缓存键含 db 对象本身（强引用防 id 复用），避免多 app（测试）串数据。
# 测试可注入时钟（set_status_clock）或清缓存（clear_status_cache）。
# ---------------------------------------------------------------------------

STATUS_CACHE_TTL = 10.0

_status_clock: Callable[[], float] = time.monotonic
_status_store: dict[Any, tuple[float, dict[str, Any]]] = {}
_status_stale_store: dict[Any, dict[str, Any]] = {}
_status_refreshing: set[Any] = set()
_status_store_lock = threading.Lock()
# 按事件循环分开存放防击穿锁：同一进程多轮 TestClient/测试会换 loop，
# 跨 loop 复用已绑定 loop 的 Lock 会报错。
_status_async_locks: dict[int, asyncio.Lock] = {}


def set_status_clock(clock: Callable[[], float] | None) -> None:
    """注入缓存时钟（测试用）；传 None 恢复 time.monotonic。"""
    global _status_clock
    _status_clock = clock or time.monotonic


def clear_status_cache() -> None:
    with _status_store_lock:
        _status_store.clear()
        _status_stale_store.clear()


def _status_cache_get(key: Any) -> dict[str, Any] | None:
    now = _status_clock()
    with _status_store_lock:
        entry = _status_store.get(key)
        if entry is None:
            return None
        expires_at, payload = entry
        if now >= expires_at:
            _status_store.pop(key, None)
            return None
        return copy.deepcopy(payload)


def _status_cache_put(key: Any, payload: dict[str, Any]) -> None:
    with _status_store_lock:
        if len(_status_store) >= 128:  # 防多 app 场景下条目无限累积
            now = _status_clock()
            for stale in [k for k, (exp, _p) in _status_store.items() if now >= exp]:
                _status_store.pop(stale, None)
            if len(_status_store) >= 128:
                _status_store.clear()
        _status_store[key] = (_status_clock() + STATUS_CACHE_TTL, copy.deepcopy(payload))
        _status_stale_store[key] = copy.deepcopy(payload)


def _get_status_async_lock() -> asyncio.Lock:
    loop_id = id(asyncio.get_running_loop())
    lock = _status_async_locks.get(loop_id)
    if lock is None:
        lock = asyncio.Lock()
        _status_async_locks[loop_id] = lock
    return lock


# ---------------------------------------------------------------------------
# HTTP 条件请求（ETag/304）：状态接口被前端 30 秒轮询，进程内 TTL 缓存
# 窗口内响应体不变，强 ETag（响应体 SHA-256）使条件请求可回 304 空体，
# 省带宽与前端 JSON 解析。ETag 基于实际下发字节计算，缓存命中与重算
# 路径走同一出口，保证两条路径的校验值一致。
# ---------------------------------------------------------------------------

API_CACHE_CONTROL = "private, no-cache"


def strong_etag(body: bytes) -> str:
    return f'"{hashlib.sha256(body).hexdigest()}"'


def _if_none_match_hit(header_value: str, etag: str) -> bool:
    """If-None-Match 命中判定：支持 ``*``、逗号列表与弱校验 ``W/`` 前缀。"""
    if not header_value:
        return False
    for candidate in header_value.split(","):
        tag = candidate.strip()
        if tag == "*":
            return True
        if tag.startswith("W/"):
            tag = tag[2:].strip()
        if tag == etag:
            return True
    return False


def etag_json_response(request: Request, payload: dict[str, Any]) -> Response:
    """带强 ETag 的 JSON 响应：If-None-Match 命中回 304 空体。

    304 保留 ETag 与 Cache-Control；200 下发 ``private, no-cache``
    要求客户端每次重验（配合 ETag 即走 304）。
    """
    response = JSONResponse(payload)
    etag = strong_etag(response.body)
    headers = {"ETag": etag, "Cache-Control": API_CACHE_CONTROL}
    if _if_none_match_hit(request.headers.get("if-none-match", ""), etag):
        return Response(status_code=304, headers=headers)
    response.headers.update(headers)
    return response

TIMELINE_TYPE_LABELS = {
    "archive": "归档",
    "unlock": "解锁",
    "play": "播放",
    "transfer": "转存",
}

_RESULT_LABELS = {
    # 归档
    "success": "成功", "skipped_conflict": "冲突跳过", "failed": "失败",
    "dry_run": "预演", "unmatched": "未匹配",
    # 播放
    "redirect": "302 直链", "proxy": "代理转发", "error": "错误",
    # 转存/解锁
    "ok": "成功", "done": "成功", "exists": "已存在", "pending": "待处理",
    "needs_login": "需重新登录", "needs_manual": "需手动处理",
}


def _parse_ts(value: Any) -> datetime:
    text = str(value or "").strip()
    if not text:
        return datetime.min.replace(tzinfo=timezone.utc)
    try:
        parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        try:
            parsed = datetime.strptime(text[:19], "%Y-%m-%d %H:%M:%S")
        except ValueError:
            return datetime.min.replace(tzinfo=timezone.utc)
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed


def _result_label(result: str) -> str:
    return _RESULT_LABELS.get(result, result or "—")


def _timeline_item(ts: Any, type_: str, title: Any, result: Any,
                   detail: Any = "") -> dict[str, Any]:
    result_text = str(result or "")
    return {
        "ts": str(ts or ""),
        "type": type_,
        "type_label": TIMELINE_TYPE_LABELS.get(type_, type_),
        "title": str(title or "—"),
        "result": result_text,
        "result_label": _result_label(result_text),
        "detail": str(detail or ""),
        "_sort": _parse_ts(ts),
    }


def recent_timeline(db: Any, limit: int = 20, per_source: int = 20) -> list[dict[str, Any]]:
    """合并最近活动：归档/解锁/播放/转存各取最近 N 条后按时间倒序。"""
    limit = max(1, int(limit or 20))
    per_source = max(limit, int(per_source or limit))
    items: list[dict[str, Any]] = []

    def _rows(sql: str, params: tuple = ()) -> list[dict]:
        try:
            return db.query_all(sql, params) or []
        except Exception:
            return []

    for row in _rows(
            "SELECT created, file_name, title, status, error FROM history "
            "ORDER BY id DESC LIMIT ?", (per_source,)):
        items.append(_timeline_item(
            row.get("created"), "archive",
            row.get("title") or row.get("file_name"),
            row.get("status"), row.get("error")))
    for row in _rows(
            "SELECT ts, title, status, error, source FROM tesee_unlock_log "
            "ORDER BY id DESC LIMIT ?", (per_source,)):
        items.append(_timeline_item(
            row.get("ts"), "unlock", row.get("title"),
            row.get("status"), row.get("error") or row.get("source")))
    for row in _rows(
            "SELECT created, item_name, result, drive, error "
            "FROM play_records ORDER BY id DESC LIMIT ?", (per_source,)):
        items.append(_timeline_item(
            row.get("created"), "play", row.get("item_name"),
            row.get("result"), row.get("error") or row.get("drive")))
    for row in _rows(
            "SELECT ts, status, detail, share_url, error FROM tesee_transfers "
            "ORDER BY id DESC LIMIT ?", (per_source,)):
        title = row.get("detail") or str(row.get("share_url") or "")[:60]
        items.append(_timeline_item(
            row.get("ts"), "transfer", title,
            row.get("status"), row.get("error")))

    items.sort(key=lambda item: item["_sort"], reverse=True)
    out = []
    for item in items[:limit]:
        item = dict(item)
        item.pop("_sort", None)
        out.append(item)
    return out


# ---------------------------------------------------------------------------
# 状态聚合
# ---------------------------------------------------------------------------

def _count(db: Any, sql: str, params: tuple = ()) -> int:
    try:
        row = db.query_one(sql, params)
        return int((row or {}).get("c") or 0)
    except Exception:
        return 0


def _archive_status(db: Any, watcher_enabled: bool) -> dict[str, Any]:
    since = (datetime.now(timezone.utc) - timedelta(hours=24)).isoformat(timespec="seconds")
    enabled = _count(db, "SELECT COUNT(*) AS c FROM tasks WHERE enabled=1")
    dry_run = _count(
        db, "SELECT COUNT(*) AS c FROM tasks WHERE enabled=1 AND dry_run=1")
    recent_failed = _count(
        db, "SELECT COUNT(*) AS c FROM history WHERE status='failed' AND created>=?",
        (since,))
    if recent_failed >= 3:
        level = "error"
    elif recent_failed > 0:
        level = "warn"
    elif watcher_enabled and enabled > 0:
        level = "running"
    else:
        level = "ok"
    return {
        "level": level,
        "tasks_total": _count(db, "SELECT COUNT(*) AS c FROM tasks"),
        "tasks_enabled": enabled,
        "tasks_dry_run": dry_run,
        "recent_failed_24h": recent_failed,
        "watcher_enabled": bool(watcher_enabled),
    }


def _rapid_status(db: Any, accounts: dict[str, dict[str, Any]]) -> dict[str, Any]:
    running = _count(
        db, "SELECT COUNT(*) AS c FROM rapid_runs WHERE status='running'")
    last = None
    try:
        last = db.query_one("SELECT * FROM rapid_runs ORDER BY id DESC LIMIT 1")
    except Exception:
        last = None
    last_status = str((last or {}).get("status") or "")
    p115 = accounts.get("p115") or {}
    tasks_enabled = _count(
        db, "SELECT COUNT(*) AS c FROM rapid_tasks WHERE enabled=1")
    if last_status in ("failed", "error"):
        level = "error"
    elif running > 0:
        level = "running"
    elif tasks_enabled > 0 and not p115.get("ok"):
        level = "warn"
    else:
        level = "ok"
    return {
        "level": level,
        "tasks_total": _count(db, "SELECT COUNT(*) AS c FROM rapid_tasks"),
        "tasks_enabled": tasks_enabled,
        "running": running,
        "last_status": last_status,
        "last_finished_at": str((last or {}).get("finished_at") or ""),
        "need_upload": _count(
            db, "SELECT COUNT(*) AS c FROM rapid_states WHERE status='need_upload'"),
        "account": {
            "ok": bool(p115.get("ok")), "configured": bool(p115.get("configured")),
            "state": p115.get("state"), "state_label": p115.get("state_label"),
            "last_verified": p115.get("last_verified"),
        },
    }


def _points_known(db: Any) -> dict[str, Any]:
    """积分资源站（HDHaven）积分最近已知值：签到总积分与解锁后余额取较新者。"""
    candidates: list[tuple[datetime, int, str, str]] = []
    try:
        row = db.query_one(
            "SELECT total, ts FROM tesee_checkin_log "
            "WHERE site='hdhaven' AND ok=1 AND total>0 ORDER BY id DESC LIMIT 1")
        if row and row.get("total") is not None:
            candidates.append((_parse_ts(row.get("ts")), int(row["total"]),
                               str(row.get("ts") or ""), "checkin"))
    except Exception:
        pass
    try:
        row = db.query_one(
            "SELECT points_after, ts FROM tesee_unlock_log "
            "WHERE points_after IS NOT NULL ORDER BY id DESC LIMIT 1")
        if row and row.get("points_after") is not None:
            candidates.append((_parse_ts(row.get("ts")), int(row["points_after"]),
                               str(row.get("ts") or ""), "unlock"))
    except Exception:
        pass
    if not candidates:
        return {"value": None, "at": "", "source": ""}
    _dt, value, at, source = max(candidates, key=lambda c: c[0])
    return {"value": value, "at": at, "source": source}


def _tesee_status(db: Any, settings: Any, tesee_runtime: Any,
                  background_started: bool = True) -> dict[str, Any]:
    scheduler_running = False
    if tesee_runtime is not None:
        scheduler = getattr(tesee_runtime, "scheduler", None)
        scheduler_running = bool(getattr(scheduler, "_running", False))
        thread = getattr(tesee_runtime, "_thread", None)
        if thread is not None and thread.is_alive():
            scheduler_running = True
    try:
        scheduler_enabled = settings.get_bool("tesee_scheduler_enabled", True)
    except Exception:
        scheduler_enabled = True
    pending = _count(
        db, "SELECT COUNT(*) AS c FROM tesee_transfers WHERE status='pending'")
    # 启动延迟窗口内后台调度尚未拉起属预期状态，不误报 error
    if (background_started and scheduler_enabled
            and tesee_runtime is not None and not scheduler_running):
        level = "error"
    elif pending > 0:
        level = "warn"
    elif scheduler_running:
        level = "running"
    else:
        level = "ok"
    return {
        "level": level,
        "scheduler_running": scheduler_running,
        "scheduler_enabled": bool(scheduler_enabled),
        "subs_total": _count(db, "SELECT COUNT(*) AS c FROM tesee_subs"),
        "subs_enabled": _count(
            db, "SELECT COUNT(*) AS c FROM tesee_subs WHERE enabled=1"),
        "subs_following": _count(
            db, "SELECT COUNT(*) AS c FROM tesee_subs WHERE state='following'"),
        "transfers_pending": pending,
        "points": _points_known(db),
    }


def _playback_status(db: Any, playback_runtime: Any,
                     proxies_enabled: bool = True) -> dict[str, Any]:
    """播放状态：今日播放计数与直链命中（反代监听已删除，无监听项）。"""
    stats = today_play_stats(db)
    level = "warn" if int(stats.get("failures") or 0) > 0 else "ok"
    return {
        "level": level,
        "listeners": [],
        "today_total": int(stats.get("total") or 0),
        "today_redirect": int(stats.get("redirect") or 0),
        "today_proxy": int(stats.get("proxy") or 0),
        "today_failed": int(stats.get("failed") or 0),
        "today_error": int(stats.get("error") or 0),
        "today_failures": int(stats.get("failures") or 0),
        "hit_rate": stats.get("hit_rate"),
        "hit_rate_display": stats.get("hit_rate_display"),
    }

def build_status(db: Any, settings: Any, *, watcher_enabled: bool = False,
                 tesee_runtime: Any = None, playback_runtime: Any = None,
                 proxies_enabled: bool = True,
                 timeline_limit: int = 10,
                 background_started: bool = True) -> dict[str, Any]:
    """聚合全局状态（纯本地查询，无外部请求）。"""
    accounts = drive_account_statuses(settings)
    archive = _archive_status(db, watcher_enabled)
    rapid = _rapid_status(db, accounts)
    tesee = _tesee_status(db, settings, tesee_runtime,
                          background_started=background_started)
    playback = _playback_status(db, playback_runtime, proxies_enabled=proxies_enabled)
    drives = {"level": drives_level(accounts), "accounts": accounts}
    pending = {
        "archive_failed_24h": archive["recent_failed_24h"],
        "transfers_pending": tesee["transfers_pending"],
        "play_failures_today": playback["today_failures"],
        "rapid_need_upload": rapid["need_upload"],
    }
    pending["total"] = sum(int(v) for v in pending.values())
    pending["level"] = "warn" if pending["total"] > 0 else "ok"
    overall = _worst_level([
        archive["level"], rapid["level"],
        tesee["level"], playback["level"], drives["level"], pending["level"],
    ])
    return {
        "ok": True,
        "generated_at": datetime.now(timezone.utc).isoformat(timespec="seconds"),
        "level": overall,
        "archive": archive,
        "rapid": rapid,
        "tesee": tesee,
        "playback": playback,
        "drives": drives,
        "pending": pending,
        "timeline": recent_timeline(db, limit=timeline_limit),
    }


def _status_cache_key(state: Any, timeline_limit: int) -> tuple[Any, int, bool]:
    # 用 db 对象本身作键（而非 id()）：对象被缓存强引用，id 不会被
    # 回收复用，避免新 app 误命中旧 app 的状态。background_started
    # 入键使延迟启动结束后的首个请求立即按新口径重算。
    return (getattr(state, "db", None), int(timeline_limit),
            bool(getattr(state, "background_started", True)))


def _build_status_for_state(state: Any, timeline_limit: int,
                            background_started: bool | None = None) -> dict[str, Any]:
    return build_status(
        state.db, state.settings,
        watcher_enabled=bool(getattr(state, "watcher_enabled", False)),
        tesee_runtime=getattr(state, "tesee", None),
        playback_runtime=getattr(state, "playback", None),
        proxies_enabled=bool(getattr(state, "proxies_enabled", True)),
        timeline_limit=timeline_limit,
        background_started=(bool(getattr(state, "background_started", True))
                            if background_started is None
                            else bool(background_started)),
    )


def warm_status_cache(state: Any,
                      variants: tuple[bool, ...] = (False, True)) -> bool:
    """启动预热：预跑一次状态聚合热身 DB 页缓存（同步，调用方放线程池）。

    只预跑不填缓存：状态缓存无代际失效，预填会让启动后 10 秒
    TTL 窗口内的状态变化（归档失败、转存待处理等）不可见；
    预跑后首渲现算只剩热页查询成本（冷建的大头是页缺失）。
    variants 保留兼容调用方（预跑口径与变体无关，聚合本身
    覆盖全部查询）。失败返回 False（不影响服务）。
    """
    try:
        _build_status_for_state(state, 10)
        # 不填 fresh/stale：只暖底层查询缓存，首屏 ui_status 冷建
        # 当前值，之后过期走 SWR，避免启动后状态变化被旧值遮住。
        return True
    except Exception:
        logger.exception("状态缓存预热失败（不影响服务）")
        return False


def ui_status_context(request: Request) -> dict[str, Any] | None:
    """页面首屏状态（侧边栏状态点/顶部状态栏服务端渲染用）。

    与 ``/api/status`` 同源同口径；优先命中 10 秒 TTL 缓存（与接口
    共用），未命中才同步聚合一次。任何失败都返回 None，模板回落到
    占位值并由前端轮询补齐，绝不影响页面本身。
    """
    try:
        state = request.app.state
        key = _status_cache_key(state, 10)
        payload = _status_cache_get(key)
        if payload is not None:
            return payload
        # SWR：有旧值先回旧值、后台单飞重建；冷启动无旧值时
        # 同步建一次（避免首屏状态点/徽标空白），之后走 SWR。
        with _status_store_lock:
            stale = copy.deepcopy(_status_stale_store.get(key))
            refreshing = key in _status_refreshing
            if stale is None and not refreshing:
                _status_refreshing.add(key)
                refreshing = True
                cold = True
            else:
                cold = False
                if not refreshing:
                    _status_refreshing.add(key)
        if cold:
            try:
                payload = _build_status_for_state(state, 10)
                _status_cache_put(key, payload)
                return payload
            finally:
                with _status_store_lock:
                    _status_refreshing.discard(key)
        if not refreshing:
            def _refresh() -> None:
                try:
                    _status_cache_put(
                        key, _build_status_for_state(state, 10))
                except Exception:
                    logger.exception("ui_status 后台刷新失败")
                finally:
                    with _status_store_lock:
                        _status_refreshing.discard(key)

            threading.Thread(
                target=_refresh, name="ui-status-refresh",
                daemon=True).start()
        return stale
    except Exception:
        logger.exception("首屏状态聚合失败（页面回落占位，轮询补齐）")
        return None


@router.get("/api/status")
async def api_status(request: Request):
    state = request.app.state
    try:
        limit = int(request.query_params.get("timeline_limit", "10"))
    except (TypeError, ValueError):
        limit = 10
    limit = max(1, min(limit, 50))
    key = _status_cache_key(state, limit)
    payload = _status_cache_get(key)
    if payload is None:
        # 防击穿：并发未命中只允许一个协程重算，其余等锁后复用结果。
        # 聚合为同步 SQLite 查询，放线程池执行不阻塞事件循环。
        async with _get_status_async_lock():
            payload = _status_cache_get(key)
            if payload is None:
                payload = await asyncio.to_thread(
                    _build_status_for_state, state, limit)
                _status_cache_put(key, payload)
    return etag_json_response(request, payload)
