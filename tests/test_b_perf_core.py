"""B 组性能核心回归：DB 只读连接池 / 纯 ASGI 中间件 + 线程池限流 /
Docker stats 降频缓存 / 回填让行 + 代际 bump 合并去抖。"""

from __future__ import annotations

import asyncio
import sqlite3
import threading
import time

import httpx
import pytest
from starlette.middleware.base import BaseHTTPMiddleware
from starlette.testclient import TestClient

from app import perf
from app.db import Database
from app.main import AuthMiddleware, create_app

PASSWORD = "b-perf-test-password"


@pytest.fixture()
def file_db(tmp_path):
    db = Database(tmp_path / "t.db")
    yield db
    db.close()


# ---------------------------------------------------------------------------
# 1) DB 只读连接池
# ---------------------------------------------------------------------------

def test_ro_pool_reuses_connection(file_db):
    with file_db.read_connection() as first:
        first_id = id(first)
    with file_db.read_connection() as second:
        assert id(second) == first_id, "顺序借用应复用池内连接"
    assert file_db._ro_created == 1


def test_ro_pool_bounded_with_overflow(file_db):
    file_db.RO_POOL_WAIT_SEC = 0.05
    held = [file_db._checkout_ro() for _ in range(Database.RO_POOL_SIZE)]
    assert len({id(c) for c, _ in held}) == Database.RO_POOL_SIZE
    assert all(pooled for _, pooled in held)
    overflow, pooled = file_db._checkout_ro()
    assert pooled is False, "池满超时应给一次性溢出连接而非死锁"
    file_db._checkin_ro(overflow, pooled)
    with pytest.raises(sqlite3.ProgrammingError):
        overflow.execute("SELECT 1")
    for conn, pooled in held:
        file_db._checkin_ro(conn, pooled)
    assert file_db._ro_created == Database.RO_POOL_SIZE
    assert file_db._ro_pool.qsize() == Database.RO_POOL_SIZE


def test_ro_pool_concurrent_readers_and_writer(file_db):
    file_db.execute("INSERT INTO settings(key, value) VALUES('k', 'v0')")
    errors: list[BaseException] = []

    def reader():
        try:
            for _ in range(40):
                row = file_db.query_one(
                    "SELECT value FROM settings WHERE key='k'")
                assert row is not None
        except BaseException as exc:  # noqa: BLE001
            errors.append(exc)

    threads = [threading.Thread(target=reader) for _ in range(8)]
    for t in threads:
        t.start()
    for i in range(20):
        file_db.execute(
            "UPDATE settings SET value=? WHERE key='k'", (f"v{i}",))
    for t in threads:
        t.join()
    assert errors == []
    assert file_db._ro_created <= Database.RO_POOL_SIZE


def test_query_select_uses_pool_and_nested_read_your_write(file_db):
    file_db.execute("INSERT INTO settings(key, value) VALUES('k', 'v1')")
    assert file_db.query_one(
        "SELECT value FROM settings WHERE key='k'")["value"] == "v1"
    assert file_db._ro_created >= 1, "纯 SELECT 应走 RO 连接池"
    # 写连接上下文内嵌套纯读必须看到未提交写（回共享连接）
    with file_db.connection() as conn:
        conn.execute("UPDATE settings SET value='v2' WHERE key='k'")
        assert file_db.query_one(
            "SELECT value FROM settings WHERE key='k'")["value"] == "v2"
    assert file_db.query_one(
        "SELECT value FROM settings WHERE key='k'")["value"] == "v2"


def test_use_ro_pool_classification(file_db):
    assert file_db._use_ro_pool("SELECT 1")
    assert file_db._use_ro_pool("  with t as (select 1) select * from t")
    assert not file_db._use_ro_pool(
        "WITH t AS (SELECT 1) DELETE FROM settings")
    assert not file_db._use_ro_pool("UPDATE settings SET value='x'")
    assert not file_db._use_ro_pool("PRAGMA table_info(settings)")


