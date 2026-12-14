"""第四轮 B 测试：重启首击预热（快照种子/指纹/有界等待/封面代际/回填延迟）。

含重启首击修复：搜索索引预建移出关键预热路径（后台构建、
只读连接分片让步、冷计算单飞），首击不被索引构建拖住。
"""
from __future__ import annotations

import asyncio
import threading
import time
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from app import main as main_mod
from app.db import Database
from app.main import create_app


def _seed_movie(db: Database, lib_id: int, name: str, tmdb: int) -> int:
    return db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "name": name,
        "tmdb_id": tmdb, "path": f"/media/{name}.strm",
        "poster_path": f"posters/{tmdb}.jpg",
    })


@pytest.fixture()
def db(tmp_path: Path) -> Database:
    database = Database(str(tmp_path / "t.db"))
    database.init()
    return database


def _fake_app(tmp_path: Path, db: Database):
    from app.config import SettingsStore
    from app.crypto import CredentialCipher

    settings = SettingsStore(db, CredentialCipher(str(tmp_path)))
    state = SimpleNamespace(
        db=db, settings=settings, data_dir=tmp_path, mediaserver=None,
        tesee=None, playback=None, watcher_enabled=False,
        proxies_enabled=False, background_started=False,
        _warm_system_seeded=False, _warm_snapshot_saved=None)
    return SimpleNamespace(state=state)


def test_cache_key_encode_roundtrip():
    key = ("items", ("grouped", " WHERE x=?", (1, "a", None, True),
                     "SortName", None, False, None))
    assert main_mod._decode_cache_key(main_mod._encode_cache_key(key)) == key
    assert main_mod._decode_cache_key(
        main_mod._encode_cache_key(("items", "recent_aggregated"))) == \
        ("items", "recent_aggregated")


def test_fingerprint_changes_on_item_and_playstate_write(db: Database):
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies", "path": "/media/电影"})
    item_id = _seed_movie(db, lib, "甲", 401)
    fp1 = main_mod._warm_fingerprint(db)
    assert fp1 is not None
    _seed_movie(db, lib, "乙", 402)
    fp2 = main_mod._warm_fingerprint(db)
    assert fp2 != fp1
    user_id = db.ms_create_user({"name": "davide"})
    db.ms_upsert_playstate(user_id, item_id, position_ticks=12345)
    fp3 = main_mod._warm_fingerprint(db)
    assert fp3 != fp2


def test_snapshot_seed_fresh_roundtrip(tmp_path: Path, db: Database):
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies", "path": "/media/电影"})
    _seed_movie(db, lib, "海报甲", 501)
    _seed_movie(db, lib, "海报乙", 502)
    app = _fake_app(tmp_path, db)
    timings = main_mod._warm_media_sync(app)
    assert timings["snapshot"] == "miss"
    assert main_mod._save_warm_snapshot(app) is True
    assert main_mod._warm_snapshot_path(tmp_path).is_file()

    # 模拟重启：同库文件新 Database（进程内缓存全空）
    db2 = Database(str(tmp_path / "t.db"))
    app2 = _fake_app(tmp_path, db2)
    report = main_mod._seed_from_snapshot(app2)
    assert report["snapshot"] == "hit"
    assert report["db_seeded"] > 0
    assert report["poster_seeded"] is True
    # 海报墙种子直接命中代际缓存
    wall = db2._poster_wall_cache[1]
    assert {i["title"] for i in wall} == {"海报甲", "海报乙"}
    # 最近聚合种子可用
    rows, total, _vm = db2.ms_recent_aggregated(start=0, limit=24)
    assert total == 2
    rows, total, _vm = db2.ms_query_items_grouped(
        library_id=lib, recursive=False, types=["movie", "series"],
        sort="SortName", start=0, limit=60)
    assert total == 2


