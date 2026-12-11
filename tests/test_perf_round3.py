"""第三轮性能优化测试：SWR 分组缓存 / 海报墙代际缓存 / 图片变体 / 预热。"""
from __future__ import annotations

import time
from pathlib import Path

import pytest

from app.db import Database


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


def test_grouped_cache_swr_returns_stale_then_refreshes(db: Database):
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies"})
    _seed_movie(db, lib, "甲", 101)
    rows, total, _ = db.ms_query_items_grouped(library_id=lib, limit=10)
    assert total == 1

    _seed_movie(db, lib, "乙", 102)
    # 代际已变：SWR 有界等待后台重建（小库毫秒级完成可直接给
    # 新值，大库超时返回旧值）；无论哪种，最终应看到新条目
    rows, total, _ = db.ms_query_items_grouped(library_id=lib, limit=10)
    assert total in (1, 2)
    # 等后台重建完成后再查应看到新条目
    deadline = time.time() + 5
    while time.time() < deadline:
        rows, total, _ = db.ms_query_items_grouped(library_id=lib, limit=10)
        if total == 2:
            break
        time.sleep(0.05)
    assert total == 2


def test_count_cache_stays_synchronous_on_generation_change(db: Database):
    lib = db.ms_create_library({"name": "电影", "lib_type": "movies"})
    _seed_movie(db, lib, "甲", 201)
    assert db.ms_item_counts().get("movie") == 1
    _seed_movie(db, lib, "乙", 202)
    # 非 SWR 计数缓存：代际变化即同步重算，不容滞后
    assert db.ms_item_counts().get("movie") == 2


def test_image_variant_generates_and_caches(tmp_path: Path):
    from PIL import Image

    from app.mediaserver.runtime import MediaServerRuntime

    src = tmp_path / "poster.jpg"
    Image.new("RGB", (500, 750), (120, 40, 40)).save(src, "JPEG")
    runtime = MediaServerRuntime.__new__(MediaServerRuntime)
    variant = runtime.image_variant(src, 185)
    assert variant != src
    assert variant.suffix == ".webp"
    with Image.open(variant) as im:
        assert im.width == 185
    # 二次调用命中缓存（同一文件、mtime 不变）
    mtime = variant.stat().st_mtime
    again = runtime.image_variant(src, 185)
    assert again == variant
    assert again.stat().st_mtime == mtime
    # 非法档位回原图；原图不大于档位时回原图
    assert runtime.image_variant(src, 999) == src
    small = tmp_path / "small.jpg"
    Image.new("RGB", (100, 150), (10, 10, 10)).save(small, "JPEG")
    assert runtime.image_variant(small, 342) == small


def test_guangya_snapshot_invalidate_show_dirs(tmp_path: Path):
    from app.mediaserver.guangya_scan import (
        SNAPSHOT_NOVERSION_TTL_SEC, FileEntry, GuangyaSnapshotStore)
    from app.mediaserver.runtime import _show_dir_names_from_paths

    # 无版本信号 TTL 已收紧到 1 小时（原 24 小时导致新集漏扫）
    assert SNAPSHOT_NOVERSION_TTL_SEC == 3600
    store = GuangyaSnapshotStore(tmp_path / "snap.json")
    show = FileEntry(id="show1", name="一片甲骨 (2025) {tmdb-307283}",
                     is_dir=True)
    season = FileEntry(id="season1", name="Season 1", is_dir=True)
    ep1 = FileEntry(id="ep1", name="一片甲骨.S01E01.mp4", size=100)
    store.put_entries("root", 0.0, [show])
    store.put_entries("show1", 0.0, [season])
    store.put_entries("season1", 0.0, [ep1])
    store.save()

    names = _show_dir_names_from_paths([
        "/media/光鸭云盘/纪录片/一片甲骨 (2025) {tmdb-307283}/Season 1/一片甲骨.S01E04.strm",
        "/media/光鸭云盘/电影/某电影 (2024) {tmdb-1}/某电影.strm",
    ])
    assert names == ["一片甲骨 (2025) {tmdb-307283}", "某电影 (2024) {tmdb-1}"]
    removed = store.invalidate_show_dirs(names)
    assert removed == 2  # show1 + season1
    assert store.get_entries("season1", 0.0) is None
    assert store.get_entries("root", 0.0) is not None


def test_poster_wall_generation_cache(db: Database):
    from app.config import SettingsStore
    from app.crypto import CredentialCipher
    from app.main import _dashboard_sync_data

    lib = db.ms_create_library({"name": "电影", "lib_type": "movies"})
    _seed_movie(db, lib, "海报甲", 301)
    settings = SettingsStore(db, CredentialCipher(str(Path(db.path).parent)))
    first = _dashboard_sync_data(db, settings)
    assert [i["title"] for i in first["poster_wall"]] == ["海报甲"]
    cached = getattr(db, "_poster_wall_cache", None)
    assert cached is not None and cached[0] == db.ms_items_generation()
    # 代际不变时复用缓存对象（不再跑查询）
    second = _dashboard_sync_data(db, settings)
    assert second["poster_wall"] is first["poster_wall"]
    # 新条目入库后代际变化，海报墙刷新
    _seed_movie(db, lib, "海报乙", 302)
    third = _dashboard_sync_data(db, settings)
    assert {i["title"] for i in third["poster_wall"]} == {"海报甲", "海报乙"}
