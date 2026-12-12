"""慢请求观测：请求耗时中间件 + 内存计数器 + slow_requests 落表。

- 全部请求计数与平均耗时走内存计数器（最近 1 小时滑动窗口，存
  (单调时钟, 耗时毫秒) 序列），不落库，避免每请求写库；
- 耗时超过阈值（默认 2 秒）的请求落 ``slow_requests`` 表（方法/路径/
  耗时/状态码/时间），不记录查询参数值（路径不含 query string）；
- ``GET /api/perf-summary`` 汇总近 1 小时请求数、平均耗时、慢请求数
  与慢请求 Top10（按方法+路径分组）；
- 系统状态（system_status）复用 :func:`slow_count_1h` 展示 slow_1h。

中间件为纯 ASGI（不缓冲响应体）：仅在 response.start 时记录状态码，
在响应结束时结算耗时，流式响应不受影响。
"""

from __future__ import annotations

import logging
import threading
import time
from collections import deque
from datetime import datetime, timedelta, timezone
from typing import Any

logger = logging.getLogger("mymedia.perf")

SLOW_THRESHOLD_MS = 2000.0
# 图片接口（海报墙批量拉图）冷启动常扎堆 ~2.1s，刚过通用阈值会批量
# 落表刷屏；单独提高到 5s，真卡死仍记录。
IMAGE_SLOW_THRESHOLD_MS = 5000.0
WINDOW_SEC = 3600.0

_SCHEMA = """
CREATE TABLE IF NOT EXISTS slow_requests (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    method TEXT,
    path TEXT,
    duration_ms REAL,
    status_code INTEGER,
    created TEXT
);
CREATE INDEX IF NOT EXISTS idx_slow_requests_created ON slow_requests(created);
CREATE INDEX IF NOT EXISTS idx_slow_requests_path ON slow_requests(path);
"""


def ensure_perf_tables(db: Any) -> None:
    """幂等建表（slow_requests）。"""
    try:
        db.executescript(_SCHEMA)
    except Exception:
        logger.exception("slow_requests 建表失败")


def _utc_now() -> datetime:
    return datetime.now(timezone.utc)


def _iso(dt: datetime) -> str:
    return dt.astimezone(timezone.utc).isoformat(timespec="seconds")


class RequestMetrics:
    """近 1 小时请求计数与耗时（内存滑动窗口，线程安全）。"""

    def __init__(self, window_sec: float = WINDOW_SEC) -> None:
        self.window_sec = float(window_sec)
        self._lock = threading.Lock()
        self._samples: deque[tuple[float, float]] = deque()

    def record(self, duration_ms: float, *, now: float | None = None) -> None:
        ts = time.monotonic() if now is None else float(now)
        with self._lock:
            self._samples.append((ts, float(duration_ms)))
            self._prune_locked(ts)

    def _prune_locked(self, now: float) -> None:
        cutoff = now - self.window_sec
        while self._samples and self._samples[0][0] < cutoff:
            self._samples.popleft()

    def summary(self, *, now: float | None = None) -> dict[str, Any]:
        ts = time.monotonic() if now is None else float(now)
        with self._lock:
            self._prune_locked(ts)
            count = len(self._samples)
            avg = (sum(d for _t, d in self._samples) / count) if count else None
        return {
            "requests_1h": count,
            "avg_ms": round(avg, 1) if avg is not None else None,
        }

    def clear(self) -> None:
        with self._lock:
            self._samples.clear()


def record_slow_request(db: Any, method: str, path: str,
                        duration_ms: float, status_code: int) -> None:
    """落一条慢请求记录（失败只记日志，不影响响应）。"""
    try:
        db.execute(
            "INSERT INTO slow_requests (method, path, duration_ms, status_code, created) "
            "VALUES (?, ?, ?, ?, ?)",
            (str(method or "")[:16], str(path or "")[:512],
             round(float(duration_ms), 1), int(status_code or 0), _iso(_utc_now())),
        )
    except Exception:
        logger.exception("慢请求落表失败")


def slow_count_1h(db: Any, *, now: datetime | None = None) -> int:
    """近 1 小时慢请求数（表不存在/查询失败时返回 0，不抛）。"""
    try:
        since = _iso((now or _utc_now()) - timedelta(seconds=WINDOW_SEC))
        row = db.query_one(
            "SELECT COUNT(*) AS c FROM slow_requests WHERE created>=?", (since,))
        return int((row or {}).get("c") or 0)
    except Exception:
        return 0