def test_snapshot_seed_stale_falls_back_to_swr(tmp_path: Path, db: Database):
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies", "path": "/media/电影"})
    _seed_movie(db, lib, "旧甲", 601)
    app = _fake_app(tmp_path, db)
    main_mod._warm_media_sync(app)
    assert main_mod._save_warm_snapshot(app) is True

    # 快照落盘后数据变化（模拟关机期间入库/崩溃未及补存）
    db2 = Database(str(tmp_path / "t.db"))
    _seed_movie(db2, lib, "新乙", 602)
    app2 = _fake_app(tmp_path, db2)
    report = main_mod._seed_from_snapshot(app2)
    assert report["snapshot"] == "stale"
    assert report["poster_seeded"] is False  # 海报墙不种旧值
    assert report["db_seeded"] > 0  # SWR 条目仍回填
    # SWR：首击可先行旧值，后台重建后应看到新条目
    deadline = time.time() + 5
    total = 0
    while time.time() < deadline:
        _rows, total, _vm = db2.ms_query_items_grouped(
            library_id=lib, recursive=False, types=["movie", "series"],
            sort="SortName", start=0, limit=60)
        if total == 2:
            break
        time.sleep(0.05)
    assert total == 2


def test_warm_status_primes_without_filling_cache(
        tmp_path: Path, db: Database):
    from app import status as status_mod

    app = _fake_app(tmp_path, db)
    status_mod.clear_status_cache()
    assert status_mod.warm_status_cache(app.state) is True
    # 只预跑热身、不填缓存：启动后 10 秒内的状态变化须立即可见
    for started in (False, True):
        assert status_mod._status_cache_get((db, 10, started)) is None
    # 预跑后现算正常
    payload = status_mod._build_status_for_state(app.state, 10)
    assert payload["ok"] is True


def test_web_warm_and_list_cache_snapshot_roundtrip(db: Database):
    from app.mediaserver import web as media_web

    lib = db.ms_create_library({"name": "电影", "lib_type": "movies", "path": "/media/电影"})
    _seed_movie(db, lib, "网页甲", 701)
    timings = media_web.warm_list_cache(db, None)
    assert "web_home_ms" in timings and "web_libraries_ms" in timings
    generation = media_web._list_generation(db)
    home = media_web._list_cache_get(("home", None, generation))
    assert home is not None and home["recent_total"] == 1

    entries = media_web.export_list_cache()
    assert entries
    media_web._list_cache.clear()
    imported = media_web.import_list_cache(entries, generation)
    assert imported == len(entries)
    home2 = media_web._list_cache_get(("home", None, generation))
    assert home2 is not None and home2["recent_total"] == 1
    lib_payload = media_web._list_cache_get(
        ("library", lib, 0, 60, "SortName", "", "", "", None, generation))
    assert lib_payload is not None and lib_payload["total"] == 1


def test_cover_stale_ignores_generation_mismatch_after_restart(
        tmp_path: Path):
    from app.mediaserver.runtime import MediaServerRuntime

    runtime = MediaServerRuntime.__new__(MediaServerRuntime)
    cover = tmp_path / "1.webp"
    cover.write_bytes(b"x")
    cover.with_suffix(".gen").write_text("137", encoding="utf-8")

    class _Db:
        def __init__(self, generation: int) -> None:
            self._generation = generation

        def ms_items_generation(self) -> int:
            return self._generation

    # 重启后代际归零：与落盘旧值不一致不算过期（避免全库重生成）
    runtime.db = _Db(0)
    assert runtime._library_cover_stale(1, cover) is False
    # 本进程已有写入后恢复代际比对
    runtime.db = _Db(5)
    assert runtime._library_cover_stale(1, cover) is True
    runtime.db = _Db(137)
    assert runtime._library_cover_stale(1, cover) is False
    # 超 24h 仍过期
    import os

    old = time.time() - 25 * 3600
    os.utime(cover, (old, old))
    runtime.db = _Db(0)
    assert runtime._library_cover_stale(1, cover) is True


