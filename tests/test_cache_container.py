"""第二轮缓存/容器线回归：ETag/304、缓存头、TMDB 落库缓存、
Emby 条目短缓存、SQLite 调优、Docker/compose 配置、连接池复用。"""

from __future__ import annotations

import asyncio
from pathlib import Path

import httpx
import pytest
from starlette.applications import Starlette
from starlette.responses import HTMLResponse, JSONResponse, PlainTextResponse
from starlette.routing import Route
from starlette.testclient import TestClient

from app.db import Database
from app.emby_item_cache import (
    EmbyItemCache,
    clear_shared_item_cache,
    item_cache_key,
    normalize_fields,
)
from app.http_pool import SHARED_LIMITS, clear_shared_clients, get_shared_client
from app.main import CacheHeadersMiddleware, create_app
from app.status import _if_none_match_hit, strong_etag
from app.tmdb import (
    TMDB_CACHE_TTL_SEC,
    TMDB_NEGATIVE_CACHE_TTL_SEC,
    TMDBClient,
    TMDBSearchCache,
    clear_default_tmdb_cache,
    tmdb_cache_key,
)

PROJECT_ROOT = Path(__file__).resolve().parent.parent
PASSWORD = "test-password-123"


@pytest.fixture(autouse=True)
def _isolate_caches():
    clear_shared_item_cache()
    clear_shared_clients()
    yield
    clear_shared_item_cache()
    clear_shared_clients()
    clear_default_tmdb_cache()


def _make_app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False, startup_delay=0)


def _setup(client) -> None:
    resp = client.post(
        "/setup",
        data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
        follow_redirects=False,
    )
    assert resp.status_code == 303


# ---------------------------------------------------------------------------
# ① ETag / 304
# ---------------------------------------------------------------------------

def test_if_none_match_parsing():
    etag = strong_etag(b'{"a":1}')
    assert etag.startswith('"') and etag.endswith('"')
    assert _if_none_match_hit(etag, etag)
    assert _if_none_match_hit(f"W/{etag}", etag)
    assert _if_none_match_hit(f'"other", {etag}', etag)
    assert _if_none_match_hit("*", etag)
    assert not _if_none_match_hit('"nope"', etag)
    assert not _if_none_match_hit("", etag)


def test_api_status_etag_304(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app, raise_server_exceptions=False) as client:
        _setup(client)
        first = client.get("/api/status")
        assert first.status_code == 200
        etag = first.headers.get("etag")
        assert etag and etag.startswith('"')
        assert "private" in first.headers.get("cache-control", "")
        assert "no-cache" in first.headers.get("cache-control", "")

        second = client.get("/api/status", headers={"If-None-Match": etag})
        assert second.status_code == 304
        assert second.content == b""
        assert second.headers.get("etag") == etag
        assert "no-cache" in second.headers.get("cache-control", "")

        weak = client.get("/api/status", headers={"If-None-Match": f"W/{etag}"})
        assert weak.status_code == 304

        miss = client.get("/api/status", headers={"If-None-Match": '"stale"'})
        assert miss.status_code == 200
        assert miss.headers.get("etag") == etag  # 进程内缓存命中时 ETag 稳定


def test_api_system_status_etag_304(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app, raise_server_exceptions=False) as client:
        _setup(client)
        first = client.get("/api/system-status")
        assert first.status_code == 200
        etag = first.headers.get("etag")
        assert etag
        second = client.get("/api/system-status", headers={"If-None-Match": etag})
        assert second.status_code == 304
        assert second.content == b""
        assert second.headers.get("etag") == etag
        assert "no-cache" in second.headers.get("cache-control", "")


# ---------------------------------------------------------------------------
# ② 缓存头中间件
# ---------------------------------------------------------------------------

def test_cache_headers_middleware_unit():
    async def html_page(request):
        return HTMLResponse("<html>ok</html>")

    async def api_json(request):
        return JSONResponse({"ok": True})

    async def preset(request):
        return PlainTextResponse("x", headers={"Cache-Control": "public, max-age=31536000, immutable"})

    app = Starlette(routes=[
        Route("/page", html_page),
        Route("/api/thing", api_json),
        Route("/static-ish", preset),
    ])
    app.add_middleware(CacheHeadersMiddleware)
    with TestClient(app) as client:
        assert client.get("/page").headers.get("cache-control") == "no-cache"
        assert client.get("/api/thing").headers.get("cache-control") == "private, no-cache"
        # 已有 Cache-Control 不覆盖（静态 immutable 保持）
        assert "immutable" in client.get("/static-ish").headers.get("cache-control", "")


