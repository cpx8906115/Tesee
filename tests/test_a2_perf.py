"""A2 性能优化针对性测试。

①发现 enrich 只查本页 tmdb_id；②/media-server/api/status 30s
SWR+结构代际（扫描态实时叠加）；③图片目录统计 10 分钟缓存；
④warm 快照/discover 榜单错峰；⑤光鸭 path->file_id 持久缓存
冷起播；⑥SQLite page cache 64MB。
"""
from __future__ import annotations

import sys
import time
from datetime import UTC, datetime, timedelta
from pathlib import Path
from types import SimpleNamespace

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from mp_helpers import FakeDouban, FakeTMDBDiscover

from app.db import Database
from app.mediaserver import panel
from app.mp import models as mp_models
from app.mp.discover import (
    DISCOVER_BOARD_OFFSET_MAX_SEC,
    DISCOVER_REFRESH_CHECK_SEC,
    DiscoverItem,
    discover_board_offset_sec,
    discover_refresh_targets,
    enrich_items,
    refresh_discover_if_due,
)
from app.playback.drives.base import DriveError
from app.playback.drives.guangya_drive import GuangyaDrive


@pytest.fixture()
def db(tmp_path):
    return Database(tmp_path / "test.db")


@pytest.fixture(autouse=True)
def _reset_panel_caches():
    panel._invalidate_status_cache()
    panel._coverage_cache.clear()
    with panel._image_dir_lock:
        panel._image_dir_cache.update({"at": 0.0, "data": None})
    yield
    panel._invalidate_status_cache()
    panel._coverage_cache.clear()
    with panel._image_dir_lock:
        panel._image_dir_cache.update({"at": 0.0, "data": None})


def _seed_items(db, rows):
    with db.connection() as conn:
        conn.executemany(
            "INSERT INTO ms_items(library_id,type,name,sort_name,tmdb_id,path)"
            " VALUES(1,?,?,?,?,?)", rows)


# -- ⑥ SQLite page cache ----------------------------------------------------

def test_sqlite_page_cache_64mb(db):
    assert db.query_one("PRAGMA cache_size")["cache_size"] == -64000
    with db.read_connection() as conn:
        value = conn.execute("PRAGMA cache_size").fetchone()[0]
    assert value == -64000


# -- ① enrich 只查本页 -------------------------------------------------------

async def test_enrich_only_queries_page_tmdb_ids(db):
    _seed_items(db, [
        ("movie", f"作品{i}", f"作品{i}", 1000 + i, f"/m/{i}.strm")
        for i in range(2000)])
    _seed_items(db, [("series", "同号剧", "同号剧", 1005, "/m/s")])
    db.execute(
        "INSERT INTO tesee_subs(media_type,tmdb_id,title) VALUES(?,?,?)",
        ("movie", "1007", "作品7"))
    sqls: list[str] = []
    orig_query_all = db.query_all

    def recording(sql, params=()):
        sqls.append(sql)
        return orig_query_all(sql, params)

    db.query_all = recording
    items = [
        DiscoverItem("tmdb", "movie", "作品5", tmdb_id="1005"),
        DiscoverItem("tmdb", "tv", "同号剧", tmdb_id="1005"),
        DiscoverItem("tmdb", "movie", "作品7", tmdb_id="1007"),
        DiscoverItem("tmdb", "movie", "新片", tmdb_id="999999"),
    ]
    enriched = await enrich_items(db, items)
    assert [i.in_library for i in enriched] == [True, True, True, False]
    assert enriched[2].subscribed is True and enriched[2].sub_id
    assert enriched[0].subscribed is False
    ms_sqls = [s for s in sqls if "ms_items" in s]
    assert ms_sqls and all("tmdb_id IN" in s for s in ms_sqls), ms_sqls


