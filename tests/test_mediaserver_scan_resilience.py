"""媒体第1批子任务A回归：TMDB 失败保留存量元数据、匹配置信度
落库（含旧库加列）、扫描取消、强制全量（快照绕过+确认防误触）。
"""

from __future__ import annotations

import asyncio
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.mediaserver import scanner as scanner_mod  # noqa: E402
from app.mediaserver.tmdb_meta import MediaMeta  # noqa: E402
from tests.test_mediaserver_helpers import (  # noqa: E402,F401
    build_library_tree,
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)


class RaisingMetaClient:
    """TMDB 临时失败：所有元数据接口抛异常。"""

    async def movie_meta(self, tmdb_id):
        raise RuntimeError("TMDB 502")

    async def tv_meta(self, tmdb_id):
        raise RuntimeError("TMDB 502")

    async def season_meta(self, tmdb_id, season_no):
        raise RuntimeError("TMDB 502")

    async def search_movie_meta(self, title, year=None, parsed=None):
        raise RuntimeError("TMDB 502")

    async def search_tv_meta(self, title, year=None, parsed=None):
        raise RuntimeError("TMDB 502")


class NullMetaClient:
    """TMDB 无命中：所有接口返回 None。"""

    async def movie_meta(self, tmdb_id):
        return None

    async def tv_meta(self, tmdb_id):
        return None

    async def season_meta(self, tmdb_id, season_no):
        return None

    async def search_movie_meta(self, title, year=None, parsed=None):
        return None

    async def search_tv_meta(self, title, year=None, parsed=None):
        return None


def _confidence(db, item_id):
    row = db.query_one(
        "SELECT match_confidence FROM ms_items WHERE id=?", (int(item_id),))
    return row["match_confidence"] if row else None


# -- 1. TMDB 临时失败不覆盖存量好元数据 ------------------------------------

def test_tmdb_failure_preserves_existing_metadata(ms_runtime, tmp_path):
    movie_lib, tv_lib, _ = scan_sample_libraries(ms_runtime, tmp_path)
    db = ms_runtime.db
    movies, _ = db.ms_query_items(library_id=movie_lib)
    before_movie = {m["name"]: dict(m) for m in movies}["测试电影"]
    series, _ = db.ms_query_items(library_id=tv_lib, types=["series"])
    before_series = dict(series[0])
    season = db.ms_children(int(before_series["id"]))[0]
    episode = db.ms_children(int(season["id"]))[0]

    ms_runtime._tmdb_client_injected = RaisingMetaClient()
    report_m = ms_runtime.scan_library(movie_lib)
    report_tv = ms_runtime.scan_library(tv_lib)
    # 失败降级不中止扫描、不删条目，报告如实计数
    assert report_m["status"] == "done" and report_m["deleted"] == 0
    assert report_m["meta_failures"] >= 1 and report_m["preserved"] >= 1
    assert report_tv["status"] == "done" and report_tv["deleted"] == 0
    assert report_tv["meta_failures"] >= 1

    after_movie = db.ms_get_item(int(before_movie["id"]))
    for key in ("name", "year", "tmdb_id", "overview", "poster_path",
                "backdrop_path", "genres_json", "runtime_ticks"):
        assert after_movie[key] == before_movie[key], key
    after_series = db.ms_get_item(int(before_series["id"]))
    for key in ("name", "year", "tmdb_id", "overview", "poster_path",
                "backdrop_path", "genres_json"):
        assert after_series[key] == before_series[key], key
    after_season = db.ms_get_item(int(season["id"]))
    assert after_season["name"] == season["name"] == "第 1 季"
    assert after_season["overview"] == season["overview"]
    assert after_season["poster_path"] == season["poster_path"]
    after_ep = db.ms_get_item(int(episode["id"]))
    assert after_ep["name"] == episode["name"] == "第一集标题"
    assert after_ep["overview"] == episode["overview"]
    assert after_ep["poster_path"] == episode["poster_path"]
    assert after_ep["tmdb_id"] == 10
    assert after_ep["runtime_ticks"] == episode["runtime_ticks"]


