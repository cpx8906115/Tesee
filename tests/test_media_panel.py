"""媒体服务端单独面板（/media-server）与性能优化测试。

覆盖：面板鉴权与渲染、根目录保存、扫描触发、用户新建/改密/
删除保护、API Key 新建/吊销、播放活动、列表缓存命中与失效、
图片 Cache-Control/ETag、剧集详情批量查询、状态接口。
"""
from __future__ import annotations

import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.settings_center import hash_password, verify_password  # noqa: E402

PASSWORD = "panel-test-pass"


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


def make_library(app, name="电影", path="/media/电影"):
    return int(app.state.db.ms_create_library(
        {"name": name, "path": path, "lib_type": "movies"}))


def make_user(app, name="davide", password="secret123"):
    return int(app.state.db.ms_create_user(
        {"name": name, "password_hash": hash_password(password)}))


def make_item(app, library_id, name, item_type="movie", **extra):
    data = {
        "library_id": library_id,
        "type": item_type,
        "name": name,
        "path": f"/media/电影/{name}.strm"
        if item_type in ("movie", "episode") else f"/media/电影/{name}",
        "added_at": "2026-12-10 00:00:00",
    }
    data.update(extra)
    return int(app.state.db.ms_upsert_item(data))


class FakeRuntime:
    port = 8140
    listening = True

    def __init__(self):
        self.scanned = []
        self.scanned_all = 0
        self.backfill_started = 0

    def enabled(self):
        return True

    def scan_library_async(self, library_id):
        self.scanned.append(int(library_id))
        return {"library_id": int(library_id), "status": "started"}

    async def request_scan_all(self, source="notify"):
        self.scanned_all += 1
        return []

    def start_people_backfill(self):
        self.backfill_started += 1
        return True

    def scan_status(self):
        return {
            "running": False, "libraries": {}, "last_report": None,
            "listening": True, "port": 8140, "enabled": True,
            "auto_scan": {"last_at": "2026-12-10 10:00:00",
                          "next_at": "2026-12-10 16:00:00",
                          "last_result": "ok"},
            "people_backfill": {"works": 3, "fetched": 1, "pending": 2,
                                "people": 5, "links": 7,
                                "running": False, "last_run_at": "",
                                "last_result": {}},
        }


def test_panel_requires_login(app):
    with TestClient(app) as c:
        resp = c.get("/media-server", follow_redirects=False)
        assert resp.status_code == 303
        assert "/setup" in resp.headers["location"] or \
            "/login" in resp.headers["location"]


def test_panel_renders(app, client):
    lib_id = make_library(app)
    make_item(app, lib_id, "测试电影")
    make_user(app)
    app.state.mediaserver = FakeRuntime()
    resp = client.get("/media-server")
    assert resp.status_code == 200, resp.text
    assert "媒体服务端" in resp.text
    assert "待确认" in resp.text  # 第2批：面板列待确认条目
    assert "测试电影" in resp.text
    assert "电影" in resp.text
    assert "davide" in resp.text
    assert "/settings#media-server" in resp.text
    assert 'href="/media-server"' in resp.text  # 侧边栏入口


def test_panel_status_api(app, client):
    lib_id = make_library(app)
    make_item(app, lib_id, "片一")
    app.state.mediaserver = FakeRuntime()
    resp = client.get("/media-server/api/status")
    assert resp.status_code == 200
    data = resp.json()
    assert data["counts"]["movie"] == 1
    assert data["port"] == 8140
    assert data["libraries"][0]["id"] == lib_id
    assert data["libraries"][0]["item_count"] == 1
    assert data["people"]["works"] == 3
    assert "image_dir" in data


def test_panel_roots_update(app, client):
    lib_id = make_library(app)
    resp = client.post(
        f"/media-server/libraries/{lib_id}/roots",
        data={"root_paths": "/media/电影\n/media/光鸭云盘/电影"},
        follow_redirects=False)
    assert resp.status_code == 303
    lib = app.state.db.ms_get_library(lib_id)
    assert app.state.db.ms_library_roots(lib) == [
        "/media/电影", "/media/光鸭云盘/电影"]
    resp = client.post(
        f"/media-server/libraries/{lib_id}/roots",
        data={"root_paths": "relative/path"}, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]


