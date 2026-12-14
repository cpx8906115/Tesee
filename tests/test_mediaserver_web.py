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


# ---------------------------------------------------------------------------
# 媒体第 1 批子任务 B：流派筛选 / 选版本 / 本地相似 / 编码预判
# ---------------------------------------------------------------------------

def _bare_client(runtime):
    """未扫描样本库的裸客户端（流派/相似造数隔离，避免跨库串扰）。"""
    app = FastAPI()
    app.state.db = runtime.db
    app.state.settings = runtime.settings
    app.state.data_dir = runtime.data_dir
    app.state.mediaserver = runtime
    app.include_router(router)
    return TestClient(app)


def _seed_genre_library(runtime):
    """造一座含多版本双源的电影库，返回 (lib_id, ids)。"""
    from app.mediaserver import web as media_web

    media_web._list_cache.clear()
    db = runtime.db
    lib_id = db.ms_create_library({
        "name": "流派库", "path": "/media/流派库", "lib_type": "movies"})

    def movie(name, tmdb_id, year, genres, source, rating=8.0, path=None):
        return db.ms_upsert_item({
            "library_id": lib_id, "type": "movie", "name": name,
            "sort_name": name, "tmdb_id": tmdb_id, "year": year,
            "genres": genres, "community_rating": rating,
            "path": path or f"/media/流派库/{name}.strm",
            "source_path": source,
            "added_at": "2026-12-10 00:00:00",
        })

    ids = {
        "alpha": movie("甲片", 101, 2024, ["剧情", "科幻"],
                       "/115open/电影/甲片.mkv"),
        # 甲片光鸭双源（同库同 tmdb）：流派计数/筛选按组只算一部
        "alpha_gy": movie("甲片", 101, 2024, ["剧情", "科幻"],
                          "/光鸭云盘/电影/甲片.mp4",
                          path="/media/光鸭/甲片.strm"),
        "beta": movie("乙片", 102, 2023, ["剧情"],
                      "/115open/电影/乙片.mp4", rating=7.5),
        "gamma": movie("丙片", 103, 1990, ["喜剧"],
                       "/115open/电影/丙片.mp4", rating=9.0),
        "delta": movie("丁片", 104, 2024, ["科幻", "动作"],
                       "/115open/电影/丁片.mp4", rating=8.5),
    }
    return lib_id, ids


def test_library_genre_facets_and_filter(ms_runtime):
    runtime = ms_runtime
    client = _bare_client(runtime)
    lib_id, ids = _seed_genre_library(runtime)

    facets = client.get(f"/media/api/libraries/{lib_id}/genres")
    assert facets.status_code == 200
    by_name = {g["name"]: g["count"] for g in facets.json()["genres"]}
    # 甲片双源按组计数：剧情=甲+乙=2，科幻=甲+丁=2，喜剧/动作各 1
    assert by_name == {"剧情": 2, "科幻": 2, "喜剧": 1, "动作": 1}
    assert client.get("/media/api/libraries/999/genres").status_code == 404

    drama = client.get(
        f"/media/api/libraries/{lib_id}?genre=剧情").json()
    assert drama["genre"] == "剧情"
    assert drama["total"] == 2
    assert {item["name"] for item in drama["items"]} == {"甲片", "乙片"}
    assert {g["name"] for g in drama["genres"]} == set(by_name)
    # 分页在过滤后进行
    page = client.get(
        f"/media/api/libraries/{lib_id}?genre=剧情&start=1&limit=1").json()
    assert page["total"] == 2 and len(page["items"]) == 1
    # 无此流派：空结果而非全库
    none = client.get(
        f"/media/api/libraries/{lib_id}?genre=恐怖").json()
    assert none["total"] == 0 and none["items"] == []
    # 流派 + 搜索叠加
    both = client.get(
        f"/media/api/libraries/{lib_id}?genre=科幻&search=丁").json()
    assert both["total"] == 1
    assert both["items"][0]["name"] == "丁片"
    # 不带流派行为不变
    plain = client.get(f"/media/api/libraries/{lib_id}").json()
    assert plain["total"] == 4 and plain["genre"] == ""


def test_browser_playability_rules():
    from app.mediaserver.web import browser_playability

    ok = browser_playability("mp4", "h264", "aac")
    assert ok["level"] == "ok" and ok["playable"] is True
    assert "浏览器可直接播放" in ok["message"]

    blocked = browser_playability("avi", "mpeg4", "mp3")
    assert blocked["level"] == "blocked" and blocked["playable"] is False
    assert "大概率无法播放" in blocked["message"]
    assert "SenPlayer" in blocked["message"]

    # MKV+HEVC+DTS：通用判 warn，Safari 判 blocked，Firefox HEVC blocked
    warn = browser_playability("mkv", "hevc", "dts")
    assert warn["level"] == "warn" and "可能无声" in warn["message"]
    safari = browser_playability(
        "mkv", "h264", "aac",
        user_agent="Mozilla/5.0 (iPhone) AppleWebKit/605 Safari/604")
    assert safari["level"] == "blocked" and "Safari" in safari["message"]
    firefox = browser_playability(
        "mp4", "hevc", "aac", user_agent="Mozilla/5.0 Firefox/128")
    assert firefox["level"] == "blocked"
    chrome_hevc = browser_playability(
        "mp4", "hevc", "aac",
        user_agent="Mozilla/5.0 Chrome/130 Safari/537")
    assert chrome_hevc["level"] == "warn"

    unknown = browser_playability("", "", "")
    assert unknown["level"] == "unknown" and unknown["playable"] is None
    assert "未能预判" in unknown["message"]
    # 音频不支持只降 warn，不误判 blocked
    audio_only = browser_playability("mp4", "h264", "truehd")
    assert audio_only["level"] == "warn"