def test_tmdb_no_match_preserves_metadata_and_confidence(
        ms_runtime, tmp_path):
    root = tmp_path / "movies"
    root.mkdir()
    (root / "搜索电影 (2024).strm").write_text(
        "/CloudNAS/115open/a.mkv", encoding="utf-8")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})

    class SearchClient(NullMetaClient):
        async def search_movie_meta(self, title, year=None, parsed=None):
            return MediaMeta(
                tmdb_id=42, media_type="movie", title="搜索电影正传",
                year=2023, overview="搜索命中的简介。",
                poster_path="/p42.jpg", genres=["剧情"],
                runtime_minutes=88)

    ms_runtime._tmdb_client_injected = SearchClient()
    assert ms_runtime.scan_library(lib)["status"] == "done"
    db = ms_runtime.db
    movies, _ = db.ms_query_items(library_id=lib)
    movie = movies[0]
    assert movie["name"] == "搜索电影正传" and movie["tmdb_id"] == 42
    score = _confidence(db, movie["id"])
    assert score is not None and 0.5 < score < 1.0  # 标题/年份不全同

    ms_runtime._tmdb_client_injected = NullMetaClient()
    report = ms_runtime.scan_library(lib)
    assert report["status"] == "done" and report["deleted"] == 0
    after = db.ms_get_item(int(movie["id"]))
    assert after["name"] == "搜索电影正传"
    assert after["overview"] == "搜索命中的简介。"
    assert after["poster_path"] == movie["poster_path"]
    assert after["tmdb_id"] == 42 and after["year"] == 2023
    assert _confidence(db, movie["id"]) == score  # 旧分数保留不写 0


def test_preserve_helper_identity_change_and_empty_fields():
    existing = {"name": "旧标题", "year": 2020, "tmdb_id": 1,
                "overview": "旧简介", "poster_path": "media-images/old.jpg",
                "backdrop_path": "", "genres_json": '["剧情"]',
                "runtime_ticks": 123}
    # 身份变更：旧元数据属于另一作品，不保留
    item = {"name": "新标题", "tmdb_id": 2, "overview": "",
            "poster_path": "", "genres": [], "runtime_ticks": 0}
    assert scanner_mod._preserve_existing_metadata(
        item, existing, meta_ok=True) is False
    assert item["overview"] == "" and item["name"] == "新标题"
    # 成功但字段为空：回填旧值，成功标题胜出
    item2 = {"name": "新标题", "year": None, "tmdb_id": 1,
             "overview": "", "poster_path": "", "backdrop_path": "",
             "genres": [], "runtime_ticks": 0}
    assert scanner_mod._preserve_existing_metadata(
        item2, existing, meta_ok=True) is True
    assert item2["name"] == "新标题" and item2["overview"] == "旧简介"
    assert item2["poster_path"] == "media-images/old.jpg"
    assert item2["genres"] == ["剧情"] and item2["year"] == 2020
    assert item2["runtime_ticks"] == 123


# -- 2. 匹配置信度落库 ------------------------------------------------------

def test_match_confidence_written_for_hint_and_unmatched(
        ms_runtime, tmp_path):
    movie_lib, tv_lib, _ = scan_sample_libraries(ms_runtime, tmp_path)
    db = ms_runtime.db
    movies, _ = db.ms_query_items(library_id=movie_lib)
    assert all(_confidence(db, m["id"]) == 1.0 for m in movies)
    series, _ = db.ms_query_items(library_id=tv_lib, types=["series"])
    season = db.ms_children(int(series[0]["id"]))[0]
    episodes = db.ms_children(int(season["id"]))
    assert _confidence(db, series[0]["id"]) == 1.0
    assert _confidence(db, season["id"]) == 1.0
    assert all(_confidence(db, e["id"]) == 1.0 for e in episodes)

    root = tmp_path / "unknown"
    root.mkdir()
    (root / "查无此片 (1999).strm").write_text(
        "/CloudNAS/115open/x.mkv", encoding="utf-8")
    lib = db.ms_create_library({
        "name": "未知", "path": str(root), "lib_type": "movies"})
    ms_runtime._tmdb_client_injected = NullMetaClient()
    assert ms_runtime.scan_library(lib)["status"] == "done"
    rows, _ = db.ms_query_items(library_id=lib)
    assert rows[0]["tmdb_id"] is None
    assert _confidence(db, rows[0]["id"]) == 0.0  # 已扫未匹配


