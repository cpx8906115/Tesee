"""多版本合并测试：双源同集/同片在 DTO/接口层分组为一个条目多
MediaSources，进度落主条目，计数按组；媒体服务端 stream 落
redia_play_records（仪表盘今日播放/直链命中率口径）。"""

from __future__ import annotations

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

from app.mediaserver.emby_api import make_emby_app
from app.mediaserver.runtime import StreamDecision
from app.mediaserver.web import router as web_router
from app.redia.runtime import today_play_stats
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)

PASSWORD = "test1234"


def _streams(width: int, height: int) -> list[dict]:
    return [
        {"Type": "Video", "Codec": "hevc", "Index": 0, "Width": width,
         "Height": height, "IsDefault": True},
        {"Type": "Audio", "Codec": "aac", "Index": 1, "Channels": 2,
         "IsDefault": True},
    ]


def _seed_dual_source(runtime, tmp_path):
    """样本库上补 115/光鸭双源行：E1 双源（光鸭 2160 主版）、
    《测试电影》双源（原行 2160 主版）。返回关键 id 字典。"""
    db = runtime.db
    movie_lib, tv_lib, _reports = scan_sample_libraries(runtime, tmp_path)
    episodes, _ = db.ms_query_items(
        recursive=True, types=["episode"], limit=None)
    episodes.sort(key=lambda e: int(e["episode_no"] or 0))
    e1, e2 = episodes[0], episodes[1]
    series, _ = db.ms_query_items(recursive=True, types=["series"])
    series_id = int(series[0]["id"])
    movies, _ = db.ms_query_items(recursive=True, search="测试电影")
    movie = movies[0]

    # 原 E1 行视为 115 源（1080p 真实流）
    db.ms_set_media_streams(
        int(e1["id"]), _streams(1920, 1080), size_bytes=1_000_000_000,
        container="mkv", bitrate=8_000_000, source="test")
    # 光鸭源同集行（2160p，路径带光鸭标记）
    gy_e1_id = db.ms_upsert_item({
        "library_id": int(e1["library_id"]),
        "parent_id": int(e1["parent_id"]),
        "type": "episode",
        "name": str(e1["name"]),
        "sort_name": str(e1["sort_name"]),
        "season_no": int(e1["season_no"] or 1),
        "episode_no": 1,
        "runtime_ticks": int(e1["runtime_ticks"] or 0),
        "path": "/media/光鸭云盘/动漫/测试剧集/Season 1/S01E01.strm",
        "source_path": "/光鸭云盘/动漫/测试剧集/Season 1/S01E01.mkv",
        "poster_path": str(e1["poster_path"] or ""),
    })
    db.ms_set_media_streams(
        gy_e1_id, _streams(3840, 2160), size_bytes=4_000_000_000,
        container="mkv", bitrate=30_000_000, source="test")
    # 115 源路径补标记（来源标签用）
    db.execute(
        "UPDATE ms_items SET source_path=? WHERE id=?",
        ("/115open/动漫/测试剧集/Season 1/S01E01.mkv", int(e1["id"])))
    # 双源各自一条外挂字幕
    db.ms_replace_subtitles(int(e1["id"]), [{
        "path": "/subs/e1-115.srt", "language": "chi",
        "codec": "srt", "index_no": 0}])
    db.ms_replace_subtitles(gy_e1_id, [{
        "path": "/subs/e1-gy.srt", "language": "chi",
        "codec": "srt", "index_no": 0}])

    # 电影双源：原行 2160 主版，115 副版 1080
    db.ms_set_media_streams(
        int(movie["id"]), _streams(3840, 2160),
        size_bytes=20_000_000_000, container="mkv",
        bitrate=40_000_000, source="test")
    movie_alt_id = db.ms_upsert_item({
        "library_id": int(movie["library_id"]),
        "type": "movie",
        "name": str(movie["name"]),
        "sort_name": str(movie["sort_name"]),
        "tmdb_id": int(movie["tmdb_id"]),
        "year": movie.get("year"),
        "runtime_ticks": int(movie["runtime_ticks"] or 0),
        "path": "/media/115/电影/测试电影.strm",
        "source_path": "/115open/电影/测试电影.mkv",
        "poster_path": str(movie["poster_path"] or ""),
    })
    db.ms_set_media_streams(
        movie_alt_id, _streams(1920, 1080), size_bytes=5_000_000_000,
        container="mkv", bitrate=10_000_000, source="test")
    return {
        "movie_lib": movie_lib, "tv_lib": tv_lib,
        "series_id": series_id,
        "e1_115": int(e1["id"]), "e1_gy": gy_e1_id,
        "e2": int(e2["id"]),
        "movie": int(movie["id"]), "movie_alt": movie_alt_id,
    }