def perf_summary(db: Any, metrics: RequestMetrics | None = None) -> dict[str, Any]:
    """近 1 小时性能汇总：请求数/平均耗时（内存）+ 慢请求数与 Top10（落表）。"""
    base = metrics.summary() if metrics is not None else {
        "requests_1h": 0, "avg_ms": None}
    since = _iso(_utc_now() - timedelta(seconds=WINDOW_SEC))
    slow_1h = 0
    top: list[dict[str, Any]] = []
    try:
        row = db.query_one(
            "SELECT COUNT(*) AS c FROM slow_requests WHERE created>=?", (since,))
        slow_1h = int((row or {}).get("c") or 0)
        rows = db.query_all(
            "SELECT method, path, COUNT(*) AS n, MAX(duration_ms) AS max_ms, "
            "AVG(duration_ms) AS avg_ms, MAX(created) AS last_at "
            "FROM slow_requests WHERE created>=? "
            "GROUP BY method, path ORDER BY max_ms DESC LIMIT 10",
            (since,))
        for r in rows or []:
            top.append({
                "method": str(r.get("method") or ""),
                "path": str(r.get("path") or ""),
                "count": int(r.get("n") or 0),
                "max_ms": round(float(r.get("max_ms") or 0), 1),
                "avg_ms": round(float(r.get("avg_ms") or 0), 1),
                "last_at": str(r.get("last_at") or ""),
            })
    except Exception:
        logger.exception("慢请求汇总查询失败")
    return {
        "ok": True,
        "window_sec": int(WINDOW_SEC),
        "requests_1h": int(base.get("requests_1h") or 0),
        "avg_ms": base.get("avg_ms"),
        "slow_1h": slow_1h,
        "slow_threshold_ms": SLOW_THRESHOLD_MS,
        "slow_top10": top,
    }


class PerfMiddleware:
    """纯 ASGI 耗时中间件：计数全部请求，超阈值落 slow_requests。

    阈值默认 2000ms；``app.state.perf_threshold_ms`` 可覆盖（测试用）。
    指标对象取 ``app.state.perf_metrics``，DB 取 ``app.state.db``；
    任一缺失时静默跳过对应记录，绝不影响响应。
    """

    def __init__(self, app: Any) -> None:
        self.app = app

    async def __call__(self, scope: dict, receive: Any, send: Any) -> None:
        if scope.get("type") != "http":
            await self.app(scope, receive, send)
            return
        started = time.monotonic()
        status_code = 0
        finished = False

        def _settle() -> None:
            nonlocal finished
            if finished:
                return
            finished = True
            duration_ms = (time.monotonic() - started) * 1000.0
            try:
                app = scope.get("app")
                state = getattr(app, "state", None)
                metrics = getattr(state, "perf_metrics", None)
                if metrics is not None:
                    metrics.record(duration_ms)
                threshold = float(
                    getattr(state, "perf_threshold_ms", SLOW_THRESHOLD_MS)
                    or SLOW_THRESHOLD_MS)
                if "/image/" in str(scope.get("path") or ""):
                    threshold = max(threshold, IMAGE_SLOW_THRESHOLD_MS)
                if duration_ms > threshold:
                    db = getattr(state, "db", None)
                    if db is not None:
                        # 落表走线程池：同步 DB 写不阻塞事件循环
                        # （慢请求扎堆时更不能拖慢后续请求）
                        import asyncio

                        try:
                            asyncio.get_running_loop().run_in_executor(
                                None, record_slow_request, db,
                                str(scope.get("method") or ""),
                                str(scope.get("path") or ""), duration_ms,
                                status_code)
                        except RuntimeError:
                            record_slow_request(
                                db, str(scope.get("method") or ""),
                                str(scope.get("path") or ""), duration_ms,
                                status_code)
            except Exception:
                logger.exception("性能指标记录失败")

        async def send_with_timing(message: dict) -> None:
            nonlocal status_code
            if message.get("type") == "http.response.start":
                status_code = int(message.get("status") or 0)
            await send(message)
            if message.get("type") == "http.response.body" and not message.get("more_body"):
                _settle()

        try:
            await self.app(scope, receive, send_with_timing)
        finally:
            _settle()