def test_panel_scan_trigger(app, client):
    lib_id = make_library(app)
    fake = FakeRuntime()
    app.state.mediaserver = fake
    resp = client.post(
        f"/media-server/libraries/{lib_id}/scan", follow_redirects=False)
    assert resp.status_code == 303
    assert fake.scanned == [lib_id]
    resp = client.post("/media-server/scan-all", follow_redirects=False)
    assert resp.status_code == 303
    assert fake.scanned_all == 1
    resp = client.post("/media-server/people-backfill",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert fake.backfill_started == 1


def test_panel_user_lifecycle(app, client):
    only_id = make_user(app, name="only")
    # 最后一个用户禁止删除
    resp = client.post(
        f"/media-server/users/{only_id}/delete", follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    assert app.state.db.ms_get_user(only_id) is not None
    # 新建
    resp = client.post(
        "/media-server/users",
        data={"name": "second", "password": "pass1234"},
        follow_redirects=False)
    assert resp.status_code == 303
    second = app.state.db.ms_get_user_by_name("second")
    assert second is not None
    assert verify_password("pass1234", second["password_hash"])
    # 改密
    resp = client.post(
        f"/media-server/users/{second['id']}/password",
        data={"password": "newpass99"}, follow_redirects=False)
    assert resp.status_code == 303
    second = app.state.db.ms_get_user(int(second["id"]))
    assert verify_password("newpass99", second["password_hash"])
    # 删除（此时非最后一个）
    resp = client.post(
        f"/media-server/users/{second['id']}/delete",
        follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.db.ms_get_user(int(second["id"])) is None


def test_panel_api_key_lifecycle(app, client):
    resp = client.post(
        "/media-server/api-keys", data={"name": "panel-key"},
        follow_redirects=False)
    assert resp.status_code == 303
    keys = app.state.db.ms_list_api_keys()
    assert len(keys) == 1 and keys[0]["name"] == "panel-key"
    page = client.get("/media-server")
    assert "panel-key" in page.text
    assert "明文" in page.text  # 明文仅显示一次
    page2 = client.get("/media-server")
    assert "仅显示一次" not in page2.text
    resp = client.post(
        f"/media-server/api-keys/{keys[0]['id']}/revoke",
        follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.db.ms_list_api_keys() == []


def test_panel_playback_activity(app, client):
    lib_id = make_library(app)
    item_id = make_item(app, lib_id, "活动片", runtime_ticks=10_000_000 * 600)
    user_id = make_user(app)
    app.state.db.ms_upsert_playstate(
        user_id, item_id, position_ticks=10_000_000 * 300,
        play_count=1, played=False,
        last_played_at="2026-12-10 20:00:00")
    app.state.mediaserver = FakeRuntime()
    page = client.get("/media-server")
    assert "活动片" in page.text
    assert "50%" in page.text
    status = client.get("/media-server/api/status").json()
    assert status["playback"]["resumable"] == 1


def test_library_list_cache_hit_and_invalidation(app, client):
    lib_id = make_library(app)
    make_item(app, lib_id, "缓存片一")
    first = client.get(f"/media/api/libraries/{lib_id}")
    assert first.status_code == 200
    assert first.headers.get("x-cache") == "MISS"
    assert first.headers.get("cache-control") == "private, max-age=30"
    second = client.get(f"/media/api/libraries/{lib_id}")
    assert second.headers.get("x-cache") == "HIT"
    assert second.json()["total"] == 1
    # 条目写操作 bump 代际 → 缓存失效
    make_item(app, lib_id, "缓存片二")
    third = client.get(f"/media/api/libraries/{lib_id}")
    assert third.headers.get("x-cache") == "MISS"
    assert third.json()["total"] == 2
    # 演职员回填标记不冲列表缓存（代际分域）
    client.get(f"/media/api/libraries/{lib_id}")
    app.state.db.ms_mark_people_fetched(1)
    fourth = client.get(f"/media/api/libraries/{lib_id}")
    assert fourth.headers.get("x-cache") == "HIT"


def test_image_cache_headers_and_etag(app, client, tmp_path):
    lib_id = make_library(app)
    images = Path(app.state.data_dir) / "media-images"
    images.mkdir(parents=True, exist_ok=True)
    poster = images / "poster-test.jpg"
    poster.write_bytes(b"\xff\xd8\xff" + b"x" * 64)
    item_id = make_item(app, lib_id, "图片片",
                        poster_path="media-images/poster-test.jpg")
    resp = client.get(f"/media/api/items/{item_id}/image/Primary")
    assert resp.status_code == 200, resp.text
    assert resp.headers.get("cache-control") == "public, max-age=604800"
    etag = resp.headers.get("etag")
    assert etag
    resp2 = client.get(
        f"/media/api/items/{item_id}/image/Primary",
        headers={"If-None-Match": etag})
    assert resp2.status_code == 304


def test_series_detail_batch(app, client):
    lib_id = make_library(app, name="剧集", path="/media/剧集")
    series_id = make_item(app, lib_id, "测试剧", item_type="series",
                          path="/media/剧集/测试剧")
    for season_no in (1, 2, 3):
        season_id = make_item(
            app, lib_id, f"第{season_no}季", item_type="season",
            parent_id=series_id, season_no=season_no,
            path=f"/media/剧集/测试剧/Season {season_no}")
        for ep_no in (1, 2):
            make_item(
                app, lib_id, f"S{season_no}E{ep_no}", item_type="episode",
                parent_id=season_id, season_no=season_no,
                episode_no=ep_no,
                path=f"/media/剧集/测试剧/S{season_no}E{ep_no}.strm")
    resp = client.get(f"/media/api/items/{series_id}")
    assert resp.status_code == 200, resp.text
    seasons = resp.json()["seasons"]
    assert len(seasons) == 3
    assert all(len(s["episodes"]) == 2 for s in seasons)
    # 网页详情同样组装完整
    page = client.get(f"/media/items/{series_id}")
    assert page.status_code == 200
    assert "S3E2" in page.text


def test_people_effective_inheritance(app, client):
    lib_id = make_library(app, name="剧集", path="/media/剧集")
    series_id = make_item(app, lib_id, "人物剧", item_type="series",
                          path="/media/剧集/人物剧", tmdb_id=42)
    season_id = make_item(
        app, lib_id, "第1季", item_type="season", parent_id=series_id,
        season_no=1, path="/media/剧集/人物剧/Season 1")
    ep_id = make_item(
        app, lib_id, "E1", item_type="episode", parent_id=season_id,
        season_no=1, episode_no=1, path="/media/剧集/人物剧/E1.strm")
    person_id = app.state.db.ms_upsert_person(7, "演员甲")
    app.state.db.ms_set_item_people(series_id, [{
        "person_id": person_id, "role": "主角", "kind": "Actor",
        "sort_order": 0}])
    people = app.state.db.ms_get_item_people_effective(ep_id)
    assert len(people) == 1 and people[0]["name"] == "演员甲"