async def test_enrich_douban_title_and_no_emby_when_local_has_rows(db):
    _seed_items(db, [("movie", "豆瓣片", "豆瓣片", 42, "/m/a.strm")])
    db.execute(
        "INSERT INTO tesee_subs(media_type,tmdb_id,title) VALUES(?,?,?)",
        ("movie", "", "豆瓣片"))

    class ExplodingEmby:
        async def tmdb_index(self):
            raise AssertionError("本地有数据不应走 Emby 全库索引")

    item = DiscoverItem("douban", "movie", "豆瓣片", douban_id="1")
    miss = DiscoverItem("tmdb", "movie", "不在库", tmdb_id="424242")
    enriched = await enrich_items(db, [item, miss], emby=ExplodingEmby())
    assert enriched[0].in_library is True
    assert enriched[0].subscribed is True
    assert enriched[1].in_library is False


# -- ② status SWR + 结构代际 -------------------------------------------------

class _FakeStatusDB:
    def __init__(self):
        self.gen = 1
        self.movie_count = 10
        self.count_calls = 0

    def ms_structure_generation(self):
        return self.gen

    def ms_item_counts(self):
        self.count_calls += 1
        return {"movie": self.movie_count, "series": 2, "season": 3,
                "episode": 4, "person": 5}

    def ms_people_stats(self):
        return {"works": 1}

    def ms_playback_stats(self):
        return {"total": 1}

    def ms_list_libraries(self):
        return [{"id": 1, "name": "电影", "lib_type": "movies"}]

    @staticmethod
    def ms_library_roots(lib):
        return ["/media/电影"]

    def ms_count_items(self, library_id=None):
        return self.movie_count

    def ms_library_root_coverage(self, library_id):
        return {"roots": ["/media/电影"], "total": 1, "uncovered": 0,
                "uncovered_samples": []}


class _FakeRuntime:
    def __init__(self):
        self.progress = {"phase": "listing", "done": 1}

    def scan_status(self):
        return {"running": True, "listening": True, "port": 8140,
                "enabled": True, "auto_scan": {}, "people_backfill": {},
                "libraries": {"1": {"status": "running",
                                    "progress": dict(self.progress)}}}


def _status_request(db, runtime, data_dir):
    return SimpleNamespace(app=SimpleNamespace(state=SimpleNamespace(
        db=db, data_dir=str(data_dir), mediaserver=runtime,
        settings=None)))


def test_status_swr_structure_generation_and_live_scan(tmp_path):
    fake_db = _FakeStatusDB()
    runtime = _FakeRuntime()
    req = _status_request(fake_db, runtime, tmp_path)

    first = panel._status_payload(req)
    assert first["counts"]["movie"] == 10
    assert first["libraries"][0]["progress"]["done"] == 1
    calls_after_first = fake_db.count_calls

    # 代际变化（扫描写）：先回旧值（不阻塞轮询），扫描进度实时
    fake_db.gen += 1
    fake_db.movie_count = 99
    runtime.progress = {"phase": "scanning", "done": 50}
    second = panel._status_payload(req)
    assert second["counts"]["movie"] == 10  # SWR 旧值
    assert second["libraries"][0]["progress"]["done"] == 50  # 实时叠加
    assert second["libraries"][0]["progress"]["phase_label"] == "扫描中"

    # 后台刷新落定后拿到新计数
    deadline = time.monotonic() + 5
    payload = second
    while time.monotonic() < deadline:
        payload = panel._status_payload(req)
        if payload["counts"]["movie"] == 99:
            break
        time.sleep(0.02)
    assert payload["counts"]["movie"] == 99
    assert fake_db.count_calls > calls_after_first

    # 新鲜窗内同代际：不再重算
    calls = fake_db.count_calls
    panel._status_payload(req)
    panel._status_payload(req)
    assert fake_db.count_calls == calls


def test_status_playstate_bump_does_not_invalidate_coverage(db):
    # 覆盖缓存键用结构代际：播放进度写不冲掉（恒冷根源之一）
    lib_id = db.ms_create_library(
        {"name": "电影", "path": "/media/电影", "lib_type": "movies"})
    first = panel._coverage(db, lib_id)
    db._ms_bump_generation("playstate")
    assert panel._coverage(db, lib_id) is first


# -- ③ 图片目录统计 10 分钟缓存 ----------------------------------------------