def test_ro_connection_rejects_writes_and_recovers(file_db):
    with pytest.raises(sqlite3.OperationalError):
        with file_db.read_connection() as conn:
            conn.execute(
                "INSERT INTO settings(key, value) VALUES('x', 'y')")
    # 坏事务归还时已回滚，池连接仍可用
    assert file_db.query_one("SELECT 1 AS x")["x"] == 1


def test_close_drains_pool_and_recreates(file_db):
    assert file_db.query_one("SELECT 1 AS x")["x"] == 1
    assert file_db._ro_pool.qsize() == 1
    file_db.close()
    assert file_db._ro_pool.qsize() == 0
    assert file_db._ro_created == 0
    assert file_db.query_one("SELECT 2 AS x")["x"] == 2


def test_memory_db_read_connection_fallback():
    db = Database(":memory:")
    with db.read_connection() as conn:
        assert conn.execute("SELECT 1").fetchone()[0] == 1
    assert db.query_one("SELECT 1 AS x")["x"] == 1
    db.close()


# ---------------------------------------------------------------------------
# 2) 纯 ASGI 中间件 + 线程池限流
# ---------------------------------------------------------------------------

def test_middlewares_are_pure_asgi():
    from app.license import LicenseMiddleware

    assert not issubclass(AuthMiddleware, BaseHTTPMiddleware)
    assert not issubclass(LicenseMiddleware, BaseHTTPMiddleware)


def test_auth_middleware_redirect_and_pass(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False,
                     startup_delay=0)
    with TestClient(app, raise_server_exceptions=False) as client:
        assert client.get("/healthz").status_code == 200
        resp = client.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303
        # 已登录（setup 种会话 cookie）：首页放行
        assert client.get("/").status_code == 200
        client.cookies.clear()
        resp = client.get("/", follow_redirects=False)
        assert resp.status_code == 303
        assert resp.headers["location"].startswith("/login?next=")


async def test_license_middleware_pure_asgi(monkeypatch):
    import app.license as license_mod

    class FakeManager:
        mode = "enforce"

        def feature_allowed(self, feature):
            return False

        def state(self):
            return "unlicensed"

    monkeypatch.setattr(license_mod, "get_license_manager",
                        lambda request: FakeManager())
    monkeypatch.setattr(license_mod, "feature_for_path",
                        lambda path: "media" if "/media" in path
                        else None)
    seen = []

    async def inner(scope, receive, send):
        seen.append(scope["path"])
        await send({"type": "http.response.start", "status": 200,
                    "headers": []})
        await send({"type": "http.response.body", "body": b"ok"})

    middleware = license_mod.LicenseMiddleware(inner)

    async def call(path):
        messages = []

        async def receive():
            return {"type": "http.request"}

        async def send(message):
            messages.append(message)

        scope = {"type": "http", "method": "GET", "path": path,
                 "headers": [], "query_string": b"", "scheme": "http",
                 "server": ("t", 80), "client": ("c", 1)}
        await middleware(scope, receive, send)
        return messages

    locked = await call("/api/media/x")
    # /api/media/x 命中 feature 且未授权 → 403 JSON，不进 inner
    assert locked[0]["status"] == 403
    assert seen == []
    allowed = await call("/other")
    assert allowed[0]["status"] == 200
    assert seen == ["/other"]


async def test_install_threadpool_limits():
    import anyio

    workers = perf.install_threadpool_limits(3)
    assert workers == 3
    loop = asyncio.get_running_loop()
    assert loop._default_executor._max_workers == 3
    assert anyio.to_thread.current_default_thread_limiter(
    ).total_tokens == 3
    # to_thread 仍可用（限流不是禁用）
    assert await asyncio.to_thread(lambda: 42) == 42


# ---------------------------------------------------------------------------
# 3) Docker stats 降频 + 缓存单飞
# ---------------------------------------------------------------------------

def test_system_status_ttls_lowered_frequency():
    import app.system_status as ss

    assert ss.DOCKER_CACHE_TTL >= 60.0
    assert ss.STATS_CACHE_TTL >= 60.0
    assert ss.SYSTEM_STATUS_CACHE_TTL >= 30.0


