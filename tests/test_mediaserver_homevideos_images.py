"""媒体第 3 批（家庭视频 + logo/thumb + 图像策略）回归。

覆盖：homevideos 文件夹层级扫描（不刮削/不 NFO）、云盘根层级与
两轮缺失删除、本地 logo/thumb 优先、TMDB images logo/thumb、
按库图像策略（关/来源限定/存量保留）、DTO/Emby 输出与图片端点、
面板建库家庭视频选项与策略端点、懒迁移列。
"""

from __future__ import annotations

import json
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from app.db import Database
from app.main import create_app
from app.mediaserver import metadata as meta_mod
from app.mediaserver import scanner as scanner_mod
from app.mediaserver.dto import item_dto, library_dto
from app.mediaserver.emby_api import make_emby_app
from app.mediaserver.tmdb_meta import meta_from_detail
from tests.test_mediaserver_helpers import (  # noqa: F401
    build_library_tree,
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)


def _home_tree(tmp_path):
    root = tmp_path / "home"
    birthday = root / "2024" / "生日"
    birthday.mkdir(parents=True)
    (birthday / "吹蜡烛.mp4").write_bytes(b"\x00" * 2048)
    (birthday / "吹蜡烛-thumb.jpg").write_bytes(b"\xff\xd8thumb")
    (birthday / "吹蜡烛.zh.srt").write_text(
        "1\n00:00:01,000 --> 00:00:02,000\n你好\n", encoding="utf-8")
    (birthday / "movie.nfo").write_text(
        '<?xml version="1.0"?><movie><title>NFO 不应匹配</title></movie>',
        encoding="utf-8")
    (root / "2024" / "poster.jpg").write_bytes(b"\xff\xd8poster")
    (root / "2024" / "clearlogo.png").write_bytes(b"\x89PNGlogo")
    (root / "2024" / "landscape.jpg").write_bytes(b"\xff\xd8landscape")
    (root / "顶层.strm").write_text(
        "https://example.com/top.mkv", encoding="utf-8")
    return root


def test_homevideos_scan_hierarchy_no_scrape(ms_runtime, fake_meta, tmp_path):
    root = _home_tree(tmp_path)
    lib = ms_runtime.db.ms_create_library(
        {"name": "家庭", "path": str(root), "lib_type": "homevideos"})
    assert ms_runtime.db.ms_get_library(lib)["lib_type"] == "homevideos"
    report = ms_runtime.scan_library(lib)
    assert report["status"] == "done"
    assert report["folders"] == 2 and report["videos"] == 2
    assert report["nfo"] == 0
    assert fake_meta.calls == []  # 不查 TMDB

    db = ms_runtime.db
    top, total = db.ms_query_items(library_id=lib)
    assert total == 2
    by_name = {r["name"]: r for r in top}
    folder2024 = by_name["2024"]
    assert folder2024["type"] == "folder"
    assert folder2024["child_count"] == 1
    assert folder2024["recursive_item_count"] == 2
    assert "media-images/local/" in folder2024["poster_path"]
    assert "media-images/local/" in folder2024["logo_path"]
    assert "media-images/local/" in folder2024["thumb_path"]
    top_video = by_name["顶层"]
    assert top_video["type"] == "video"
    assert top_video["source_path"] == "https://example.com/top.mkv"

    children = db.ms_children(int(folder2024["id"]))
    assert [c["name"] for c in children] == ["生日"]
    videos = db.ms_children(int(children[0]["id"]))
    assert len(videos) == 1
    video = videos[0]
    assert video["type"] == "video" and video["name"] == "吹蜡烛"
    assert video["tmdb_id"] is None
    assert "media-images/local/" in video["thumb_path"]
    subs = db.ms_list_subtitles(int(video["id"]))
    assert len(subs) == 1 and subs[0]["language"] == "chi"

    # DTO：Folder/Video 类型、ImageTags、MediaSources、CollectionType
    folder_dto = item_dto(folder2024, "srv")
    assert folder_dto["Type"] == "Folder" and folder_dto["IsFolder"] is True
    assert set(folder_dto["ImageTags"]) >= {"Primary", "Logo", "Thumb"}
    video_dto = item_dto(video, "srv", include_media_sources=True)
    assert video_dto["Type"] == "Video"
    assert video_dto["ImageTags"].keys() == {"Thumb"}
    assert video_dto["MediaSources"][0]["Path"] == video["source_path"]
    assert library_dto(db.ms_get_library(lib), "srv")[
        "CollectionType"] == "homevideos"

    # 删除文件重扫：视频与空文件夹一并清理（挂载根即时删除）
    (root / "2024" / "生日" / "吹蜡烛.mp4").unlink()
    report = ms_runtime.scan_library(lib)
    assert report["deleted"] == 3
    rows, _ = db.ms_query_items(library_id=lib, recursive=True, limit=None)
    assert [(r["type"], r["name"]) for r in rows] == [("video", "顶层")]


