"""优化清理 A 组关键回归：代际缓存/SWR/单飞/直查/批量/归一化/端点删除。"""
from __future__ import annotations

import asyncio
import threading
import time
from types import SimpleNamespace

import pytest

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.perf import normalize_perf_path, prune_slow_requests
from app.pt import models as pt_models


@pytest.fixture()
def db(tmp_path):
    database = Database(tmp_path / "test.db")
    database.init()
    return database


def test_playstate_does_not_pollute_structure_generation(db):
    from app.mediaserver import web as media_web

    before_structure = db.ms_structure_generation()
    before_list = media_web._list_generation(db)
    db._ms_bump_generation("playstate")
    assert db.ms_structure_generation() == before_structure
    assert media_web._structure_generation(db) == before_structure
    assert media_web._list_generation(db) != before_list


async def test_list_cache_swr_and_single_flight():
    from app.mediaserver import web as media_web

    media_web._list_cache.clear()
    media_web._list_cache_locks.clear()
    media_web._list_cache_refreshing.clear()
    calls = {"n": 0}

    def compute():
        calls["n"] += 1
        time.sleep(0.05)
        return {"n": calls["n"]}

    results = await asyncio.gather(*(
        media_web._cached_payload(("k", 1), compute) for _ in range(5)))
    assert calls["n"] == 1
    assert all(r[0] == {"n": 1} for r in results)
    # 过期但在 SWR 窗内：立即回旧值，后台单飞刷新
    key = ("k", 1)
    media_web._list_cache[key] = (
        time.monotonic() - media_web._LIST_CACHE_TTL - 1, {"n": 1})
    payload, hit = await media_web._cached_payload(key, compute)
    assert payload == {"n": 1} and hit is True
    deadline = time.monotonic() + 3
    while time.monotonic() < deadline:
        if media_web._list_cache_get(key) == {"n": 2}:
            break
        await asyncio.sleep(0.02)
    assert media_web._list_cache_get(key) == {"n": 2}
    assert calls["n"] == 2


def test_settings_ttl_and_decrypt_cache(db, tmp_path):
    store = SettingsStore(db, CredentialCipher(tmp_path / "data"))
    assert 30 <= SettingsStore._CACHE_TTL_SEC <= 60
    store.set_secret("demo_secret", "value-1")
    assert store.get_secret("demo_secret") == "value-1"
    assert store._decrypt_cache  # 解密结果已缓存
    store.set_secret("demo_secret", "value-2")
    assert store.get_secret("demo_secret") == "value-2"


def test_ui_status_swr_returns_stale_and_refreshes(monkeypatch):
    import app.status as status_mod

    status_mod.clear_status_cache()
    state = SimpleNamespace(db=object(), settings=None)
    request = SimpleNamespace(app=SimpleNamespace(state=state))
    key = status_mod._status_cache_key(state, 10)
    with status_mod._status_store_lock:
        status_mod._status_stale_store[key] = {"marker": "old"}
    calls = {"n": 0}

    def build(_state, _limit):
        calls["n"] += 1
        return {"marker": "new"}

    monkeypatch.setattr(status_mod, "_build_status_for_state", build)
    assert status_mod.ui_status_context(request) == {"marker": "old"}
    deadline = time.monotonic() + 3
    while time.monotonic() < deadline:
        if status_mod._status_cache_get(key) == {"marker": "new"}:
            break
        time.sleep(0.02)
    assert status_mod._status_cache_get(key) == {"marker": "new"}
    assert calls["n"] == 1
    status_mod.clear_status_cache()


def test_boxset_direct_lookup(db):
    lib_id = db.ms_create_library({"name": "电影", "lib_type": "movies"})
    boxset_id = db.ms_upsert_item({
        "library_id": lib_id, "type": "boxset", "name": "合集",
        "tmdb_id": 4242, "path": "/boxset"})
    row = db.ms_get_boxset_by_tmdb(4242)
    assert row is not None and int(row["id"]) == int(boxset_id)
    assert db.ms_get_boxset_by_tmdb(9999) is None


def test_pt_downloads_batch_map(db):
    pt_models.ensure_tables(db)
    for site_id, torrent_id in ((1, "t1"), (2, "t1"), (1, "t2")):
        pt_models.record_download(
            db, sub_id=None, site_id=site_id, torrent_id=torrent_id,
            title="x", status="pushed")
    found = pt_models.get_downloads_map(db, [(1, "t1"), (2, "t1"), (3, "t1")])
    assert set(found) == {(1, "t1"), (2, "t1")}
    assert found[(1, "t1")]["status"] == "pushed"


def test_perf_path_normalization_and_prune(db):
    assert normalize_perf_path("/media/items/123/image") == \
        "/media/items/{id}/image"
    assert normalize_perf_path(
        "/x/550e8400-e29b-41d4-a716-446655440000") == "/x/{id}"
    db.execute(
        "INSERT INTO slow_requests(path,method,status_code,duration_ms,created) "
        "VALUES('/old','GET',200,3000,'2020-01-01T00:00:00+00:00')")
    db.execute(
        "INSERT INTO slow_requests(path,method,status_code,duration_ms,created) "
        "VALUES('/new','GET',200,3000,datetime('now'))")
    assert prune_slow_requests(db, days=90) == 1
    rows = db.query_all("SELECT path FROM slow_requests")
    assert [r["path"] for r in rows] == ["/new"]