def test_html_no_cache_and_static_immutable(tmp_path):
    app = _make_app(tmp_path)
    with TestClient(app, raise_server_exceptions=False) as client:
        _setup(client)
        page = client.get("/")
        assert page.status_code == 200
        assert page.headers.get("cache-control") == "no-cache"
        static = client.get("/static/app.css")
        assert static.status_code == 200
        assert "immutable" in static.headers.get("cache-control", "")
        assert "31536000" in static.headers.get("cache-control", "")


# ---------------------------------------------------------------------------
# ③ TMDB 搜索落库缓存
# ---------------------------------------------------------------------------

TV_RESPONSE = {
    "results": [{
        "id": 123456, "name": "示例动画", "original_name": "Example Animation",
        "first_air_date": "2023-06-22", "genre_ids": [16],
        "origin_country": ["CN"], "popularity": 42.5,
    }]
}


def _tmdb_client(db, handler, clock):
    transport = httpx.MockTransport(handler)
    http_client = httpx.AsyncClient(transport=transport)
    cache = TMDBSearchCache(db, clock=clock)
    return TMDBClient("fake-key", client=http_client, cache=cache), http_client


async def test_tmdb_cache_hit_zero_requests(tmp_path):
    db = Database(tmp_path / "tmdb.db")
    calls = {"n": 0}

    def handler(request):
        calls["n"] += 1
        return httpx.Response(200, json=TV_RESPONSE)

    now = [1_000_000.0]
    tmdb, http_client = _tmdb_client(db, handler, clock=lambda: now[0])
    first = await tmdb.search_tv("示例动画", 2023)
    assert calls["n"] == 1
    assert first[0].id == 123456

    second = await tmdb.search_tv("示例动画", 2023)
    assert calls["n"] == 1  # 命中缓存零请求
    assert second[0].title == "示例动画" and second[0].genre_ids == [16]

    # 规范化：空格/标点/大小写差异共享同一键
    third = await tmdb.search_tv("示 例 动 画！", 2023)
    assert calls["n"] == 1
    assert third[0].id == 123456

    # 年份不同 -> 不同键 -> 新请求
    await tmdb.search_tv("示例动画", 2024)
    assert calls["n"] == 2

    # 媒体类型不同 -> 不同键
    await tmdb.search_movie("示例动画", 2023)
    assert calls["n"] == 3

    # TTL 7 天过期后重查
    now[0] += TMDB_CACHE_TTL_SEC + 1
    await tmdb.search_tv("示例动画", 2023)
    assert calls["n"] == 4
    await http_client.aclose()
    db.close()


async def test_tmdb_negative_cache_and_failure_not_cached(tmp_path):
    db = Database(tmp_path / "tmdb2.db")
    calls = {"n": 0}
    mode = {"kind": "empty"}

    def handler(request):
        calls["n"] += 1
        if mode["kind"] == "empty":
            return httpx.Response(200, json={"results": []})
        return httpx.Response(500, json={})

    now = [2_000_000.0]
    tmdb, http_client = _tmdb_client(db, handler, clock=lambda: now[0])

    assert await tmdb.search_tv("不存在的剧") == []
    assert calls["n"] == 1
    # 负缓存窗口内零请求
    assert await tmdb.search_tv("不存在的剧") == []
    assert calls["n"] == 1
    # 负缓存 TTL（1 小时）过期后重查
    now[0] += TMDB_NEGATIVE_CACHE_TTL_SEC + 1
    assert await tmdb.search_tv("不存在的剧") == []
    assert calls["n"] == 2

    # HTTP 失败不缓存：每次都发请求
    mode["kind"] = "fail"
    assert await tmdb.search_tv("故障剧") == []
    assert await tmdb.search_tv("故障剧") == []
    assert calls["n"] == 4
    await http_client.aclose()
    db.close()


def test_tmdb_cache_key_normalization():
    assert tmdb_cache_key("tv", "Example Animation!", 2023) == "tv|exampleanimation|2023".replace(" ", "")
    assert tmdb_cache_key("tv", "示 例 动 画", None) == tmdb_cache_key("tv", "示例动画", None)
    assert tmdb_cache_key("movie", "示例动画", 2023) != tmdb_cache_key("tv", "示例动画", 2023)


def test_tmdb_cache_table_migration_idempotent(tmp_path):
    path = tmp_path / "mig.db"
    db = Database(path)
    db.init()  # 重复 init 不报错
    db.init()
    row = db.query_one(
        "SELECT name FROM sqlite_master WHERE type='table' AND name='tmdb_search_cache'")
    assert row is not None
    idx = db.query_one(
        "SELECT name FROM sqlite_master WHERE type='index' AND name='idx_tmdb_search_cache_expires'")
    assert idx is not None
    db.close()


# ---------------------------------------------------------------------------
# ④ Emby 条目短缓存
# ---------------------------------------------------------------------------