async def test_homevideos_cloud_root_two_round_missing(ms_db, tmp_path):
    root = "/media/光鸭云盘/家庭"
    lib = ms_db.ms_create_library(
        {"name": "家庭", "path": root, "lib_type": "homevideos"})
    library = ms_db.ms_get_library(lib)
    media = f"{root}/2024/生日/吹蜡烛.strm"

    def listing(files):
        async def fetch_source(path):
            return "https://example.com/cloud.mkv"

        return SimpleNamespace(
            media_files=files, subtitles={}, meta_files={},
            file_meta={media: {"file_id": "f1", "size": 10, "mtime": 1.0}},
            fetch_source=fetch_source, dir_count=2, request_count=1,
            cache_hits=0)

    report = await scanner_mod.scan_library_async(
        ms_db, library, tmp_path / "data",
        root_listings={root: listing([media])})
    assert report["folders"] == 2 and report["videos"] == 1
    rows, _ = ms_db.ms_query_items(library_id=lib, recursive=True, limit=None)
    video = next(r for r in rows if r["type"] == "video")
    assert video["name"] == "吹蜡烛"
    assert video["source_path"] == "https://example.com/cloud.mkv"
    assert video["cloud_file_id"] == "f1"
    folder = next(r for r in rows if r["name"] == "生日")
    assert int(video["parent_id"]) == int(folder["id"])

    # 云盘根删除双保险：首轮标记、次轮删除
    report = await scanner_mod.scan_library_async(
        ms_db, library, tmp_path / "data",
        root_listings={root: listing([])})
    assert report["deleted"] == 0 and report["missing_pending"] == 3
    report = await scanner_mod.scan_library_async(
        ms_db, library, tmp_path / "data",
        root_listings={root: listing([])})
    assert report["deleted"] == 3
    assert ms_db.ms_count_items(library_id=lib) == 0


def test_image_policy_normalize_and_db_helpers(ms_db):
    assert meta_mod.normalize_image_policy(None) == \
        meta_mod.default_image_policy()
    policy = meta_mod.normalize_image_policy({
        "primary": False, "logo": "local",
        "thumb": {"enabled": True, "source": "bogus"},
        "unknown": {"enabled": False}})
    assert policy["primary"] == {"enabled": False, "source": "both"}
    assert policy["logo"] == {"enabled": True, "source": "local"}
    assert policy["thumb"] == {"enabled": True, "source": "both"}
    assert policy["backdrop"] == {"enabled": True, "source": "both"}
    assert not meta_mod.image_policy_allows(policy, "primary", "local")
    assert meta_mod.image_policy_allows(policy, "logo", "local")
    assert not meta_mod.image_policy_allows(policy, "logo", "tmdb")

    lib = ms_db.ms_create_library(
        {"name": "电影", "path": "/m", "lib_type": "movies",
         "image_policy": {"logo": {"enabled": False, "source": "tmdb"}}})
    stored = ms_db.ms_library_image_policy(lib)
    assert stored["logo"] == {"enabled": False, "source": "tmdb"}
    assert stored["primary"]["enabled"] is True
    updated = ms_db.ms_set_library_image_policy(
        lib, {"thumb": "local"})
    assert updated["thumb"] == {"enabled": True, "source": "local"}
    assert ms_db.ms_library_image_policy(
        ms_db.ms_get_library(lib))["thumb"]["source"] == "local"
    assert json.loads(
        ms_db.ms_get_library(lib)["image_policy_json"])["thumb"][
            "source"] == "local"