def test_backfill_start_delayed_until_window_passes():
    from app.mediaserver.runtime import MediaServerRuntime

    runtime = MediaServerRuntime.__new__(MediaServerRuntime)
    calls: list[str] = []
    runtime.start_people_backfill = lambda: calls.append("people") or True
    runtime.start_media_probe_backfill = \
        lambda: calls.append("probe") or True
    runtime.listening = True
    runtime._backfill_start_task = None
    runtime.backfill_start_delay_sec = 0.05

    async def _run() -> None:
        runtime._schedule_backfills()
        assert calls == []  # 首屏窗口内不启动回填
        await asyncio.sleep(0.15)
        assert calls == ["people", "probe"]

    asyncio.run(_run())

    # delay=0 立即启动（旧行为）
    calls.clear()
    runtime.backfill_start_delay_sec = 0
    runtime._schedule_backfills()
    assert calls == ["people", "probe"]


def test_await_warm_bounded_and_instant_when_done():
    async def _run() -> None:
        event = asyncio.Event()
        state = SimpleNamespace(warm_done_event=event)
        request = SimpleNamespace(app=SimpleNamespace(state=state))
        started = time.monotonic()
        await main_mod._await_warm(request)
        elapsed = time.monotonic() - started
        assert 0.25 <= elapsed < 0.6  # 有界等待约 300ms 后放行
        event.set()
        started = time.monotonic()
        await main_mod._await_warm(request)
        assert time.monotonic() - started < 0.05
        # 无事件（未进 lifespan）立即返回
        request2 = SimpleNamespace(
            app=SimpleNamespace(state=SimpleNamespace()))
        await main_mod._await_warm(request2)

    asyncio.run(_run())


def test_lifespan_warm_completes_and_snapshot_saved_on_shutdown(
        tmp_path: Path):
    data_dir = tmp_path / "data"
    app = create_app(data_dir, start_watcher=False, startup_delay=0)
    with TestClient(app) as client:
        # 监听就绪前关键预热已完成（有界等待在 lifespan 内）
        assert app.state.warm_done_event.is_set()
        assert app.state.warm_timings.get("critical_ms") is not None
        resp = client.get("/healthz")
        assert resp.status_code == 200
    # 关机补存：快照文件存在且可读
    snapshot = main_mod._load_warm_snapshot(data_dir)
    assert snapshot is not None
    assert snapshot["version"] == main_mod.WARM_SNAPSHOT_VERSION

    # 第二次启动命中快照种子
    app2 = create_app(data_dir, start_watcher=False, startup_delay=0)
    with TestClient(app2):
        assert app2.state.warm_done_event.is_set()
        assert app2.state.warm_timings.get("snapshot") == "hit"


def test_critical_warm_excludes_search_index(tmp_path: Path, db: Database):
    """关键预热不建搜索索引；后台预建才建，建后搜索可用。"""
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies", "path": "/media/电影"})
    _seed_movie(db, lib, "索引甲", 801)
    _seed_movie(db, lib, "索引乙", 802)
    app = _fake_app(tmp_path, db)
    timings = main_mod._warm_media_sync(app)
    assert "search_index_ms" not in timings
    assert db.ms_search_index_ready() is False

    timings = main_mod._warm_search_index_sync(app)
    assert "search_index_ms" in timings
    assert db.ms_search_index_ready() is True
    matches = db._ms_search_matches("索引甲")
    assert [m[1][0] for m in matches]


