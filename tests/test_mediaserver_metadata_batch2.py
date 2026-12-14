"""媒体第 2 批（元数据主权）回归：字段锁定、NFO/本地图片优先、
NFO 原子写回（本地/镜像）、待确认批量确认、手动合并/拆分/
指定主版本、重新匹配。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.mediaserver import metadata as meta_mod  # noqa: E402
from tests.test_mediaserver_helpers import (  # noqa: E402,F401
    build_library_tree,
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)

PASSWORD = "test-password-123"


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


def _library(app, tmp_path, name="电影"):
    root = tmp_path / "movies"
    root.mkdir(exist_ok=True)
    lib_id = int(app.state.db.ms_create_library(
        {"name": name, "path": str(root), "lib_type": "movies"}))
    return lib_id, root


def _item(app, lib_id, root, name, **extra):
    data = {"library_id": lib_id, "type": "movie", "name": name,
            "path": str(root / f"{name}.strm")}
    data.update(extra)
    return int(app.state.db.ms_upsert_item(data))


# -- 字段锁定 -----------------------------------------------------------

def test_locked_fields_survive_upsert(ms_db):
    lib = ms_db.ms_create_library(
        {"name": "电影", "path": "/m", "lib_type": "movies"})
    item_id = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "原名",
        "path": "/m/a.strm", "overview": "原简介", "year": 2020,
        "locked_fields_json": json.dumps(["name", "overview"])})
    ms_db.ms_upsert_items_batch([{
        "library_id": lib, "type": "movie", "name": "扫描改名",
        "path": "/m/a.strm", "overview": "扫描简介", "year": 2021}])
    row = ms_db.ms_get_item(item_id)
    assert row["name"] == "原名"
    assert row["overview"] == "原简介"
    assert row["year"] == 2021  # 未锁定字段正常更新
    # 编辑路径绕过锁定
    ms_db.ms_update_item(item_id, {"name": "手动改名"})
    assert ms_db.ms_get_item(item_id)["name"] == "手动改名"


# -- NFO 解析/写回 --------------------------------------------------------

def test_nfo_parse_and_atomic_write(tmp_path):
    item = {"type": "movie", "name": "片名 & <测试>", "year": 2024,
            "overview": "简介", "tmdb_id": 42, "community_rating": 8.5,
            "official_rating": "PG-13", "runtime_ticks": 90 * 60 * 10_000_000,
            "path": str(tmp_path / "片名.strm")}
    library = {"id": 1, "name": "电影", "path": str(tmp_path),
               "root_paths": json.dumps([str(tmp_path)])}
    result = meta_mod.write_item_nfo(item, library, tmp_path / "data")
    assert result["mirror"] is False
    target = Path(result["path"])
    assert target.name == "片名.nfo" and target.is_file()
    assert not list(tmp_path.glob("*.tmp"))  # 原子写无残留
    parsed = meta_mod.parse_nfo(target)
    assert parsed["name"] == "片名 & <测试>"
    assert parsed["year"] == 2024 and parsed["tmdb_id"] == 42
    assert parsed["community_rating"] == 8.5


def test_nfo_mirror_for_cloud_root(tmp_path):
    item = {"type": "movie", "name": "云片", "year": 2023,
            "path": "/media/115open/电影/云片 (2023)/云片.strm"}
    library = {"id": 2, "name": "电影", "path": "/media/115open/电影",
               "root_paths": json.dumps(["/media/115open/电影"])}
    result = meta_mod.write_item_nfo(item, library, tmp_path / "data")
    assert result["mirror"] is True
    target = Path(result["path"])
    assert "metadata/library" in str(target)
    assert target.is_file()


# -- 本地 NFO/图片优先（扫描） ---------------------------------------------

def test_local_nfo_and_image_priority(ms_runtime, tmp_path):
    movies_root, _tv = build_library_tree(tmp_path)
    movie_dir = movies_root / "测试电影 (2024) {tmdb-1}"
    (movie_dir / "movie.nfo").write_text(
        '<?xml version="1.0"?><movie><title>NFO 片名</title>'
        "<year>1999</year><plot>NFO 简介</plot>"
        "<genre>纪录</genre></movie>", encoding="utf-8")
    (movie_dir / "poster.jpg").write_bytes(b"\xff\xd8local-poster")
    (movie_dir / "fanart.jpg").write_bytes(b"\xff\xd8local-fanart")
    lib = ms_runtime.db.ms_create_library(
        {"name": "电影", "path": str(movies_root), "lib_type": "movies"})
    report = ms_runtime.scan_library(lib)
    assert report.get("nfo", 0) >= 1
    assert report.get("local_images", 0) >= 2
    rows, _ = ms_runtime.db.ms_query_items(library_id=lib)
    movie = next(r for r in rows if r["tmdb_id"] == 1)
    assert movie["name"] == "NFO 片名"  # NFO 优先于 TMDB「测试电影」
    assert movie["year"] == 1999
    assert movie["overview"] == "NFO 简介"
    assert "media-images/local/" in movie["poster_path"]
    assert "media-images/local/" in movie["backdrop_path"]


# -- 待确认/批量确认/编辑/合并/拆分/主版本（面板端点） ---------------------

def test_panel_pending_confirm_edit_merge_split_primary(app, client, tmp_path):
    lib_id, root = _library(app, tmp_path)
    db = app.state.db
    a = _item(app, lib_id, root, "低分片", tmdb_id=11)
    b = _item(app, lib_id, root, "无匹配片")
    c = _item(app, lib_id, root, "高分片", tmdb_id=12,
              poster_path="media-images/x.jpg")
    db.execute("UPDATE ms_items SET match_confidence=0.5 WHERE id=?", (a,))
    db.execute("UPDATE ms_items SET match_confidence=0.95 WHERE id=?", (c,))

    page = client.get("/media-server")
    assert page.status_code == 200
    assert "待确认（2）" in page.text
    assert "低分片" in page.text and "无匹配片" in page.text

    resp = client.post("/media-server/items/confirm",
                       data={"item_ids": [str(a), str(b)]},
                       follow_redirects=False)
    assert resp.status_code == 303
    assert db.ms_get_item(a)["match_confirmed"] == 1
    assert "待确认（0）" in client.get("/media-server").text

    # 编辑 + 锁定
    resp = client.post(
        f"/media-server/items/{a}/edit",
        data={"name": "改名片", "year": "2001", "overview": "新简介",
              "locked_fields_text": "name,overview"},
        follow_redirects=False)
    assert resp.status_code == 303
    row = db.ms_get_item(a)
    assert row["name"] == "改名片" and row["year"] == 2001
    assert json.loads(row["locked_fields_json"]) == ["name", "overview"]

    # 合并 -> 同组；指定主版本 -> 组首；拆分 -> 恢复
    resp = client.post("/media-server/items/merge",
                       data={"item_ids": [str(a), str(c)]},
                       follow_redirects=False)
    assert resp.status_code == 303
    group = db.ms_version_group(a)
    assert {int(m["id"]) for m in group} == {a, c}
    resp = client.post(f"/media-server/items/{c}/primary",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert int(db.ms_version_group(a)[0]["id"]) == c
    resp = client.post("/media-server/items/split",
                       data={"item_ids": [str(a), str(c)]},
                       follow_redirects=False)
    assert resp.status_code == 303
    assert db.ms_get_item(a)["manual_group_key"] == ""
    assert len(db.ms_version_group(a)) == 1


def test_panel_nfo_write_endpoint(app, client, tmp_path):
    lib_id, root = _library(app, tmp_path)
    item_id = _item(app, lib_id, root, "写回片", year=2022, tmdb_id=7)
    resp = client.post(f"/media-server/items/{item_id}/nfo",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert (root / "写回片.nfo").is_file()


def test_pending_reason_heuristic():
    assert meta_mod.pending_reason(
        {"type": "movie", "match_confidence": 0.5}) == "置信度 0.50"
    assert meta_mod.pending_reason(
        {"type": "movie", "match_confidence": 0.9}) == ""
    assert "无 TMDB" in meta_mod.pending_reason({"type": "series"})
    assert meta_mod.pending_reason(
        {"type": "movie", "match_confirmed": 1,
         "match_confidence": 0.1}) == ""
    assert meta_mod.pending_reason({"type": "episode"}) == ""


def test_panel_rematch_explicit_tmdb(app, client, tmp_path):
    from types import SimpleNamespace

    from tests.test_mediaserver_helpers import FakeMetaClient

    lib_id, root = _library(app, tmp_path)
    item_id = _item(app, lib_id, root, "错名片", year=2020)
    app.state.mediaserver = SimpleNamespace(
        meta_client=lambda: FakeMetaClient())
    resp = client.post(f"/media-server/items/{item_id}/rematch",
                       data={"tmdb_id": "1"}, follow_redirects=False)
    assert resp.status_code == 303
    row = app.state.db.ms_get_item(item_id)
    assert row["name"] == "测试电影" and row["tmdb_id"] == 1
    assert row["match_confirmed"] == 1
    assert row["match_confidence"] == 1.0