def test_logo_thumb_local_priority_and_policy_scan(
        ms_runtime, fake_meta, tmp_path):
    movies_root, _tv = build_library_tree(tmp_path)
    movie_dir = movies_root / "测试电影 (2024) {tmdb-1}"
    (movie_dir / "logo.png").write_bytes(b"\x89PNGlocal-logo")
    (movie_dir / "landscape.jpg").write_bytes(b"\xff\xd8local-thumb")
    fake_meta.movies[1].logo_path = "/logo1.png"
    fake_meta.movies[1].thumb_path = "/thumb1.jpg"
    lib = ms_runtime.db.ms_create_library(
        {"name": "电影", "path": str(movies_root), "lib_type": "movies"})
    ms_runtime.scan_library(lib)
    db = ms_runtime.db
    rows, _ = db.ms_query_items(library_id=lib, recursive=True, limit=None)
    movie = next(r for r in rows if r["tmdb_id"] == 1)
    # 本地 logo/thumb 优先于 TMDB
    assert "media-images/local/" in movie["logo_path"]
    assert "media-images/local/" in movie["thumb_path"]
    assert "tmdb-movie-1-poster" in movie["poster_path"]
    old_poster, old_thumb, old_backdrop = (
        movie["poster_path"], movie["thumb_path"], movie["backdrop_path"])

    # 策略：海报关、logo 仅 TMDB、thumb 关、背景仅本地（无本地图）
    (movie_dir / "poster.jpg").write_bytes(b"\xff\xd8new-local-poster")
    db.ms_set_library_image_policy(lib, {
        "primary": {"enabled": False, "source": "both"},
        "backdrop": {"enabled": True, "source": "local"},
        "logo": {"enabled": True, "source": "tmdb"},
        "thumb": {"enabled": False, "source": "both"},
    })
    ms_runtime.scan_library(lib)
    movie = db.ms_get_item(int(movie["id"]))
    assert movie["poster_path"] == old_poster  # 关：不更新
    assert movie["thumb_path"] == old_thumb  # 关：不更新
    assert movie["backdrop_path"] == old_backdrop  # 仅本地且无图：保留
    assert "tmdb-movie-1-logo" in movie["logo_path"]  # 仅 TMDB


def test_tmdb_detail_images_parse():
    meta = meta_from_detail({
        "id": 9, "title": "片", "release_date": "2024-01-01",
        "images": {
            "logos": [
                {"file_path": "/en.png", "iso_639_1": "en"},
                {"file_path": "/zh.png", "iso_639_1": "zh"}],
            "backdrops": [
                {"file_path": "/bg.jpg", "iso_639_1": None}],
        }}, "movie")
    assert meta.logo_path == "/zh.png"
    assert meta.thumb_path == "/bg.jpg"


def test_emby_homevideos_and_logo_thumb_images(
        ms_runtime, fake_meta, tmp_path):
    root = _home_tree(tmp_path)
    home_lib = ms_runtime.db.ms_create_library(
        {"name": "家庭", "path": str(root), "lib_type": "homevideos"})
    ms_runtime.scan_library(home_lib)
    admin = ms_runtime.db.ms_create_user(
        {"name": "davide", "password": "secret123", "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        auth = client.post("/Users/AuthenticateByName", json={
            "Username": "davide", "Pw": "secret123"}).json()
        headers = {"X-Emby-Token": auth["AccessToken"]}
        views = client.get(
            f"/Users/{admin}/Views", headers=headers).json()["Items"]
        home_view = next(
            v for v in views if v["CollectionType"] == "homevideos")
        top = client.get(
            f"/Users/{admin}/Items?ParentId={home_view['Id']}",
            headers=headers).json()
        assert top["TotalRecordCount"] == 2
        folder = next(i for i in top["Items"] if i["Type"] == "Folder")
        assert set(folder["ImageTags"]) >= {"Primary", "Logo", "Thumb"}
        children = client.get(
            f"/Users/{admin}/Items?ParentId={folder['Id']}",
            headers=headers).json()["Items"]
        assert [c["Type"] for c in children] == ["Folder"]
        videos = client.get(
            f"/Users/{admin}/Items?ParentId={home_view['Id']}"
            "&Recursive=true&IncludeItemTypes=Video",
            headers=headers).json()["Items"]
        assert {v["Name"] for v in videos} == {"吹蜡烛", "顶层"}
        video = next(v for v in videos if v["Name"] == "吹蜡烛")
        assert video["ImageTags"].keys() == {"Thumb"}
        detail = client.get(
            f"/Users/{admin}/Items/{video['Id']}",
            headers=headers).json()
        assert detail["MediaSources"][0]["Path"].endswith("吹蜡烛.mp4")
        info = client.post(
            f"/Items/{video['Id']}/PlaybackInfo", headers=headers)
        assert info.status_code == 200, info.text
        assert info.json()["MediaSources"][0]["DirectStreamUrl"]
        stream = client.get(
            f"/Videos/{video['Id']}/stream", headers=headers)
        assert stream.status_code == 200
        assert len(stream.content) == 2048
        for image_type in ("Logo", "Thumb", "Primary"):
            resp = client.get(
                f"/Items/{folder['Id']}/Images/{image_type}",
                headers=headers)
            assert resp.status_code == 200, image_type
            assert resp.content
        resp = client.get(
            f"/Items/{video['Id']}/Images/Thumb", headers=headers)
        assert resp.status_code == 200 and resp.content
        folders = client.get(
            "/Library/VirtualFolders", headers=headers).json()
        home_folder = next(
            f for f in folders if f["Name"] == "家庭")
        assert home_folder["CollectionType"] == "homevideos"
        assert home_folder["LibraryOptions"][
            "EnableInternetProviders"] is False