def test_cold_compute_single_flight(db: Database):
    """同键并发冷算只跑一份：预热构建与首搜撞车不重复全量构建。"""
    calls: list[int] = []
    barrier = threading.Barrier(3)

    def _compute() -> str:
        calls.append(1)
        time.sleep(0.3)
        return "built"

    results: list[str] = []

    def _worker() -> None:
        barrier.wait(timeout=5)
        results.append(db._ms_count_cached("probe_key", _compute))

    threads = [threading.Thread(target=_worker) for _ in range(3)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(timeout=10)
    assert results == ["built"] * 3
    assert len(calls) == 1

    # 搜索索引冷构建同样单飞
    build_calls: list[int] = []

    def _slow_shards_build() -> dict:
        build_calls.append(1)
        time.sleep(0.3)
        return {"entries": [], "shards": {}, "stamp": (0.0, 0)}

    db._ms_search_shards_build = _slow_shards_build  # type: ignore[method-assign]
    results.clear()
    barrier2 = threading.Barrier(3)

    def _search_worker() -> None:
        barrier2.wait(timeout=5)
        results.append(db._ms_search_index())

    threads = [threading.Thread(target=_search_worker) for _ in range(3)]
    for t in threads:
        t.start()
    for t in threads:
        t.join(timeout=10)
    assert results == [[], [], []]
    assert len(build_calls) == 1


def test_read_connection_does_not_block_shared_lock(db: Database):
    """只读连接长持有期间，共享连接读写不排队（预热长取数不堵首击）。"""
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies", "path": "/media/电影"})
    _seed_movie(db, lib, "只读甲", 901)
    holding = threading.Event()
    release = threading.Event()

    def _hold_ro() -> None:
        with db.read_connection() as conn:
            conn.execute("SELECT COUNT(*) FROM ms_items").fetchone()
            holding.set()
            release.wait(timeout=10)

    thread = threading.Thread(target=_hold_ro)
    thread.start()
    assert holding.wait(timeout=5)
    try:
        started = time.monotonic()
        row = db.query_one("SELECT name FROM ms_items WHERE library_id=?", (lib,))
        assert row is not None and row["name"] == "只读甲"
        _seed_movie(db, lib, "只读乙", 902)  # 写操作同样不被 RO 长读堵住
        assert time.monotonic() - started < 0.3
    finally:
        release.set()
        thread.join(timeout=10)


def test_index_and_grouped_builds_use_read_connection(db: Database):
    """索引构建与分组冷建走只读连接取数（结构断言，不依赖计时）。"""
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies", "path": "/media/电影"})
    _seed_movie(db, lib, "结构甲", 1001)

    ro_calls: list[int] = []
    real_ro = db.read_connection

    def _counting_ro():
        ro_calls.append(1)
        return real_ro()

    db.read_connection = _counting_ro  # type: ignore[method-assign]
    try:
        assert db._ms_search_index()
        assert ro_calls, "索引构建应走只读连接"
        ro_calls.clear()
        rows, total, _vm = db.ms_query_items_grouped(
            library_id=lib, recursive=False, types=["movie", "series"],
            sort="SortName", start=0, limit=60)
        assert total == 1 and rows
        assert ro_calls, "分组冷建应走只读连接"
    finally:
        db.read_connection = real_ro  # type: ignore[method-assign]


def test_first_hit_not_blocked_by_background_index_build(
        tmp_path: Path, monkeypatch: pytest.MonkeyPatch):
    """索引后台构建被卡住时，关键预热仍完成、首击仍快速返回。"""
    started = threading.Event()
    release = threading.Event()

    def _blocking_shards_build(self: Database) -> dict:
        started.set()
        release.wait(timeout=30)
        return {"entries": [], "shards": {}, "stamp": (0.0, 0)}

    monkeypatch.setattr(
        Database, "_ms_search_shards_build", _blocking_shards_build)
    data_dir = tmp_path / "data"
    app = create_app(data_dir, start_watcher=False, startup_delay=0)
    try:
        with TestClient(app) as client:
            # 关键预热完成不依赖索引构建（构建仍被卡住）
            assert app.state.warm_done_event.is_set()
            assert started.wait(timeout=5), "后台索引构建应已启动"
            assert "search_index_ms" not in app.state.warm_timings
            t0 = time.monotonic()
            resp = client.get("/healthz")
            assert resp.status_code == 200
            assert time.monotonic() - t0 < 0.5
            t0 = time.monotonic()
            resp = client.get("/", follow_redirects=False)
            assert resp.status_code in (200, 302, 303)
            assert time.monotonic() - t0 < 0.5
            # 放行构建：后台完成并记入 timings，索引就绪
            release.set()
            deadline = time.time() + 10
            while time.time() < deadline:
                if "search_index_ms" in app.state.warm_timings:
                    break
                time.sleep(0.05)
            assert "search_index_ms" in app.state.warm_timings
            assert app.state.db.ms_search_index_ready() is True
    finally:
        release.set()