def test_match_confidence_column_migration_old_db(ms_runtime, tmp_path):
    from app.mediaserver.runtime import MediaServerRuntime

    db = ms_runtime.db
    other_lib = db.ms_create_library({
        "name": "存量", "path": "/media/存量", "lib_type": "movies"})
    old_id = db.ms_upsert_item({
        "library_id": other_lib, "type": "movie", "name": "存量电影",
        "path": "/media/存量/存量电影.strm", "tmdb_id": 7})
    # 还原旧库形态（无置信度列），运行时构造即应幂等补列，
    # 不必等首轮扫描；存量行无分数为 NULL。
    db.execute("ALTER TABLE ms_items DROP COLUMN match_confidence")
    columns = {r["name"] for r in db.query_all("PRAGMA table_info(ms_items)")}
    assert "match_confidence" not in columns  # 旧库形态
    MediaServerRuntime(db, ms_runtime.settings, tmp_path / "data2")
    columns = {r["name"] for r in db.query_all("PRAGMA table_info(ms_items)")}
    assert "match_confidence" in columns
    assert _confidence(db, old_id) is None  # 无分数旧行 NULL
    root = tmp_path / "empty"
    root.mkdir()
    lib = db.ms_create_library({
        "name": "空库", "path": str(root), "lib_type": "movies"})
    assert ms_runtime.scan_library(lib)["status"] == "done"
    assert _confidence(db, old_id) is None
    # 幂等：重复迁移无副作用
    assert scanner_mod.ensure_match_confidence_column(db) is True
    assert _confidence(db, old_id) is None


def test_match_confidence_for_scoring():
    meta = MediaMeta(tmdb_id=5, media_type="movie", title="同名电影",
                     year=2024)
    assert scanner_mod.match_confidence_for(
        {"tmdb_id": 5}, meta, "别的", 1990) == 1.0
    assert scanner_mod.match_confidence_for(
        {"tmdb_id": 5}, None, "同名电影", 2024) == 1.0
    assert scanner_mod.match_confidence_for(
        None, meta, "同名电影", 2024) == 1.0
    assert scanner_mod.match_confidence_for(
        None, meta, "同名电影", 1990) == 0.8
    assert scanner_mod.match_confidence_for(
        None, None, "同名电影", 2024) is None


# -- 3. 扫描取消 ------------------------------------------------------------

async def test_cancel_running_scan_async(ms_runtime, tmp_path):
    root = tmp_path / "movies"
    root.mkdir()
    (root / "慢电影 (2024) {tmdb-1}.strm").write_text(
        "/CloudNAS/115open/a.mkv", encoding="utf-8")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    # 存量条目文件已消失：取消时不做删除收尾，应保留
    stale_id = ms_runtime.db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "已消失",
        "path": str(root / "已消失.strm")})
    entered = asyncio.Event()

    class BlockingClient(NullMetaClient):
        async def movie_meta(self, tmdb_id):
            entered.set()
            await asyncio.sleep(3600)

    ms_runtime._tmdb_client_injected = BlockingClient()
    result = await ms_runtime.scan_library_async(lib)
    assert result["status"] == "started"
    await asyncio.wait_for(entered.wait(), timeout=5)
    # 扫描中再次触发排队，取消应一并清除 pending 不补跑
    again = await ms_runtime.request_scan(lib, source="panel")
    assert again["status"] == "already_running" and again["pending"]
    cancel = ms_runtime.cancel_scan(lib)
    assert cancel["status"] == "cancelling" and cancel["cancel_requested"]
    task = ms_runtime._scan_tasks.get(lib)
    if task is not None:
        with pytest.raises(asyncio.CancelledError):
            await task
    status = ms_runtime.scan_status()
    state = status["libraries"][str(lib)]
    assert status["running"] is False
    assert state["status"] == "cancelled"
    assert state["pending"] is False
    assert state["report"]["status"] == "cancelled"
    assert ms_runtime.db.ms_get_item(stale_id) is not None
    # 未在扫描时取消如实返回 not_running
    assert ms_runtime.cancel_scan(lib)["status"] == "not_running"


async def test_cancel_cooperative_before_runner(ms_runtime, tmp_path):
    root = tmp_path / "movies"
    root.mkdir()
    (root / "电影 (2024) {tmdb-1}.strm").write_text(
        "/CloudNAS/115open/a.mkv", encoding="utf-8")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    assert ms_runtime._begin_scan(lib) is True
    assert ms_runtime.cancel_scan(lib)["status"] == "cancelling"
    report = await ms_runtime._scan_runner(lib)
    assert report["status"] == "cancelled"
    state = ms_runtime.scan_status()["libraries"][str(lib)]
    assert state["status"] == "cancelled" and state["pending"] is False
    movies, total = ms_runtime.db.ms_query_items(library_id=lib)
    assert total == 0  # 取消在入库前，未写入


