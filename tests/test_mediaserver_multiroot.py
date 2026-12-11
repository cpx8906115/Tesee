"""媒体库多根目录回归：双根扫描齐全、单根失败不删另一根、根移除
条目保留、同剧跨根合并、root_paths 回填覆盖、设置中心多行根编辑。"""

from __future__ import annotations

import json
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.main import create_app
from app.mediaserver.scanner import scan_library_async
from tests.test_guangya_api import FakeGuangyaClient

PASSWORD = "password123"


@pytest.fixture()
def mr_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def mr_settings(mr_db, tmp_path):
    store = SettingsStore(mr_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


def write_strm(path: Path, source: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(source, encoding="utf-8")


def dual_root_fixture(tmp_path):
    """115 根 2 部电影（挂载）+ 光鸭根 3 部（API），返回 (roots, client)。"""
    root115 = tmp_path / "media" / "115open" / "电影"
    rootgy = tmp_path / "media" / "光鸭云盘" / "电影"
    write_strm(root115 / "片115甲 {tmdb-201}.strm", "/src/115a.mkv")
    write_strm(root115 / "片115乙 {tmdb-202}.strm", "/src/115b.mkv")
    client = FakeGuangyaClient({"电影": {
        "片GY甲 {tmdb-203}.strm": ("g1", 30, "/src/gya.mkv"),
        "片GY乙 {tmdb-204}.strm": ("g2", 30, "/src/gyb.mkv"),
        "片GY丙 {tmdb-205}.strm": ("g3", 30, "/src/gyc.mkv"),
    }})
    return str(root115), str(rootgy), client


async def scan_dual(mr_db, tmp_path, library, client, gy_root):
    from app.mediaserver.guangya_scan import list_guangya_library

    prefix = str(Path(gy_root).parent)
    root_library = dict(library)
    root_library["path"] = gy_root
    listing = await list_guangya_library(client, root_library, prefix)
    return await scan_library_async(
        mr_db, library, tmp_path / "data", download_images=False,
        root_listings={gy_root: listing})


async def test_dual_root_scan_all_items(mr_db, tmp_path):
    root115, rootgy, client = dual_root_fixture(tmp_path)
    lib_id = mr_db.ms_create_library({
        "name": "电影", "root_paths": [root115, rootgy],
        "lib_type": "movies"})
    library = mr_db.ms_get_library(lib_id)
    assert Database.ms_library_roots(library) == [root115, rootgy]
    assert library["path"] == root115
    report = await scan_dual(mr_db, tmp_path, library, client, rootgy)
    assert report["status"] == "done"
    assert report["mode"] == "mixed"
    assert report["movies"] == 5
    assert mr_db.ms_count_items(lib_id) == 5
    names = {r["name"] for r in mr_db.query_all(
        "SELECT name FROM ms_items WHERE library_id=?", (lib_id,))}
    assert len(names) == 5


async def test_single_root_failure_keeps_other_root(mr_db, tmp_path):
    root115, rootgy, client = dual_root_fixture(tmp_path)
    lib_id = mr_db.ms_create_library({
        "name": "电影", "root_paths": [root115, rootgy],
        "lib_type": "movies"})
    library = mr_db.ms_get_library(lib_id)
    await scan_dual(mr_db, tmp_path, library, client, rootgy)
    assert mr_db.ms_count_items(lib_id) == 5
    # 光鸭根 API 失败：只扫 115 根，光鸭条目不标记不删除
    report = await scan_library_async(
        mr_db, library, tmp_path / "data", download_images=False,
        failed_roots={rootgy})
    assert report["status"] == "done"
    assert report["deleted"] == 0
    assert report["missing_pending"] == 0
    assert report["roots_skipped"] == [rootgy]
    assert mr_db.ms_count_items(lib_id) == 5
    gy_items = mr_db.query_all(
        "SELECT missing_rounds FROM ms_items WHERE library_id=? "
        "AND path LIKE ?", (lib_id, f"{rootgy}%"))
    assert all(int(r["missing_rounds"]) == 0 for r in gy_items)
    # 115 根文件消失：只删 115 根的，光鸭保留
    Path(root115, "片115乙 {tmdb-202}.strm").unlink()
    report = await scan_library_async(
        mr_db, library, tmp_path / "data", download_images=False,
        failed_roots={rootgy})
    assert report["deleted"] == 1
    assert mr_db.ms_count_items(lib_id) == 4


async def test_root_removed_items_retained(mr_db, tmp_path):
    root115, rootgy, client = dual_root_fixture(tmp_path)
    lib_id = mr_db.ms_create_library({
        "name": "电影", "root_paths": [root115, rootgy],
        "lib_type": "movies"})
    library = mr_db.ms_get_library(lib_id)
    await scan_dual(mr_db, tmp_path, library, client, rootgy)
    # 移除光鸭根后扫描：光鸭条目保留（不在已扫根作用域内）
    mr_db.ms_update_library(lib_id, {"root_paths": [root115]})
    library = mr_db.ms_get_library(lib_id)
    report = await scan_library_async(
        mr_db, library, tmp_path / "data", download_images=False)
    assert report["deleted"] == 0
    assert mr_db.ms_count_items(lib_id) == 5
    coverage = mr_db.ms_library_root_coverage(lib_id)
    assert coverage["uncovered"] == 3


async def test_cross_root_series_merge(mr_db, tmp_path):
    root115 = tmp_path / "media" / "115open" / "电视剧" / "国产剧"
    rootgy = tmp_path / "media" / "光鸭云盘" / "电视剧" / "国产剧"
    write_strm(root115 / "同剧 {tmdb-301}" / "Season 1" /
               "同剧 S01E01.strm", "/src/e1.mkv")
    write_strm(root115 / "同剧 {tmdb-301}" / "Season 1" /
               "同剧 S01E02.strm", "/src/e2.mkv")
    client = FakeGuangyaClient({"电视剧": {"国产剧": {
        "同剧 {tmdb-301}": {"Season 1": {
            "同剧 S01E03.strm": ("g3", 30, "/src/e3.mkv"),
            "同剧 S01E04.strm": ("g4", 30, "/src/e4.mkv"),
        }},
    }}})
    lib_id = mr_db.ms_create_library({
        "name": "国产剧", "root_paths": [str(root115), str(rootgy)],
        "lib_type": "tvshows"})
    library = mr_db.ms_get_library(lib_id)
    from app.mediaserver.guangya_scan import list_guangya_library

    prefix = str(tmp_path / "media" / "光鸭云盘")
    root_library = dict(library)
    root_library["path"] = str(rootgy)
    listing = await list_guangya_library(client, root_library, prefix)
    report = await scan_library_async(
        mr_db, library, tmp_path / "data", download_images=False,
        root_listings={str(rootgy): listing})
    assert report["series"] == 1
    assert report["episodes"] == 4
    series_rows = mr_db.query_all(
        "SELECT * FROM ms_items WHERE library_id=? AND type='series'",
        (lib_id,))
    assert len(series_rows) == 1
    episodes = mr_db.query_all(
        "SELECT episode_no FROM ms_items WHERE library_id=? "
        "AND type='episode' ORDER BY episode_no", (lib_id,))
    assert [int(e["episode_no"]) for e in episodes] == [1, 2, 3, 4]
    # 第二轮扫描仍合并（不产生第二行剧）
    listing = await list_guangya_library(client, root_library, prefix)
    await scan_library_async(
        mr_db, library, tmp_path / "data", download_images=False,
        root_listings={str(rootgy): listing})
    assert len(mr_db.query_all(
        "SELECT id FROM ms_items WHERE library_id=? AND type='series'",
        (lib_id,))) == 1


def test_backfill_roots_from_items(mr_db):
    lib_id = mr_db.ms_create_library({
        "name": "电影", "path": "/media/115open/电影",
        "lib_type": "movies"})
    # 模拟旧库：root_paths 清空（导入时只有 path）
    mr_db.execute(
        "UPDATE ms_libraries SET root_paths='[]' WHERE id=?", (lib_id,))
    for i in range(3):
        mr_db.ms_upsert_item({
            "library_id": lib_id, "type": "movie", "name": f"115片{i}",
            "path": f"/media/115open/电影/片{i}/片{i}.strm",
            "source_path": f"/src/{i}.mkv"})
    for i in range(5):
        mr_db.ms_upsert_item({
            "library_id": lib_id, "type": "movie", "name": f"GY片{i}",
            "path": f"/media/光鸭云盘/电影/片{i}/片{i}.strm",
            "source_path": f"/src/g{i}.mkv"})
    mr_db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "name": "其他片",
        "path": "/media/其他云盘/电影/片X/片X.strm",
        "source_path": "/src/x.mkv"})
    report = mr_db.ms_backfill_library_roots()
    info = report[lib_id]
    assert info["roots"] == [
        "/media/115open/电影", "/media/光鸭云盘/电影",
        "/media/其他云盘/电影"]
    assert info["uncovered"] == 0
    assert info["other_groups"] == {"media/其他云盘": 1}
    library = mr_db.ms_get_library(lib_id)
    assert json.loads(library["root_paths"]) == info["roots"]
    coverage = mr_db.ms_library_root_coverage(lib_id)
    assert coverage["uncovered"] == 0
    # 幂等：再跑不改变
    report2 = mr_db.ms_backfill_library_roots()
    assert report2[lib_id]["roots"] == info["roots"]