async def test_emby_item_cache_ttl_and_concurrent_merge():
    now = [100.0]
    cache = EmbyItemCache(ttl=60.0, clock=lambda: now[0])
    calls = {"n": 0}

    async def fetch():
        calls["n"] += 1
        await asyncio.sleep(0.05)
        return {"Id": "42", "Path": "/x.strm"}

    key = item_cache_key("http://emby:8096", "42", "Path,MediaSources")
    results = await asyncio.gather(*(cache.get_or_fetch(key, fetch) for _ in range(5)))
    assert calls["n"] == 1  # 并发合并只发一次
    assert all(r["Id"] == "42" for r in results)

    # TTL 内命中
    await cache.get_or_fetch(key, fetch)
    assert calls["n"] == 1
    # TTL 过期重查
    now[0] += 61
    await cache.get_or_fetch(key, fetch)
    assert calls["n"] == 2

    # fields 不同 -> 不同键
    other_key = item_cache_key("http://emby:8096", "42", "ProviderIds,Path")
    await cache.get_or_fetch(other_key, fetch)
    assert calls["n"] == 3
    # fields 规范化：顺序/空格差异同键
    assert normalize_fields("Path, MediaSources") == normalize_fields("MediaSources,Path")


async def test_emby_item_cache_failure_not_cached():
    cache = EmbyItemCache(ttl=60.0)
    calls = {"n": 0}

    async def fetch():
        calls["n"] += 1
        raise RuntimeError("emby down")

    key = item_cache_key("http://emby:8096", "7", "Path")
    with pytest.raises(RuntimeError):
        await cache.get_or_fetch(key, fetch)
    with pytest.raises(RuntimeError):
        await cache.get_or_fetch(key, fetch)
    assert calls["n"] == 2  # 失败不缓存


async def test_redia_emby_get_item_cached():
    from app.redia.emby import EmbyClient as RediaEmbyClient

    calls = {"n": 0}

    def handler(request):
        calls["n"] += 1
        return httpx.Response(200, json={"Items": [{
            "Id": "42", "Name": "电影甲", "Path": "/media/a.strm",
            "MediaSources": [{"Id": "ms1", "Path": "/media/a.strm"}],
        }]})

    client = RediaEmbyClient(
        "http://emby-cache-test:8096", "k",
        transport=httpx.MockTransport(handler))
    first = await client.get_item("42")
    second = await client.get_item("42")
    assert calls["n"] == 1
    assert first["Name"] == "电影甲" and second["Id"] == "42"
    # 返回深拷贝：改动不污染缓存
    first["Name"] = "改过"
    third = await client.get_item("42")
    assert third["Name"] == "电影甲"


async def test_mp_emby_get_item_and_tmdb_index_cached():
    from app.mp.emby import EmbyClient as MpEmbyClient

    calls = {"item": 0, "list": 0}

    def handler(request):
        path = request.url.path
        if path == "/emby/Items/42":
            calls["item"] += 1
            return httpx.Response(200, json={
                "Id": "42", "Name": "电影甲", "Type": "Movie",
                "ProviderIds": {"Tmdb": "630586"}, "Path": "/m/a.mkv",
                "MediaSources": [], "ProductionYear": 2021,
            })
        if path == "/emby/Items":
            calls["list"] += 1
            return httpx.Response(200, json={
                "Items": [{
                    "Id": "42", "Name": "电影甲", "Type": "Movie",
                    "ProviderIds": {"Tmdb": "630586"}, "Path": "/m/a.mkv",
                    "ProductionYear": 2021,
                }],
                "TotalRecordCount": 1,
            })
        return httpx.Response(404, json={})

    http_client = httpx.AsyncClient(transport=httpx.MockTransport(handler))
    emby = MpEmbyClient("http://emby-cache-test:8096", "k", client=http_client)

    item1 = await emby.get_item("42")
    item2 = await emby.get_item("42")
    assert calls["item"] == 1
    assert item1["Id"] == item2["Id"] == "42"

    index1 = await emby.tmdb_index()
    index2 = await emby.tmdb_index()
    assert calls["list"] == 1  # 标注索引 60 秒内只扫一次库
    assert index1[("movie", "630586")]["Id"] == "42"
    assert index2[("movie", "630586")]["Id"] == "42"
    await http_client.aclose()


# ---------------------------------------------------------------------------
# ⑤ SQLite 调优与连接复用
# ---------------------------------------------------------------------------

def test_sqlite_pragmas_and_connection_reuse(tmp_path):
    db = Database(tmp_path / "pragma.db")
    with db.connection() as conn:
        def pragma(name):
            return conn.execute(f"PRAGMA {name}").fetchone()[0]

        assert pragma("journal_mode") == "wal"
        assert pragma("synchronous") == 1  # NORMAL
        assert pragma("busy_timeout") == 5000
        assert pragma("cache_size") == -8000
        assert pragma("foreign_keys") == 1
        assert pragma("temp_store") == 2  # MEMORY
    with db.connection() as first:
        pass
    with db.connection() as second:
        assert second is first  # 共享长连接复用
    db.close()