def _wait_image_cache(files: int, timeout: float = 5.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        with panel._image_dir_lock:
            data = panel._image_dir_cache.get("data")
        if data and data.get("files") == files:
            return data
        time.sleep(0.02)
    raise AssertionError(f"图片统计未刷新到 {files} 文件: {data}")


def test_image_dir_stats_10min_cache(tmp_path):
    assert panel.IMAGE_DIR_CACHE_TTL_SEC == 600.0
    images = tmp_path / "media-images" / "sub"
    images.mkdir(parents=True)
    (images / "a.webp").write_bytes(b"x" * 10)
    (images / "b.webp").write_bytes(b"y" * 20)

    panel._image_dir_stats(tmp_path)  # 首次后台刷新
    data = _wait_image_cache(2)
    assert data["bytes"] == 30

    # TTL 内新增文件不重 walk（旧 60 秒口径下 61 秒即重扫）
    (images / "c.webp").write_bytes(b"z" * 5)
    with panel._image_dir_lock:
        panel._image_dir_cache["at"] = time.monotonic() - 61
    stats = panel._image_dir_stats(tmp_path)
    assert stats["files"] == 2
    time.sleep(0.1)
    with panel._image_dir_lock:
        assert panel._image_dir_cache["data"]["files"] == 2

    # 超 10 分钟才后台刷新并补齐
    with panel._image_dir_lock:
        panel._image_dir_cache["at"] = time.monotonic() - 601
    panel._image_dir_stats(tmp_path)
    assert _wait_image_cache(3)["bytes"] == 35


# -- ④ warm/discover 错峰 -----------------------------------------------------

def test_discover_board_offsets_spread_and_deterministic():
    settings = {"mp_discover_douban_enabled": "1"}
    targets = discover_refresh_targets(settings)
    offsets = [discover_board_offset_sec(*t) for t in targets]
    assert all(0 <= o <= DISCOVER_BOARD_OFFSET_MAX_SEC for o in offsets)
    assert len(set(offsets)) == len(offsets)  # 17 榜全错开
    assert max(offsets) - min(offsets) > 240
    # 确定性：跨调用/重启恒定
    assert discover_board_offset_sec(*targets[0]) == offsets[0]
    assert DISCOVER_REFRESH_CHECK_SEC == 60


def test_warm_discover_phase_offsets_staggered():
    from app.main import (
        DISCOVER_LOOP_PHASE_OFFSET_SEC,
        WARM_SNAPSHOT_PHASE_OFFSET_SEC,
        WARM_SNAPSHOT_REFRESH_SEC,
    )

    assert WARM_SNAPSHOT_REFRESH_SEC == 60.0
    # 同为 60 秒周期但相位恒错开，不同刻抢 CPU/DB
    assert (DISCOVER_LOOP_PHASE_OFFSET_SEC
            - WARM_SNAPSHOT_PHASE_OFFSET_SEC) % 60 != 0


async def test_refresh_if_due_only_refreshes_due_boards(db):
    settings = {"tmdb_api_key": "fake", "mp_discover_douban_enabled": "1"}
    now = datetime.now(UTC)
    iso = lambda dt: dt.isoformat(timespec="seconds")
    for source, media_type, board in discover_refresh_targets(settings):
        expired = (source, media_type, board) == ("tmdb", "movie", "popular")
        mp_models.save_discover_cache(
            db, source=source, media_type=media_type, board=board,
            items=[DiscoverItem(source, media_type, "片",
                                tmdb_id="1").to_dict()],
            status="ok",
            fetched_at=iso(now - timedelta(hours=2) if expired else now),
            attempted_at=iso(now),
            expires_at=iso(now - timedelta(minutes=1) if expired
                           else now + timedelta(minutes=10)))
    tmdb = FakeTMDBDiscover(board_items=[DiscoverItem("tmdb", "movie", "新片",
                                                      tmdb_id="2")])
    douban = FakeDouban(items=[])
    assert await refresh_discover_if_due(
        db, settings, tmdb=tmdb, douban=douban) is True
    # 只刷到期的一榜，不连带其余 16 榜
    assert tmdb.board_calls == [("movie", "popular")]
    assert douban.board_calls == []


# -- ⑤ 光鸭 path->file_id 持久缓存 -------------------------------------------

class _FakeEntry:
    def __init__(self, id, name, is_dir, size=0):
        self.id, self.name, self.is_dir, self.size = id, name, is_dir, size


class _FakeGuangyaClient:
    def __init__(self):
        self.list_calls = 0
        self.direct_calls = []
        self.tree = {
            "": [_FakeEntry("d1", "media", True)],
            "d1": [_FakeEntry("d2", "电视剧", True)],
            "d2": [_FakeEntry("d3", "某剧", True)],
            "d3": [_FakeEntry("d4", "Season 01", True)],
            "d4": [_FakeEntry("f1", "S01E01.mkv", False, 100),
                   _FakeEntry("f2", "S01E02.mkv", False, 200)],
        }

    async def list_dir_page(self, parent_id, page, page_size):
        self.list_calls += 1
        entries = self.tree.get(str(parent_id or ""), [])
        return entries, len(entries)

    async def direct_url(self, file_id):
        self.direct_calls.append(file_id)
        if file_id == "f1":  # 模拟文件已替换：旧 id 取链失败
            raise DriveError("文件不存在", kind="not_found")
        return f"https://example.invalid/{file_id}", 900

    async def aclose(self):
        pass


class _FakeSettings:
    def get_secret(self, key, default=""):
        return ""


_PATH = "media/电视剧/某剧/Season 01/S01E01.mkv"
_PATH2 = "media/电视剧/某剧/Season 01/S01E02.mkv"


async def test_guangya_path_cache_cold_restart(db):
    client1 = _FakeGuangyaClient()
    drive1 = GuangyaDrive(_FakeSettings(), client=client1, db=db)
    ref = await drive1.resolve(_PATH)
    assert ref.file_id == "f1"
    assert client1.list_calls == 5  # 逐段解析

    # 模拟重启：新实例内存缓存全失，持久缓存全路径命中零列目录
    client2 = _FakeGuangyaClient()
    drive2 = GuangyaDrive(_FakeSettings(), client=client2, db=db)
    ref2 = await drive2.resolve(_PATH)
    assert ref2.file_id == "f1" and client2.list_calls == 0
    # 同目录下一集：兄弟条目已入缓存，同样零列目录
    ref3 = await drive2.resolve(_PATH2)
    assert ref3.file_id == "f2" and client2.list_calls == 0
    url = await drive2.direct_url(ref3)
    assert url.url.endswith("/f2") and client2.direct_calls == ["f2"]


async def test_guangya_path_cache_direct_failure_self_heals(db):
    client = _FakeGuangyaClient()
    drive = GuangyaDrive(_FakeSettings(), client=client, db=db)
    # 预置指向旧 id 的持久缓存（文件已被替换为 f1new）
    db.guangya_path_set_many(
        [(_PATH, "f1", "S01E01.mkv", 100, False)], time.time())
    client.tree["d4"][0] = _FakeEntry("f1new", "S01E01.mkv", False, 101)
    ref = await drive.resolve(_PATH)
    assert ref.file_id == "f1"  # 先命中缓存
    url = await drive.direct_url(ref)  # 取链失败 -> 失效+重解析+重试
    assert url.url.endswith("/f1new")
    rows = db.guangya_path_get_many([_PATH])
    assert rows[_PATH]["file_id"] == "f1new"


async def test_guangya_path_cache_expired_reresolves(db):
    client = _FakeGuangyaClient()
    drive = GuangyaDrive(_FakeSettings(), client=client, db=db)
    db.guangya_path_set_many(
        [(_PATH, "stale-id", "S01E01.mkv", 100, False)],
        time.time() - GuangyaDrive.PATH_CACHE_TTL - 10)
    ref = await drive.resolve(_PATH)
    assert ref.file_id == "f1" and client.list_calls == 5