def test_scanner_should_cancel_raises_without_deletion(
        ms_runtime, tmp_path):
    movie_lib, _tv, _ = scan_sample_libraries(ms_runtime, tmp_path)
    library = ms_runtime.db.ms_get_library(movie_lib)
    with pytest.raises(scanner_mod.ScanCancelledError):
        scanner_mod.scan_library(
            ms_runtime.db, library, ms_runtime.data_dir,
            tmdb_client=NullMetaClient(), should_cancel=lambda: True)
    assert ms_runtime.db.ms_count_items(library_id=movie_lib) == 2


# -- 4. 强制全量 ------------------------------------------------------------

async def test_force_full_bypasses_snapshot_store(
        ms_runtime, tmp_path, monkeypatch):
    import app.mediaserver.guangya_scan as gy_mod
    import app.mediaserver.p115_scan as p115_mod

    root = "/media/光鸭云盘/电影"
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": root, "lib_type": "movies"})
    captured = {}

    async def fake_list(client, library, prefix, **kwargs):
        captured.update(kwargs)
        return SimpleNamespace(
            media_files=[], subtitles={}, file_meta={}, dir_count=1,
            request_count=3, cache_hits=0)

    monkeypatch.setattr(
        gy_mod, "detect_guangya_prefix", lambda r, s: "/media/光鸭云盘")
    monkeypatch.setattr(gy_mod, "list_guangya_library", fake_list)
    monkeypatch.setattr(
        p115_mod, "detect_p115_prefix", lambda r, s: None)

    report = ms_runtime.scan_library(lib, force_full=True)
    assert report["status"] == "done" and report["force_full"] is True
    assert captured["snapshot_store"] is None  # 绕过增量快照
    report2 = ms_runtime.scan_library(lib)
    assert report2["force_full"] is False
    assert captured["snapshot_store"] is not None  # 增量照常


async def test_force_full_refetches_api_source(ms_runtime, tmp_path):
    root = "/media/光鸭云盘/电影"
    path = f"{root}/片 (2024) {{tmdb-1}}.strm"
    lib_id = ms_runtime.db.ms_create_library({
        "name": "电影", "path": root, "lib_type": "movies"})
    library = ms_runtime.db.ms_get_library(lib_id)
    fetches = []

    class Listing:
        media_files = [path]
        subtitles = {}
        file_meta = {path: {"file_id": "f1", "size": 10, "mtime": 1.0}}

        async def fetch_source(self, p):
            fetches.append(p)
            return "/CloudNAS/新源.mkv"

    existing_index = {path: {
        "source_path": "/CloudNAS/旧源.mkv", "file_size": 10,
        "cloud_file_id": "f1", "file_mtime": 1.0}}
    result = await scanner_mod.scan_root_async(
        ms_runtime.db, library, ms_runtime.data_dir, root,
        listing=Listing(), tmdb_client=NullMetaClient(),
        existing_index=existing_index)
    assert result["status"] == "done" and fetches == []  # 增量复用
    item = ms_runtime.db.ms_find_item_by_path(lib_id, path)
    assert item["source_path"] == "/CloudNAS/旧源.mkv"

    result2 = await scanner_mod.scan_root_async(
        ms_runtime.db, library, ms_runtime.data_dir, root,
        listing=Listing(), tmdb_client=NullMetaClient(),
        existing_index=existing_index, force_full=True)
    assert result2["force_full"] is True and fetches == [path]
    item2 = ms_runtime.db.ms_find_item_by_path(lib_id, path)
    assert item2["source_path"] == "/CloudNAS/新源.mkv"


async def test_force_full_pending_upgrade(ms_runtime, tmp_path):
    root = tmp_path / "movies"
    root.mkdir()
    (root / "慢电影 (2024) {tmdb-1}.strm").write_text(
        "/CloudNAS/115open/a.mkv", encoding="utf-8")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    entered = asyncio.Event()
    release = asyncio.Event()

    class SlowClient(NullMetaClient):
        async def movie_meta(self, tmdb_id):
            entered.set()
            await release.wait()
            return None

    ms_runtime._tmdb_client_injected = SlowClient()
    await ms_runtime.scan_library_async(lib)
    await asyncio.wait_for(entered.wait(), timeout=5)
    again = await ms_runtime.scan_library_async(lib, force_full=True)
    assert again["status"] == "already_running"
    assert again["pending"] is True and again["pending_force_full"] is True
    release.set()
    task = ms_runtime._scan_tasks.get(lib)
    if task is not None:
        report = await task
        assert report["force_full"] is True  # 补跑轮为强制全量