def test_panel_create_homevideos_and_policy_endpoint(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    with TestClient(app) as client:
        resp = client.post("/setup", data={
            "username": "admin", "password": "secret123",
            "confirm": "secret123"}, follow_redirects=False)
        assert resp.status_code == 303, resp.text
        root = tmp_path / "home"
        root.mkdir()
        resp = client.post("/settings/media-server/libraries", data={
            "name": "家庭", "lib_type": "homevideos",
            "root_paths": str(root),
            "image_policy_present": "1",
            "image_policy_primary_enabled": "1",
            "image_policy_primary_source": "local",
            "image_policy_backdrop_source": "both",
            "image_policy_logo_enabled": "1",
            "image_policy_logo_source": "both",
            "image_policy_thumb_source": "tmdb",
        }, follow_redirects=False)
        assert resp.status_code == 303, resp.text
        libs = app.state.db.ms_list_libraries()
        assert len(libs) == 1
        assert libs[0]["lib_type"] == "homevideos"
        policy = app.state.db.ms_library_image_policy(libs[0])
        assert policy["primary"] == {"enabled": True, "source": "local"}
        assert policy["backdrop"]["enabled"] is False
        assert policy["thumb"] == {"enabled": False, "source": "tmdb"}

        page = client.get("/media-server")
        assert page.status_code == 200
        assert "家庭视频" in page.text
        assert "图像策略" in page.text

        resp = client.post(
            f"/media-server/libraries/{libs[0]['id']}/image-policy",
            json={"image_policy": {
                "thumb": {"enabled": True, "source": "both"}}})
        assert resp.status_code == 200, resp.text
        assert resp.json()["image_policy"]["thumb"] == {
            "enabled": True, "source": "both"}


def test_image_columns_lazy_migration(tmp_path):
    path = tmp_path / "old.db"
    db = Database(path)
    db.execute("ALTER TABLE ms_items DROP COLUMN logo_path")
    db.execute("ALTER TABLE ms_items DROP COLUMN thumb_path")
    db.execute("ALTER TABLE ms_libraries DROP COLUMN image_policy_json")
    assert scanner_mod.ensure_image_columns(db) is True
    item_cols = {r["name"] for r in db.query_all(
        "PRAGMA table_info(ms_items)")}
    lib_cols = {r["name"] for r in db.query_all(
        "PRAGMA table_info(ms_libraries)")}
    assert {"logo_path", "thumb_path"} <= item_cols
    assert "image_policy_json" in lib_cols
    db.close()
    # 重开走 db 层迁移同样补齐
    db = Database(path)
    db.execute("ALTER TABLE ms_items DROP COLUMN logo_path")
    db.close()
    db = Database(path)
    item_cols = {r["name"] for r in db.query_all(
        "PRAGMA table_info(ms_items)")}
    assert "logo_path" in item_cols
    db.close()


def test_image_maint_references_include_logo_thumb(ms_db):
    from app.mediaserver.image_maint import collect_references

    lib = ms_db.ms_create_library(
        {"name": "电影", "path": "/m", "lib_type": "movies"})
    ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "片",
        "path": "/m/a.strm",
        "logo_path": "media-images/tmdb-movie-1-logo.jpg",
        "thumb_path": "media-images/tmdb-movie-1-thumb.jpg"})
    refs = collect_references(ms_db)["refs"]
    assert "media-images/tmdb-movie-1-logo.jpg" in refs
    assert "media-images/tmdb-movie-1-thumb.jpg" in refs