def test_history_status_id_index_exists(tmp_path):
    db = Database(tmp_path / "idx.db")
    row = db.query_one(
        "SELECT name FROM sqlite_master WHERE type='index' AND name='idx_history_status_id'")
    assert row is not None
    plan = db.query_all(
        "EXPLAIN QUERY PLAN SELECT * FROM history WHERE status='failed' "
        "ORDER BY id DESC LIMIT 20")
    text = " ".join(str(r.get("detail") or "") for r in plan)
    assert "idx_history_status_id" in text
    assert "TEMP B-TREE" not in text
    db.close()


# ---------------------------------------------------------------------------
# ⑥ 榜单缓存复核（成功 30min / 失败短重试保留旧数据）
# ---------------------------------------------------------------------------

def test_discover_cache_ttl_and_failure_keeps_old_items(tmp_path):
    from app.mp import models
    from app.mp.discover import DISCOVER_CACHE_TTL_SEC, DISCOVER_ERROR_RETRY_SEC

    assert DISCOVER_CACHE_TTL_SEC == 30 * 60
    assert DISCOVER_ERROR_RETRY_SEC == 60

    db = Database(tmp_path / "discover.db")
    models.save_discover_cache(
        db, source="tmdb", media_type="movie", board="trending_week",
        items=[{"title": "旧榜单片"}], status="ok",
        fetched_at="2026-12-08T00:00:00+00:00",
        expires_at="2026-12-08T00:30:00+00:00")
    models.save_discover_cache(
        db, source="tmdb", media_type="movie", board="trending_week",
        status="error", error="网络失败",
        attempted_at="2026-12-08T01:00:00+00:00",
        expires_at="2026-12-08T01:01:00+00:00")
    row = models.get_discover_cache(db, "tmdb", "movie", "trending_week")
    assert row["status"] == "error"
    assert row["items"] == [{"title": "旧榜单片"}]  # 失败保留旧数据
    assert row["fetched_at"] == "2026-12-08T00:00:00+00:00"
    db.close()


# ---------------------------------------------------------------------------
# ⑦ 连接池复用
# ---------------------------------------------------------------------------

async def test_shared_http_client_reuse_and_keepalive():
    # trust_env=False：隔离宿主代理环境变量对客户端构造的影响
    first = get_shared_client("test-pool", timeout=5.0, trust_env=False)
    second = get_shared_client("test-pool", timeout=9.0, trust_env=False)
    assert first is second  # 同 loop 同名复用
    other = get_shared_client("test-pool-other", timeout=5.0, trust_env=False)
    assert other is not first
    # keep-alive 开启且上限保守
    assert SHARED_LIMITS.max_keepalive_connections == 5
    assert SHARED_LIMITS.max_connections == 10
    assert SHARED_LIMITS.keepalive_expiry == 30.0


# ---------------------------------------------------------------------------
# ⑧ Docker / compose 配置
# ---------------------------------------------------------------------------

def test_dockerfile_multistage_and_slimming():
    text = (PROJECT_ROOT / "Dockerfile").read_text(encoding="utf-8")
    assert text.count("FROM python:3.12-alpine") == 2  # 多阶段
    assert "AS builder" in text
    assert "--no-cache-dir" in text
    assert "compileall" in text
    assert "pytest" in text  # builder 过滤测试依赖
    assert "--start-period=120s" in text
    assert "--interval=60s" in text
    assert "--timeout=20s" in text
    assert "socket.socket" in text  # 轻量探活，避免低 CPU 下解释器导入超时
    assert "PYTHONDONTWRITEBYTECODE=1" in text


def test_dockerignore_excludes_tests_data_caches():
    text = (PROJECT_ROOT / ".dockerignore").read_text(encoding="utf-8")
    for entry in ("tests/", "data/", "__pycache__", "*.py[cod]", ".pytest_cache/"):
        assert entry in text, entry


def test_compose_healthcheck_logging_tmpfs():
    text = (PROJECT_ROOT / "docker-compose.yml").read_text(encoding="utf-8")
    assert "healthcheck:" in text
    assert "start_period: 120s" in text
    assert "interval: 60s" in text
    assert "timeout: 20s" in text
    assert "socket.socket" in text  # 轻量探活，避免低 CPU 下解释器导入超时
    assert "retries: 3" in text
    assert "json-file" in text
    assert 'max-size: "10m"' in text
    assert 'max-file: "3"' in text
    assert "tmpfs:" in text
    assert "- /tmp" in text