@pytest.fixture()
def emby(ms_runtime, tmp_path):
    ids = _seed_dual_source(ms_runtime, tmp_path)
    admin = ms_runtime.db.ms_create_user({
        "name": "alice", "password": PASSWORD, "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, ms_runtime, admin, ids


def _auth(client):
    resp = client.post("/Users/AuthenticateByName",
                       json={"Username": "alice", "Pw": PASSWORD})
    assert resp.status_code == 200, resp.text
    return {"X-Emby-Token": resp.json()["AccessToken"]}


def test_grouping_db_level(emby):
    _client, runtime, admin, ids = emby
    db = runtime.db
    # 内部行级查询保持原样（订阅缺集等不受影响）
    rows, _total = db.ms_query_items(
        recursive=True, types=["episode"], limit=None)
    assert len([r for r in rows if int(r["episode_no"] or 0) == 1]) == 2
    # 分组查询：E1 只出主条目（光鸭 2160），计数按组
    grouped, total, version_map = db.ms_query_items_grouped(
        recursive=True, types=["episode"], limit=None, user_id=admin)
    assert total == 3
    e1 = [r for r in grouped if int(r["episode_no"] or 0) == 1][0]
    assert int(e1["id"]) == ids["e1_gy"]
    assert [int(m["id"]) for m in version_map[ids["e1_gy"]]] == [
        ids["e1_gy"], ids["e1_115"]]
    # 电影按 tmdb 分组
    movies, mtotal, _vm = db.ms_query_items_grouped(
        recursive=True, types=["movie"], limit=None)
    assert mtotal == 2  # 测试电影（双源合并）+ 本地电影
    assert ids["movie_alt"] not in {int(m["id"]) for m in movies}
    # 副 id 解析主条目
    assert db.ms_version_primary_id(ids["e1_115"]) == ids["e1_gy"]
    assert db.ms_version_primary_id(ids["movie_alt"]) == ids["movie"]


def test_episodes_list_single_entry_multi_sources(emby):
    client, _runtime, _admin, ids = emby
    headers = _auth(client)
    resp = client.get(
        f"/Shows/{ids['series_id']}/Episodes", headers=headers)
    assert resp.status_code == 200
    data = resp.json()
    assert data["TotalRecordCount"] == 3
    e1_items = [i for i in data["Items"] if i["IndexNumber"] == 1]
    assert len(e1_items) == 1
    e1 = e1_items[0]
    assert e1["Id"] == str(ids["e1_gy"])
    sources = e1["MediaSources"]
    assert len(sources) == 2
    assert [s["Id"] for s in sources] == [
        str(ids["e1_gy"]), str(ids["e1_115"])]
    assert "光鸭" in sources[0]["Name"]
    assert "115" in sources[1]["Name"]
    # 每版真实流/Size 各自独立；顶层 MediaStreams 为主版本流
    assert sources[0]["Size"] == 4_000_000_000
    assert sources[1]["Size"] == 1_000_000_000
    assert e1["MediaStreams"][0]["Width"] == 3840
    # 主版本字幕合并组内两条外挂字幕
    external = [s for s in sources[0]["MediaStreams"]
                if s["Type"] == "Subtitle" and s["IsExternal"]]
    assert len(external) == 2
    assert all(
        s["DeliveryUrl"].startswith(f"/Videos/{ids['e1_gy']}/")
        for s in external)
    # 副版本 DirectStreamUrl 带 MediaSourceId
    assert f"MediaSourceId={ids['e1_115']}" in sources[1]["DirectStreamUrl"]


def test_items_list_and_counts_grouped(emby):
    client, _runtime, admin, ids = emby
    headers = _auth(client)
    resp = client.get(
        f"/Users/{admin}/Items?Recursive=true&IncludeItemTypes=Movie",
        headers=headers)
    data = resp.json()
    assert data["TotalRecordCount"] == 2
    movie_ids = {i["Id"] for i in data["Items"]}
    assert str(ids["movie_alt"]) not in movie_ids
    # Ids 传副版本 id 返回主条目
    resp = client.get(
        f"/Users/{admin}/Items?Ids={ids['movie_alt']}", headers=headers)
    data = resp.json()
    assert data["TotalRecordCount"] == 1
    assert data["Items"][0]["Id"] == str(ids["movie"])
    # 搜索提示不重复
    resp = client.get(
        "/Search/Hints?SearchTerm=测试电影", headers=headers)
    hints = resp.json()["SearchHints"]
    assert len([h for h in hints if h["Name"] == "测试电影"]) == 1


def test_detail_and_playback_info_multi_sources(emby):
    client, _runtime, admin, ids = emby
    headers = _auth(client)
    detail = client.get(
        f"/Users/{admin}/Items/{ids['e1_115']}", headers=headers).json()
    assert detail["Id"] == str(ids["e1_gy"])
    assert len(detail["MediaSources"]) == 2
    assert detail["MediaStreams"][0]["Width"] == 3840

    info = client.post(
        f"/Items/{ids['e1_115']}/PlaybackInfo",
        headers=headers, json={}).json()
    sources = info["MediaSources"]
    assert [s["Id"] for s in sources] == [
        str(ids["e1_gy"]), str(ids["e1_115"])]
    assert sources[1]["MediaStreams"][0]["Width"] == 1920

    # 单版本条目保持旧口径（无 MediaSourceId）
    info2 = client.post(
        f"/Items/{ids['e2']}/PlaybackInfo", headers=headers, json={}).json()
    assert len(info2["MediaSources"]) == 1
    assert "MediaSourceId" not in info2["MediaSources"][0]["DirectStreamUrl"]


def test_stream_media_source_id_and_play_records(emby, monkeypatch):
    client, runtime, _admin, ids = emby
    headers = _auth(client)
    seen: list[int] = []

    async def fake_resolve(item, client_ua="", **_kw):
        seen.append(int(item["id"]))
        return StreamDecision(
            kind="redirect", url="https://cdn.example/v.mkv",
            drive="115", cloud_path="/115open/S01E01.mkv",
            prefetch_hit=True)

    monkeypatch.setattr(runtime, "resolve_stream", fake_resolve)
    # 指定副版本：解析副版本行
    resp = client.get(
        f"/Videos/{ids['e1_gy']}/stream?MediaSourceId={ids['e1_115']}",
        headers=headers, follow_redirects=False)
    assert resp.status_code == 302
    assert seen == [ids["e1_115"]]
    records = runtime.db.list_redia_play_records()
    assert len(records) == 1
    record = records[0]
    assert record["result"] == "redirect"
    assert record["item_id"] == str(ids["e1_115"])
    assert record["user_name"] == "alice"
    assert record["drive"] == "115"
    assert int(record["prefetch_hit"]) == 1
    # Range 非零：不重复计数
    resp = client.get(
        f"/Videos/{ids['e1_gy']}/stream?MediaSourceId={ids['e1_115']}",
        headers={**headers, "Range": "bytes=1048576-"},
        follow_redirects=False)
    assert resp.status_code == 302
    assert len(runtime.db.list_redia_play_records()) == 1
    # 路径段变体 + 不传 MediaSourceId 用主版本
    resp = client.get(
        f"/Videos/{ids['e1_115']}/{ids['e1_gy']}/stream",
        headers=headers, follow_redirects=False)
    assert resp.status_code == 302
    assert seen[-1] == ids["e1_gy"]
    resp = client.get(
        f"/Videos/{ids['e1_115']}/stream", headers=headers,
        follow_redirects=False)
    assert resp.status_code == 302
    assert seen[-1] == ids["e1_gy"]
    # 组外 MediaSourceId 404
    resp = client.get(
        f"/Videos/{ids['e1_gy']}/stream?MediaSourceId={ids['e2']}",
        headers=headers, follow_redirects=False)
    assert resp.status_code == 404
    # 直链解析失败落 failed（每次都记）
    async def fail_resolve(item, client_ua="", **_kw):
        return StreamDecision(
            kind="error", status=502, error="直链解析失败", drive="115")

    monkeypatch.setattr(runtime, "resolve_stream", fail_resolve)
    resp = client.get(
        f"/Videos/{ids['e1_gy']}/stream", headers=headers,
        follow_redirects=False)
    assert resp.status_code == 502
    records = runtime.db.list_redia_play_records()
    assert records[0]["result"] == "failed"
    assert records[0]["error"] == "直链解析失败"
    # 仪表盘今日播放统计能统计到
    stats = today_play_stats(runtime.db)
    assert stats["total"] == 4  # 3 redirect + 1 failed
    assert stats["redirect"] == 3
    assert stats["failures"] == 1
    assert stats["hit_rate_display"] == "75%"


def test_progress_on_secondary_lands_on_primary(emby):
    client, runtime, admin, ids = emby
    headers = _auth(client)
    db = runtime.db
    e1 = db.ms_get_item(ids["e1_gy"])
    runtime_ticks = int(e1["runtime_ticks"] or 0)
    assert runtime_ticks > 0
    # 副版本上报进度 -> 主条目 playstate
    resp = client.post(
        "/Sessions/Playing/Progress", headers=headers, json={
            "ItemId": str(ids["e1_115"]),
            "PositionTicks": runtime_ticks // 2})
    assert resp.status_code == 204
    primary_state = db.ms_get_playstate(admin, ids["e1_gy"])
    assert int(primary_state["position_ticks"]) == runtime_ticks // 2
    assert db.ms_get_playstate(admin, ids["e1_115"]) is None
    # Resume 只出主条目一次
    resume = client.get(
        f"/Users/{admin}/Items/Resume", headers=headers).json()
    resume_ids = [i["Id"] for i in resume["Items"]]
    assert resume_ids == [str(ids["e1_gy"])]
    assert resume["TotalRecordCount"] == 1
    # 副版本标记看完 -> 主条目已看；NextUp 给 E2
    resp = client.post(
        f"/Users/{admin}/PlayedItems/{ids['e1_115']}", headers=headers)
    assert resp.status_code == 200
    assert db.ms_get_playstate(admin, ids["e1_gy"])["played"] == 1
    next_up = client.get("/Shows/NextUp", headers=headers).json()
    assert [i["Id"] for i in next_up["Items"]] == [str(ids["e2"])]
    # 取消已看清全组
    db.ms_upsert_playstate(admin, ids["e1_115"], played=True)
    resp = client.delete(
        f"/Users/{admin}/PlayedItems/{ids['e1_gy']}", headers=headers)
    assert resp.status_code == 200
    assert db.ms_get_playstate(admin, ids["e1_gy"])["played"] == 0
    assert db.ms_get_playstate(admin, ids["e1_115"])["played"] == 0


@pytest.fixture()
def web(ms_runtime, tmp_path):
    ids = _seed_dual_source(ms_runtime, tmp_path)
    ms_runtime.db.ms_create_user({
        "name": "alice", "password": PASSWORD, "is_admin": 1})
    app = FastAPI()
    app.state.db = ms_runtime.db
    app.state.settings = ms_runtime.settings
    app.state.data_dir = ms_runtime.data_dir
    app.state.mediaserver = ms_runtime
    app.include_router(web_router)
    return TestClient(app), ms_runtime, ids


def test_web_grouping_and_stream_record(web, monkeypatch):
    client, runtime, ids = web
    # 剧集详情单集分组 + versions 数据
    detail = client.get(f"/media/api/items/{ids['series_id']}").json()
    episodes = detail["seasons"][0]["episodes"]
    assert [e["episode_no"] for e in episodes] == [1, 2, 3]
    e1 = episodes[0]
    assert e1["id"] == ids["e1_gy"]
    assert e1["version_count"] == 2
    assert [v["id"] for v in e1["versions"]] == [
        ids["e1_gy"], ids["e1_115"]]
    # 副版本详情返回主条目，字幕合并两条
    detail2 = client.get(f"/media/api/items/{ids['e1_115']}").json()
    assert detail2["item"]["id"] == ids["e1_gy"]
    assert len(detail2["subtitles"]) == 2
    # 首页最近添加不重复
    home = client.get("/media/api/home").json()
    recent_ids = [i["id"] for i in home["recent"]]
    assert ids["e1_115"] not in recent_ids
    assert ids["movie_alt"] not in recent_ids
    # 网页 stream 指定版本 + 落播放记录
    seen: list[int] = []

    async def fake_resolve(item, client_ua="", **_kw):
        seen.append(int(item["id"]))
        return StreamDecision(
            kind="redirect", url="https://cdn.example/v.mkv",
            drive="guangya", cloud_path="/光鸭/S01E01.mkv")

    monkeypatch.setattr(runtime, "resolve_stream", fake_resolve)
    resp = client.get(
        f"/media/stream/{ids['e1_gy']}?media_source_id={ids['e1_115']}",
        follow_redirects=False)
    assert resp.status_code == 302
    assert seen == [ids["e1_115"]]
    records = runtime.db.list_redia_play_records()
    assert records[0]["result"] == "redirect"
    assert records[0]["item_id"] == str(ids["e1_115"])
    assert records[0]["user_name"] == "alice"