def test_readonly_connection_does_not_commit(db, monkeypatch):
    commits = {"n": 0}
    original = db._get_shared_connection

    class Conn:
        def __init__(self, inner):
            self._inner = inner

        def __getattr__(self, name):
            return getattr(self._inner, name)

        @property
        def in_transaction(self):
            return self._inner.in_transaction

        def commit(self):
            commits["n"] += 1
            return self._inner.commit()

    monkeypatch.setattr(db, "_get_shared_connection", lambda: Conn(original()))
    with db.connection() as conn:
        conn.execute("SELECT 1").fetchone()
    assert commits["n"] == 0
    with db.connection() as conn:
        conn.execute(
            "INSERT INTO settings(key,value) VALUES('a_probe','1') "
            "ON CONFLICT(key) DO UPDATE SET value='1'")
    assert commits["n"] == 1


async def test_discover_enrich_cache_and_sub_invalidation(db, monkeypatch):
    from app.mp import discover

    discover._enrich_cache.clear()
    discover._enrich_locks.clear()
    calls = {"n": 0}
    original = discover.enrich_items

    async def counting(db_, items, emby=None):
        calls["n"] += 1
        return await original(db_, items, emby=emby)

    monkeypatch.setattr(discover, "enrich_items", counting)
    cached = [{"source": "tmdb", "media_type": "movie", "title": "片",
               "tmdb_id": "100"}]
    first = await discover.enrich_cached_items(db, cached)
    second = await discover.enrich_cached_items(db, cached)
    assert first == second and calls["n"] == 1
    db.execute(
        "INSERT INTO tesee_subs(media_type,tmdb_id,title) VALUES(?,?,?)",
        ("movie", "100", "片"))
    third = await discover.enrich_cached_items(db, cached)
    assert calls["n"] == 2
    assert third[0]["subscribed"] is True


def test_image_variant_single_flight(tmp_path):
    from PIL import Image

    from app.mediaserver.runtime import MediaServerRuntime

    source = tmp_path / "poster.jpg"
    Image.new("RGB", (800, 1200), (20, 40, 60)).save(source)
    runtime = object.__new__(MediaServerRuntime)
    runtime.data_dir = tmp_path
    results = []
    threads = [threading.Thread(
        target=lambda: results.append(runtime.image_variant(source, 342)))
        for _ in range(6)]
    for thread in threads:
        thread.start()
    for thread in threads:
        thread.join()
    assert len(set(results)) == 1
    assert results[0].exists() and results[0] != source


def test_deleted_endpoints_absent_and_dynamic_kept(tmp_path):
    from app.main import create_app

    app = create_app(tmp_path / "data", start_watcher=False,
                     startup_delay=0)
    def _collect(route_list):
        found = set()
        for route in route_list:
            path = getattr(route, "path", "")
            for method in (getattr(route, "methods", None) or []):
                if path:
                    found.add((path, method))
            for attr in ("routes", "router"):
                nested = getattr(route, attr, None)
                if nested is not None:
                    found |= _collect(
                        nested.routes if hasattr(nested, "routes") else nested)
            original_router = getattr(route, "original_router", None)
            if original_router is not None:
                found |= _collect(original_router.routes)
        return found

    routes = _collect(app.routes)
    # FastAPI 新版 include_router 惰性挂载时以 OpenAPI 路径兜底
    if not any(path.startswith("/tesee/") for path, _ in routes):
        for path, operations in app.openapi().get("paths", {}).items():
            for method in operations:
                routes.add((path, method.upper()))
    deleted = [
        ("/settings/media-server/images/scan", "POST"),
        ("/settings/media-server/users", "POST"),
        ("/settings/media-server/api-keys", "POST"),
        ("/tesee/accounts/hdhaven/save", "POST"),
        ("/tesee/accounts/jying/login", "POST"),
        ("/playback/settings", "POST"),
        ("/playback/settings", "GET"),
        ("/tesee/settings", "GET"),
        ("/tesee/settings", "POST"),
        ("/mp/settings", "GET"),
        ("/mp/settings", "POST"),
        ("/tesee/accounts", "GET"),
        ("/accounts", "GET"),
        ("/settings", "POST"),
        ("/settings/password", "POST"),
        ("/playback/settings/tg-test", "POST"),
        ("/tesee/settings/tg-test", "POST"),
        ("/tesee/logs/clear", "POST"),
        ("/tesee/checkins/p115", "POST"),
        ("/tesee/checkins/re0", "POST"),
        ("/tesee/api/emby/series", "GET"),
        ("/tesee/api/tmdb/search", "POST"),
        ("/media/api/carousel", "GET"),
        ("/media/api/persons/{person_id}", "GET"),
        ("/media-server/scan-all/cancel", "POST"),
    ]
    for route in deleted:
        assert route not in routes, route
    kept = [
        ("/tesee/checkins/site/{site}", "POST"),
        ("/tesee/accounts/{service}/test", "POST"),
        ("/tesee/accounts/guangya/qr/start", "POST"),
        ("/tesee/accounts/guangya/sms/send", "POST"),
        ("/tesee/accounts/p123/password-login", "POST"),
        ("/logs/clear", "POST"),
        ("/media-server/images/scan", "POST"),
        ("/settings/pan/hdhaven/save", "POST"),
        ("/settings/playback", "POST"),
    ]
    for route in kept:
        assert route in routes, route