# -- 面板端点 ----------------------------------------------------------------

PASSWORD = "panel-test-password"


@pytest.fixture()
def panel_app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def panel_client(panel_app):
    with TestClient(panel_app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


class PanelFakeRuntime:
    port = 8140
    listening = True

    def __init__(self):
        self.scanned = []
        self.scanned_all = []
        self.cancelled = []
        self.cancelled_all = 0
        self.scan_state = {}

    def enabled(self):
        return True

    def scan_library_async(self, library_id, force_full=False):
        self.scanned.append((int(library_id), bool(force_full)))
        return {"library_id": int(library_id), "status": "started",
                "force_full": bool(force_full)}

    async def request_scan_all(self, source="notify", force_full=False):
        self.scanned_all.append(bool(force_full))
        return []

    def cancel_scan(self, library_id):
        self.cancelled.append(int(library_id))
        return {"library_id": int(library_id), "status": "cancelling",
                "cancel_requested": True, "scan_status": "running"}

    def cancel_all_scans(self):
        self.cancelled_all += 1
        return [{"library_id": 1, "status": "cancelling"}]

    def scan_status(self):
        return {
            "running": bool(self.scan_state), "libraries": self.scan_state,
            "last_report": None, "listening": True, "port": 8140,
            "enabled": True, "auto_scan": {}, "people_backfill": {},
        }


def test_panel_force_full_requires_confirm(panel_app, panel_client):
    lib_id = int(panel_app.state.db.ms_create_library(
        {"name": "电影", "path": "/media/电影", "lib_type": "movies"}))
    fake = PanelFakeRuntime()
    panel_app.state.mediaserver = fake
    # 缺 confirm：不启动
    resp = panel_client.post(
        f"/media-server/libraries/{lib_id}/scan",
        data={"force_full": "1"}, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    assert fake.scanned == []
    # force_full + confirm：启动强制全量
    resp = panel_client.post(
        f"/media-server/libraries/{lib_id}/scan",
        data={"force_full": "1", "confirm": "1"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert fake.scanned == [(lib_id, True)]
    # 普通扫描不受影响
    resp = panel_client.post(
        f"/media-server/libraries/{lib_id}/scan", follow_redirects=False)
    assert resp.status_code == 303
    assert fake.scanned[-1] == (lib_id, False)
    # scan-all 同口径
    resp = panel_client.post(
        "/media-server/scan-all", data={"force_full": "1"},
        follow_redirects=False)
    assert "err=" in resp.headers["location"] and fake.scanned_all == []
    resp = panel_client.post(
        "/media-server/scan-all",
        data={"force_full": "1", "confirm": "1"}, follow_redirects=False)
    assert "err=" not in resp.headers["location"]
    assert fake.scanned_all == [True]


def test_panel_scan_cancel_endpoints(panel_app, panel_client):
    lib_id = int(panel_app.state.db.ms_create_library(
        {"name": "电影", "path": "/media/电影", "lib_type": "movies"}))
    fake = PanelFakeRuntime()
    panel_app.state.mediaserver = fake
    resp = panel_client.post(
        f"/media-server/libraries/{lib_id}/scan/cancel",
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert fake.cancelled == [lib_id]


def test_panel_status_scan_fields(panel_app, panel_client):
    lib_id = int(panel_app.state.db.ms_create_library(
        {"name": "电影", "path": "/media/电影", "lib_type": "movies"}))
    fake = PanelFakeRuntime()
    fake.scan_state = {str(lib_id): {
        "status": "running", "started_at": "", "finished_at": "",
        "error": "", "pending": True, "pending_force_full": True,
        "force_full": True, "cancel_requested": True,
        "progress": {"root": "/media/电影", "phase": "upsert",
                     "dirs_done": 3, "roots_done": 0, "roots_total": 1},
    }}
    panel_app.state.mediaserver = fake
    resp = panel_client.get("/media-server/api/status")
    assert resp.status_code == 200
    lib = resp.json()["libraries"][0]
    assert lib["scan_status"] == "running"
    assert lib["scan_status_label"] == "取消中"
    assert lib["scan_force_full"] is True
    assert lib["scan_pending_force_full"] is True
    assert lib["scan_cancel_requested"] is True
    assert lib["progress"]["phase_label"] == "入库"