async def test_container_stats_cached_and_single_flight():
    import app.system_status as ss

    fake_now = [5000.0]
    ss._stats_store.clear()
    ss.set_system_status_clock(lambda: fake_now[0])
    hits = {"n": 0}

    def handler(request: httpx.Request) -> httpx.Response:
        hits["n"] += 1
        return httpx.Response(200, json={
            "cpu_stats": {
                "cpu_usage": {"total_usage": 200},
                "system_cpu_usage": 2000, "online_cpus": 2},
            "precpu_stats": {
                "cpu_usage": {"total_usage": 100},
                "system_cpu_usage": 1000},
            "memory_stats": {"usage": 1000, "limit": 4000,
                             "stats": {"cache": 200}},
        })

    client = httpx.AsyncClient(
        transport=httpx.MockTransport(handler), base_url="http://docker")
    try:
        # 并发未命中只发一轮逐容器请求
        results = await asyncio.gather(*(
            ss.fetch_container_stats(["abc"], client=client)
            for _ in range(5)))
        assert hits["n"] == 1
        assert all(r["abc"]["mem_used_bytes"] == 800 for r in results)
        # TTL 内命中缓存
        await ss.fetch_container_stats(["abc"], client=client)
        assert hits["n"] == 1
        # 60 秒后过期重取
        fake_now[0] += ss.STATS_CACHE_TTL + 1
        await ss.fetch_container_stats(["abc"], client=client)
        assert hits["n"] == 2
    finally:
        await client.aclose()
        ss.set_system_status_clock(None)
        ss._stats_store.clear()


# ---------------------------------------------------------------------------
# 4) 回填让行 + 代际 bump 合并去抖
# ---------------------------------------------------------------------------

def test_foreground_activity_signal():
    perf.reset_foreground_activity()
    try:
        assert perf.foreground_active(3.0) is False
        perf.note_request_start()
        assert perf.foreground_active(3.0) is True
        perf.note_request_end()
        # 刚结束仍在窗口内；窗口外不活跃
        assert perf.foreground_active(3.0) is True
        assert perf.foreground_active(
            3.0, now=time.monotonic() + 10) is False
    finally:
        perf.reset_foreground_activity()


def _bare_runtime():
    from app.mediaserver.runtime import MediaServerRuntime

    runtime = MediaServerRuntime.__new__(MediaServerRuntime)
    runtime.backfill_foreground_window_sec = 12.0
    runtime.backfill_foreground_pause_sec = 2.0
    return runtime


async def test_backfill_yields_when_foreground_active():
    runtime = _bare_runtime()
    perf.reset_foreground_activity()
    try:
        assert runtime._backfill_pause_sec(0.35) == 0.35
        perf.note_request_start()
        assert runtime._backfill_pause_sec(0.35) == 2.0, \
            "前台活跃时回填间隔应拉长让行"
        # base=0 明确不限速（测试/手动触发）不让行
        assert runtime._backfill_pause_sec(0) == 0.0
        perf.note_request_end()
        runtime.backfill_foreground_pause_sec = 0.2
        started = time.perf_counter()
        await runtime._backfill_sleep(0.01)
        assert time.perf_counter() - started >= 0.2
    finally:
        perf.reset_foreground_activity()


def test_generation_bump_coalesced_with_trailing(file_db):
    file_db.MS_BUMP_COALESCE_SEC = 0.15
    gen0 = file_db.ms_structure_generation()
    for _ in range(20):
        file_db._ms_bump_generation("structure")
    # 首次立即 + 其余合并为一次尾随；读代际时 flush 尾随，
    # 可观察增量为 2 而非 20，且写后读立即失效（语义不变）
    assert file_db.ms_structure_generation() == gen0 + 2
    time.sleep(0.3)
    assert file_db.ms_structure_generation() == gen0 + 2, \
        "尾随已被读时 flush，窗口末尾不应再涨"
    # 无人读时尾随在窗口末尾自行落盘
    file_db._ms_bump_generation("structure")
    file_db._ms_bump_generation("structure")
    time.sleep(0.3)
    assert file_db.ms_structure_generation() == gen0 + 4
    # 域隔离：playstate bump 不动 structure
    file_db._ms_bump_generation("playstate")
    assert file_db.ms_structure_generation() == gen0 + 4
    assert file_db.ms_playstate_generation() >= 1