def test_detail_versions_and_playability(ms_runtime):
    runtime = ms_runtime
    client = _bare_client(runtime)
    lib_id, ids = _seed_genre_library(runtime)
    db = runtime.db
    # 甲片 115 版：MKV HEVC+DTS 真实流；光鸭版：MP4 H264+AAC
    db.ms_set_media_streams(ids["alpha"], [
        {"Type": "Video", "Codec": "hevc", "Index": 0, "Width": 3840,
         "Height": 2160, "IsDefault": True},
        {"Type": "Audio", "Codec": "dts", "Index": 1, "IsDefault": True},
    ], container="mkv", size_bytes=20_000_000_000, source="test")
    db.ms_set_media_streams(ids["alpha_gy"], [
        {"Type": "Video", "Codec": "h264", "Index": 0, "Width": 1920,
         "Height": 1080, "IsDefault": True},
        {"Type": "Audio", "Codec": "aac", "Index": 1, "IsDefault": True},
    ], container="mp4", size_bytes=5_000_000_000, source="test")

    detail = client.get(f"/media/api/items/{ids['alpha']}").json()
    versions = detail["versions"]
    assert len(versions) == 2
    assert detail["item"]["version_count"] == 2
    assert detail["item"]["versions"] == versions
    by_id = {v["id"]: v for v in versions}
    gy = by_id[ids["alpha_gy"]]
    assert gy["container"] == "mp4" and gy["video_codec"] == "h264"
    assert gy["playability"]["level"] == "ok"
    assert gy["stream_url"].endswith(
        f"media_source_id={ids['alpha_gy']}")
    main = by_id[ids["alpha"]]
    assert main["resolution"] == "4K"
    assert main["playability"]["level"] == "warn"
    assert "DTS" in main["playability"]["message"]
    # 主版本（2160）排首位，playback 为主版本预判
    assert versions[0]["is_primary"] is True
    assert detail["playback"] == versions[0]["playability"]
    # 传副版本 id 也返回同一组
    detail2 = client.get(f"/media/api/items/{ids['alpha_gy']}").json()
    assert len(detail2["versions"]) == 2
    # 单版本条目也给一份 versions + playback（文件名无编码标记判 unknown
    # 或按容器预判，不冒充可播）
    single = client.get(f"/media/api/items/{ids['beta']}").json()
    assert len(single["versions"]) == 1
    assert single["versions"][0]["container"] == "mp4"
    assert single["playback"]["level"] == "unknown"


def test_detail_similar_local(ms_runtime):
    runtime = ms_runtime
    client = _bare_client(runtime)
    lib_id, ids = _seed_genre_library(runtime)
    db = runtime.db
    # 甲/乙共同演职员；丙与甲无共同流派无共同演职员不应推荐
    person_id = db.ms_upsert_person(9001, "演员甲")
    for item_id in (ids["alpha"], ids["beta"]):
        db.ms_set_item_people(item_id, [{
            "person_id": person_id, "role": "主演", "kind": "Actor",
            "sort_order": 0}])

    detail = client.get(f"/media/api/items/{ids['alpha']}").json()
    similar = detail["similar"]
    names = [item["name"] for item in similar]
    assert "甲片" not in names  # 不推自己/双源副本
    assert "丙片" not in names  # 无共同流派/演职员
    assert set(names) == {"乙片", "丁片"}
    # 乙片：共同流派剧情 + 共同演职员，分高于仅共同科幻的丁片
    assert names[0] == "乙片"
    beta = similar[0]
    assert beta["shared_genres"] == ["剧情"]
    assert beta["shared_people"] == ["演员甲"]
    assert any("共同演职员" in r for r in beta["similar_reasons"])
    assert any("共同流派" in r for r in beta["similar_reasons"])
    assert beta["similar_score"] > similar[1]["similar_score"]
    # 无流派无演职员的条目不硬凑推荐
    lonely = db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "name": "孤片",
        "sort_name": "孤片", "tmdb_id": 105, "year": 2024,
        "genres": [], "path": "/media/流派库/孤片.strm",
        "source_path": "/115open/电影/孤片.mp4"})
    lonely_detail = client.get(f"/media/api/items/{lonely}").json()
    assert lonely_detail["similar"] == []
