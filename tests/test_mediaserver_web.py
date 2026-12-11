"""媒体服务端网页端 JSON API 测试（裸 FastAPI app + state.mediaserver）。"""

from __future__ import annotations

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

from app.mediaserver.web import router
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)


@pytest.fixture()
def web(ms_runtime, tmp_path):
    scan_sample_libraries(ms_runtime, tmp_path)
    app = FastAPI()
    app.state.db = ms_runtime.db
    app.state.settings = ms_runtime.settings
    app.state.data_dir = ms_runtime.data_dir
    app.state.mediaserver = ms_runtime
    app.include_router(router)
    return TestClient(app), ms_runtime


def test_home_and_library_items(web):
    client, _runtime = web
    home = client.get("/media/api/home")
    assert home.status_code == 200
    data = home.json()
    assert len(data["libraries"]) == 2
    assert data["resume"] == []
    assert len(data["recent"]) == 3  # 聚合：2 电影 + 1 剧（3 集并一张卡）
    assert data["recent_total"] == 3
    series_card = [r for r in data["recent"] if r["type"] == "series"][0]
    assert series_card["recent_label"] == "更新至 E3"
    recent_page = client.get("/media/api/recent?start=1&limit=2").json()
    assert recent_page["total"] == 3
    assert len(recent_page["items"]) == 2
    assert not ({r["id"] for r in recent_page["items"]}
                & {data["recent"][0]["id"]})

    movie_lib = [lib for lib in data["libraries"]
                 if lib["lib_type"] == "movies"][0]
    listing = client.get(f"/media/api/libraries/{movie_lib['id']}")
    assert listing.status_code == 200
    assert listing.json()["total"] == 2
    page = client.get(
        f"/media/api/libraries/{movie_lib['id']}?start=1&limit=1")
    assert len(page.json()["items"]) == 1
    assert client.get("/media/api/libraries/999").status_code == 404


def test_item_detail_seasons_episodes(web):
    client, runtime = web
    series, _ = runtime.db.ms_query_items(types=["series"], recursive=True)
    series_id = int(series[0]["id"])
    detail = client.get(f"/media/api/items/{series_id}").json()
    assert detail["item"]["type"] == "series"
    assert len(detail["seasons"]) == 1
    episodes = detail["seasons"][0]["episodes"]
    assert [e["episode_no"] for e in episodes] == [1, 2, 3]
    assert episodes[0]["playable"] is True
    assert episodes[0]["stream_url"] == f"/media/stream/{episodes[0]['id']}"

    ep_detail = client.get(f"/media/api/items/{episodes[0]['id']}").json()
    assert ep_detail["next_episode"]["episode_no"] == 2
    assert len(ep_detail["subtitles"]) == 1
    sub = client.get(ep_detail["subtitles"][0]["url"])
    assert sub.status_code == 200 and "第一集" in sub.text


def test_image_and_stream(web):
    client, runtime = web
    movies, _ = runtime.db.ms_query_items(
        recursive=True, search="本地电影")
    local_id = int(movies[0]["id"])
    image = client.get(f"/media/api/items/{local_id}/image/Primary")
    assert image.status_code == 200
    assert image.content.startswith(b"\xff\xd8")
    assert client.get(
        f"/media/api/items/{local_id}/image/Logo").status_code == 404

    stream = client.get(
        f"/media/stream/{local_id}", headers={"Range": "bytes=0-9"})
    assert stream.status_code == 206 and len(stream.content) == 10

    episodes, _ = runtime.db.ms_query_items(
        recursive=True, types=["episode"], limit=None)
    ep1 = [e for e in episodes if e["episode_no"] == 1][0]
    redirect = client.get(
        f"/media/stream/{ep1['id']}", follow_redirects=False)
    assert redirect.status_code == 302
    assert redirect.headers["location"].startswith("https://example.com/")


def test_progress_requires_user_then_updates(web):
    client, runtime = web
    movies, _ = runtime.db.ms_query_items(
        recursive=True, search="测试电影")
    movie_id = int(movies[0]["id"])
    resp = client.post(f"/media/api/items/{movie_id}/progress", json={
        "position_ticks": 1000, "event": "progress"})
    assert resp.status_code == 409
    assert resp.json()["error"] == "no_media_user"

    runtime.db.ms_create_user({"name": "davide", "password": "secret123"})
    resp = client.post(f"/media/api/items/{movie_id}/progress", json={
        "position_ticks": 5000, "event": "progress"})
    assert resp.status_code == 200
    assert resp.json()["playstate"]["position_ticks"] == 5000
    home = client.get("/media/api/home").json()
    assert [r["id"] for r in home["resume"]] == [movie_id]

    runtime_ticks = 100 * 60 * 10_000_000
    resp = client.post(f"/media/api/items/{movie_id}/progress", json={
        "position_ticks": int(runtime_ticks * 0.95), "event": "stopped"})
    assert resp.json()["playstate"]["played"] is True
    assert resp.json()["playstate"]["position_ticks"] == 0
    bad = client.post(f"/media/api/items/{movie_id}/progress", json={
        "position_ticks": 0, "event": "bogus"})
    assert bad.status_code == 400
