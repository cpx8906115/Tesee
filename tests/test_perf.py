"""性能优化回归：argon2 降档与异步化、状态接口缓存、静态长缓存/gzip、延迟启动。"""

from __future__ import annotations

import asyncio
import time

import httpx
import pytest
from starlette.testclient import TestClient

from app.main import create_app, hash_password, password_needs_rehash, verify_password

PASSWORD = "password123"


def _make_app(tmp_path, **kwargs):
    kwargs.setdefault("start_watcher", False)
    kwargs.setdefault("startup_delay", 0)
    return create_app(tmp_path / "data", **kwargs)


def _setup(client) -> None:
    resp = client.post(
        "/setup",
        data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
        follow_redirects=False,
    )
    assert resp.status_code == 303


# ---------------------------------------------------------------------------
# ① 登录不阻塞事件循环
# ---------------------------------------------------------------------------

async def test_login_does_not_block_healthz(tmp_path, monkeypatch):
    app = _make_app(tmp_path)
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://t") as client:
        resp = await client.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303

        def slow_verify(password, stored):
            time.sleep(0.5)
            return True

        monkeypatch.setattr("app.main.verify_password", slow_verify)
        login_task = asyncio.create_task(client.post(
            "/login",
            data={"username": "admin", "password": PASSWORD, "next": "/"},
            follow_redirects=False,
        ))
        await asyncio.sleep(0.05)  # 登录验证已在线程池中进行
        started = time.perf_counter()
        health = await client.get("/healthz")
        elapsed = time.perf_counter() - started
        assert health.status_code == 200
        assert elapsed < 0.3, f"登录期间 /healthz 被阻塞 {elapsed:.2f}s"
        login_resp = await login_task
        assert login_resp.status_code == 303


# ---------------------------------------------------------------------------
# ② argon2 新参数 + 旧哈希兼容 + 登录 rehash
# ---------------------------------------------------------------------------

def test_argon2_new_params_and_legacy_compat():
    argon2 = pytest.importorskip("argon2")
    new_hash = hash_password(PASSWORD)
    assert new_hash.startswith("$argon2id$")
    assert "m=19456,t=2,p=1" in new_hash
    assert verify_password(PASSWORD, new_hash)
    assert not verify_password("wrong-password", new_hash)
    assert password_needs_rehash(new_hash) is False

    legacy_hash = argon2.PasswordHasher().hash(PASSWORD)  # 默认参数 m=64MiB,t=3
    assert verify_password(PASSWORD, legacy_hash), "旧默认参数哈希须可验证"
    assert not verify_password("wrong-password", legacy_hash)
    assert password_needs_rehash(legacy_hash) is True


def test_login_rehashes_legacy_hash(tmp_path):
    argon2 = pytest.importorskip("argon2")
    app = _make_app(tmp_path)
    with TestClient(app, raise_server_exceptions=False) as client:
        _setup(client)
        legacy_hash = argon2.PasswordHasher().hash(PASSWORD)
        app.state.settings.set("web_password_hash", legacy_hash)
        resp = client.post(
            "/login",
            data={"username": "admin", "password": PASSWORD, "next": "/"},
            follow_redirects=False,
        )
        assert resp.status_code == 303
        stored = app.state.settings.get("web_password_hash")
        assert "m=19456,t=2,p=1" in stored, "登录成功后应迁移到新档参数"
        assert verify_password(PASSWORD, stored)


# ---------------------------------------------------------------------------
# ③ 状态接口缓存命中与过期
# ---------------------------------------------------------------------------

def test_status_cache_hit_and_expiry(tmp_path, monkeypatch):
    import app.status as status_mod

    fake_now = [1000.0]
    status_mod.clear_status_cache()
    status_mod.set_status_clock(lambda: fake_now[0])
    calls = {"n": 0}
    original = status_mod.build_status

    def counting(*args, **kwargs):
        calls["n"] += 1
        return original(*args, **kwargs)

    monkeypatch.setattr(status_mod, "build_status", counting)
    try:
        app = _make_app(tmp_path)
        with TestClient(app, raise_server_exceptions=False) as client:
            _setup(client)
            assert client.get("/api/status").status_code == 200
            first = calls["n"]
            assert first >= 1
            assert client.get("/api/status").status_code == 200
            assert calls["n"] == first, "TTL 内第二次调用应命中缓存不重算"
            fake_now[0] += status_mod.STATUS_CACHE_TTL + 1
            assert client.get("/api/status").status_code == 200
            assert calls["n"] == first + 1, "TTL 过期后应重算一次"
    finally:
        status_mod.set_status_clock(None)
        status_mod.clear_status_cache()