def test_backfill_tv_roots_depth(mr_db):
    lib_id = mr_db.ms_create_library({
        "name": "国产剧", "path": "/media/115open/电视剧/国产剧",
        "lib_type": "tvshows"})
    mr_db.execute(
        "UPDATE ms_libraries SET root_paths='[]' WHERE id=?", (lib_id,))
    mr_db.ms_upsert_item({
        "library_id": lib_id, "type": "episode", "name": "E1",
        "path": "/media/光鸭云盘/电视剧/国产剧/剧A/Season 1/E1.strm",
        "source_path": "/src/e1.mkv"})
    mr_db.ms_upsert_item({
        "library_id": lib_id, "type": "episode", "name": "E2",
        "path": "/media/光鸭云盘/电视剧/国产剧/剧B/Season 1/E2.strm",
        "source_path": "/src/e2.mkv"})
    report = mr_db.ms_backfill_library_roots()
    assert report[lib_id]["roots"] == [
        "/media/115open/电视剧/国产剧",
        "/media/光鸭云盘/电视剧/国产剧"]
    assert report[lib_id]["uncovered"] == 0


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


def test_settings_multiroot_editing(app, client, tmp_path):
    root_a = tmp_path / "media" / "115open" / "电影"
    root_a.mkdir(parents=True)
    resp = client.post(
        "/settings/media-server/libraries",
        data={
            "name": "电影", "lib_type": "movies",
            "root_paths": f"{root_a}\n/media/光鸭云盘/电影",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    libraries = app.state.db.ms_list_libraries()
    assert len(libraries) == 1
    roots = app.state.db.ms_library_roots(libraries[0])
    assert roots == [str(root_a), "/media/光鸭云盘/电影"]
    # 光鸭根目录不存在（无运行时 API 检查时按目录查）-> 警告但已保存
    assert "msg=" in resp.headers["location"]
    html = client.get("/media-server").text
    assert 'name="root_paths"' in html
    assert "/media/光鸭云盘/电影" in html
    # 相对路径被拒绝
    resp = client.post(
        "/settings/media-server/libraries",
        data={"name": "坏库", "lib_type": "movies",
              "root_paths": "relative/path"},
        follow_redirects=False)
    assert "err=" in resp.headers["location"]
    # 更新为单根
    lib_id = libraries[0]["id"]
    resp = client.post(
        f"/settings/media-server/libraries/{lib_id}/update",
        data={"name": "电影", "lib_type": "movies",
              "root_paths": str(root_a)},
        follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.db.ms_library_roots(
        app.state.db.ms_get_library(lib_id)) == [str(root_a)]