async def test_status_cache_concurrent_requests_share_one_compute(tmp_path, monkeypatch):
    import app.status as status_mod

    status_mod.clear_status_cache()
    calls = {"n": 0}
    original = status_mod.build_status

    def slow_counting(*args, **kwargs):
        calls["n"] += 1
        time.sleep(0.2)
        return original(*args, **kwargs)

    monkeypatch.setattr(status_mod, "build_status", slow_counting)
    app = _make_app(tmp_path)
    transport = httpx.ASGITransport(app=app)
    async with httpx.AsyncClient(transport=transport, base_url="http://t") as client:
        resp = await client.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303
        status_mod.clear_status_cache()
        calls["n"] = 0
        results = await asyncio.gather(
            *(client.get("/api/status") for _ in range(5)))
        assert all(r.status_code == 200 for r in results)
        assert calls["n"] == 1, f"并发未命中应只重算一次，实际 {calls['n']} 次"
    status_mod.clear_status_cache()


def test_system_status_cache_hit_and_expiry(tmp_path, monkeypatch):
    import app.system_status as ss

    fake_now = [2000.0]
    (ss._system_store.clear(), ss._system_stale_store.clear(), ss._docker_store.clear(), ss._stats_store.clear())
    ss.set_system_status_clock(lambda: fake_now[0])
    calls = {"n": 0}

    async def counting_build(*args, **kwargs):
        calls["n"] += 1
        return {"ok": True, "level": "ok", "host": {}, "storage": {},
                "containers": {}, "extraction": {}, "tunnel": {}, "app": {}}

    monkeypatch.setattr(ss, "build_system_status", counting_build)
    try:
        app = _make_app(tmp_path)
        with TestClient(app, raise_server_exceptions=False) as client:
            _setup(client)
            assert client.get("/api/system-status").status_code == 200
            assert calls["n"] == 1
            assert client.get("/api/system-status").status_code == 200
            assert calls["n"] == 1, "15 秒内第二次调用应命中缓存"
            fake_now[0] += ss.SYSTEM_STATUS_CACHE_TTL + 1
            assert client.get("/api/system-status").status_code == 200
            assert calls["n"] == 2, "TTL 过期后应重算"
    finally:
        ss.set_system_status_clock(None)
        (ss._system_store.clear(), ss._system_stale_store.clear(), ss._docker_store.clear(), ss._stats_store.clear())


async def test_docker_inspect_cache():
    import app.system_status as ss

    fake_now = [3000.0]
    (ss._system_store.clear(), ss._system_stale_store.clear(), ss._docker_store.clear(), ss._stats_store.clear())
    ss.set_system_status_clock(lambda: fake_now[0])
    hits = {"list": 0, "inspect": 0}

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/containers/json":
            hits["list"] += 1
            return httpx.Response(200, json=[
                {"Id": "abc", "Names": ["/Tesee"], "State": "running"}])
        hits["inspect"] += 1
        return httpx.Response(200, json={
            "Name": "/Tesee", "State": {"Status": "running"},
            "HostConfig": {"NanoCpus": 30_000_000}})

    client = httpx.AsyncClient(
        transport=httpx.MockTransport(handler), base_url="http://docker")
    try:
        first = await ss.fetch_containers_status(client=client, cores=6)
        assert first["available"] is True
        assert hits == {"list": 1, "inspect": 1}
        second = await ss.fetch_containers_status(client=client, cores=6)
        assert second["available"] is True
        assert hits == {"list": 1, "inspect": 1}, "30 秒内 inspect 应命中缓存"
        fake_now[0] += ss.DOCKER_CACHE_TTL + 1
        await ss.fetch_containers_status(client=client, cores=6)
        assert hits == {"list": 2, "inspect": 2}, "TTL 过期后应重新 inspect"
    finally:
        await client.aclose()
        ss.set_system_status_clock(None)
        (ss._system_store.clear(), ss._system_stale_store.clear(), ss._docker_store.clear(), ss._stats_store.clear())


# ---------------------------------------------------------------------------
# ④ 静态资源长缓存 + gzip
# ---------------------------------------------------------------------------

def test_static_immutable_cache_and_gzip(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app, raise_server_exceptions=False) as client:
        resp = client.get("/static/app.css?v=20261214-3",
                          headers={"Accept-Encoding": "gzip"})
        assert resp.status_code == 200
        cache_control = resp.headers.get("cache-control", "")
        assert "max-age=31536000" in cache_control
        assert "immutable" in cache_control
        assert resp.headers.get("content-encoding") == "gzip"
        assert len(resp.content) > 500  # 解压后为完整 CSS

        page = client.get("/setup", headers={"Accept-Encoding": "gzip"})
        assert page.status_code == 200
        assert page.headers.get("content-encoding") == "gzip", "登录/设置页应 gzip"


# ---------------------------------------------------------------------------
# 启动延迟：Web 先就绪，后台调度随后启动
# ---------------------------------------------------------------------------

def test_startup_delay_defers_background(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False, startup_delay=3.0)
    with TestClient(app, raise_server_exceptions=False) as client:
        assert client.get("/healthz").status_code == 200
        assert app.state.background_started is False
        time.sleep(3.6)
        assert app.state.background_started is True
