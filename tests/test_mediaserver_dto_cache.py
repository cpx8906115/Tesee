"""DTO 组装缓存测试：缓存命中与直算逐字段一致、输入变化失效、
不同用户 UserData 不串扰、缓存有界、列表响应字节等价。

直算参照 = 清缓存后的首次构建（冷路径与优化前同一构建代码）；
命中路径必须与之逐字段（dict）及逐字节（JSON 片段）一致。
"""

from __future__ import annotations

import copy
import json

import pytest
from fastapi.testclient import TestClient

from app.mediaserver import dto as dto_mod
from app.mediaserver.dto import (
    item_dto,
    item_dto_json_bytes,
    people_dto,
)
from app.mediaserver.emby_api import make_emby_app
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)


def _clear_dto_caches():
    with dto_mod._cache_lock:
        for cache in (dto_mod._static_dto_cache,
                      dto_mod._person_static_dto_cache,
                      dto_mod._item_json_cache,
                      dto_mod._person_json_cache,
                      dto_mod._people_dto_cache,
                      dto_mod._combined_streams_cache):
            cache.clear()
        for name in dto_mod._cache_stats:
            dto_mod._cache_stats[name] = 0


def _dto_stats():
    with dto_mod._cache_lock:
        stats = dict(dto_mod._cache_stats)
        stats.update({
            "static_size": len(dto_mod._static_dto_cache),
            "person_static_size": len(dto_mod._person_static_dto_cache),
            "json_size": len(dto_mod._item_json_cache),
            "person_json_size": len(dto_mod._person_json_cache),
        })
        return stats


@pytest.fixture(autouse=True)
def _clean_caches():
    _clear_dto_caches()
    yield
    _clear_dto_caches()


def _people():
    return [
        {"person_id": 9101, "name": "主演甲", "role": "男主", "kind": "Actor",
         "poster_path": "people/a.jpg",
         "person_updated_at": "2026-12-01T08:00:00+00:00", "sort_order": 0},
        {"person_id": 9102, "name": "导演乙", "role": "", "kind": "Director",
         "poster_path": "", "person_updated_at": "2026-12-01T08:00:00+00:00",
         "sort_order": 1},
    ]


def _streams():
    return [
        {"Type": "Video", "Codec": "hevc", "Index": 0, "IsDefault": True,
         "IsForced": False, "IsExternal": False, "Width": 3840,
         "Height": 2160, "BitRate": 25000000, "DisplayTitle": "4K HEVC"},
        {"Type": "Audio", "Codec": "eac3", "Index": 1, "IsDefault": True,
         "IsForced": False, "IsExternal": False, "Channels": 6,
         "Language": "chi", "DisplayTitle": "EAC3 5.1"},
        {"Type": "Subtitle", "Codec": "subrip", "Index": 2,
         "IsDefault": False, "IsForced": False, "IsExternal": True,
         "Language": "chi", "Path": "/subs/ep.zh.srt"},
    ]


def _media_info():
    return {"streams": _streams(), "size_bytes": 8_500_000_000,
            "container": "mkv", "bitrate": 25_000_000,
            "updated_at": "2026-12-10T07:00:00+00:00",
            "streams_json": json.dumps(_streams(), ensure_ascii=False)}


def _subs():
    return [{"path": "/subs/ep.zh.srt", "codec": "srt", "language": "chi"},
            {"path": "/subs/ep.en.ass", "codec": "ass", "language": "eng"}]


def _episode(**over):
    item = {
        "id": 1001, "type": "episode", "name": "第一集 风起",
        "sort_name": "ceshiju s01e01", "overview": "剧情简介。",
        "runtime_ticks": 2700 * 10_000_000,
        "path": "/media/剧集/测试剧/Season 1/测试剧 S01E01.strm",
        "source_path": "/CloudNAS/115open/测试剧 S01E01 2160p HEVC.mkv",
        "child_count": 0, "recursive_item_count": 0,
        "genres_json": '["剧情", "悬疑"]',
        "parent_id": 502, "library_id": 2, "year": 2026,
        "added_at": "2026-12-10T07:12:33+00:00", "tmdb_id": 240001,
        "community_rating": 8.7, "official_rating": "TV-14",
        "poster_path": "posters/ep1.jpg", "backdrop_path": "backdrops/ep1.jpg",
        "updated_at": "2026-12-10T07:12:33+00:00",
        "season_no": 1, "episode_no": 1, "season_name": "第 1 季",
        "series_id": 501, "series_name": "测试剧",
        "series_poster_path": "posters/s.jpg",
        "series_backdrop_path": "backdrops/s.jpg",
        "series_updated_at": "2026-12-09T01:00:00+00:00",
        "file_size": 8_500_000_000,
        "ps_position_ticks": 0, "ps_play_count": 0, "ps_played": 0,
        "ps_favorite": 0, "ps_last_played_at": None,
    }
    item.update(over)
    return item


def _movie(**over):
    item = _episode()
    item.update({"id": 2001, "type": "movie", "parent_id": None,
                 "season_no": None, "episode_no": None, "series_id": None,
                 "series_name": "", "series_poster_path": "",
                 "series_backdrop_path": "", "name": "测试电影"})
    item.update(over)
    return item


def _person(**over):
    item = _episode()
    item.update({"id": 9101, "type": "person", "name": "主演甲",
                 "parent_id": None, "library_id": None, "year": None,
                 "tmdb_id": 555, "runtime_ticks": 0})
    item.update(over)
    return item


def _starlette_bytes(dto):
    return json.dumps(
        dto, ensure_ascii=False, allow_nan=False,
        separators=(",", ":")).encode("utf-8")


# -- 等价性 ---------------------------------------------------------------

@pytest.mark.parametrize("factory,kwargs", [
    (_episode, {}),
    (_episode, {"people": _people()}),
    (_episode, {"people": _people(), "media_info": _media_info(),
                "include_media_streams": True, "token": "tok1"}),
    (_episode, {"people": _people(), "media_info": _media_info(),
                "subtitles": _subs(), "include_media_sources": True,
                "token": "tok1"}),
    (_episode, {"include_media_streams": True}),  # 文件名兜底流
    (_movie, {"people": _people(), "media_info": _media_info(),
              "include_media_sources": True, "token": "tok1"}),
    (_person, {}),
])
def test_cache_hit_equals_direct(factory, kwargs):
    item = factory()
    cold = item_dto(item, "srv", **kwargs)
    stats_after_cold = _dto_stats()
    warm = item_dto(item, "srv", **kwargs)
    assert warm == cold
    assert list(warm.keys()) == list(cold.keys())  # 键序一致
    stats = _dto_stats()
    assert stats["static_hit"] == stats_after_cold["static_hit"] + 1
    # JSON 片段与 dict 渲染逐字节一致，命中后不变
    fragment = item_dto_json_bytes(item, "srv", **kwargs)
    assert fragment == _starlette_bytes(cold)
    assert item_dto_json_bytes(item, "srv", **kwargs) == fragment
    assert _dto_stats()["json_hit"] >= 1
    # 清缓存后直算仍一致
    _clear_dto_caches()
    assert item_dto(item, "srv", **kwargs) == cold
    assert item_dto_json_bytes(item, "srv", **kwargs) == fragment


def test_multi_version_equivalence():
    primary = _episode()
    secondary = _episode(id=1002, source_path="/CloudNAS/1080p.mkv")
    versions = [
        {"item": primary, "media_info": _media_info(),
         "subtitles": _subs(), "name": "4K"},
        {"item": secondary, "media_info": None, "subtitles": [],
         "name": "1080p"},
    ]
    kwargs = {"people": _people(), "include_media_sources": True,
              "token": "tok1", "versions": versions}
    cold = item_dto(primary, "srv", **kwargs)
    assert len(cold["MediaSources"]) == 2
    assert item_dto(primary, "srv", **kwargs) == cold
    assert item_dto_json_bytes(primary, "srv", **kwargs) == \
        _starlette_bytes(cold)
    # 副版本变化（名称）-> 失效重算
    versions[1]["name"] = "720p"
    changed = item_dto(primary, "srv", **kwargs)
    assert changed["MediaSources"][1]["Name"] == "720p"
    assert changed != cold


def test_people_dto_cache_equivalence():
    people = _people()
    cold = people_dto(people)
    assert people_dto(people) == cold
    assert _dto_stats()["people_hit"] >= 1
    # 返回拷贝：改写不污染缓存
    cold[0]["Name"] = "篡改"
    assert people_dto(people)[0]["Name"] == "主演甲"
    assert people_dto(None) == [] and people_dto([]) == []


# -- 失效 -----------------------------------------------------------------

@pytest.mark.parametrize("mutate,field,expected", [
    (lambda it: it.update(name="改名集"), "Name", "改名集"),
    (lambda it: it.update(overview="新简介"), "Overview", "新简介"),
    (lambda it: it.update(genres_json='["喜剧"]'), "Genres", ["喜剧"]),
    (lambda it: it.update(community_rating=9.9), "CommunityRating", 9.9),
    (lambda it: it.update(runtime_ticks=100), "RunTimeTicks", 100),
    (lambda it: it.update(poster_path="posters/new.jpg"),
     "ImageTags", None),  # tag 随路径变化，下方单独断言
    (lambda it: it.update(child_count=7), "ChildCount", 7),
    (lambda it: it.update(series_name="改名剧"), "SeriesName", "改名剧"),
    (lambda it: it.update(updated_at="2026-12-11T00:00:00+00:00"),
     "ImageTags", None),
])
def test_item_change_invalidates(mutate, field, expected):
    item = _episode()
    before = item_dto(item, "srv", people=_people())
    changed_item = copy.deepcopy(item)
    mutate(changed_item)
    after = item_dto(changed_item, "srv", people=_people())
    if expected is None:
        assert after[field] != before[field]
    else:
        assert after[field] == expected
    # 未变字段保持一致
    assert after["Id"] == before["Id"]


def test_people_and_streams_change_invalidate():
    item = _episode()
    kwargs = {"people": _people(), "media_info": _media_info(),
              "subtitles": _subs(), "include_media_sources": True,
              "token": "tok1"}
    before = item_dto(item, "srv", **kwargs)

    people = _people()
    people[0]["role"] = "新角色"
    after = item_dto(item, "srv", **{**kwargs, "people": people})
    assert after["People"][0]["Role"] == "新角色"

    media = _media_info()
    media["streams"][0]["Width"] = 1920
    media["streams"][0]["Height"] = 1080
    after = item_dto(item, "srv", **{**kwargs, "media_info": media})
    assert after["MediaStreams"][0]["Width"] == 1920

    subs = _subs()
    subs[1]["path"] = "/subs/new.en.ass"
    after = item_dto(item, "srv", **{**kwargs, "subtitles": subs})
    paths = [s.get("Path") for s in after["MediaStreams"]]
    assert "/subs/new.en.ass" in paths
    assert after != before

    # token 变化 -> 流 URL 变化（token 入键）
    after = item_dto(item, "srv", **{**kwargs, "token": "tok2"})
    assert "tok2" in after["MediaSources"][0]["DirectStreamUrl"]
    assert "tok1" in before["MediaSources"][0]["DirectStreamUrl"]


def test_variant_isolation():
    """不同输出变体（Fields 映射）互不串扰。"""
    item = _episode()
    plain = item_dto(item, "srv")
    with_people = item_dto(item, "srv", people=_people())
    with_streams = item_dto(
        item, "srv", media_info=_media_info(), include_media_streams=True)
    assert "People" not in plain and "People" in with_people
    assert "MediaStreams" not in plain and "MediaStreams" in with_streams
    assert item_dto(item, "srv") == plain


# -- UserData 隔离 ----------------------------------------------------------

def test_userdata_isolation():
    item = _episode()
    kwargs = {"people": _people()}
    base = item_dto(item, "srv", **kwargs)
    assert base["UserData"]["PlaybackPositionTicks"] == 0

    # ps_* 变化（另一用户/进度推进）：静态命中，UserData 更新
    progressed = _episode(ps_position_ticks=1350 * 10_000_000,
                          ps_play_count=2, ps_favorite=1,
                          ps_last_played_at="2026-12-11T10:00:00+00:00")
    after = item_dto(progressed, "srv", **kwargs)
    assert after["UserData"]["PlaybackPositionTicks"] == 1350 * 10_000_000
    assert after["UserData"]["PlayedPercentage"] == 50.0
    assert after["UserData"]["IsFavorite"] is True
    assert after["UserData"]["LastPlayedDate"].startswith("2026-12-11")
    static_before = {k: v for k, v in base.items() if k != "UserData"}
    static_after = {k: v for k, v in after.items() if k != "UserData"}
    assert static_after == static_before

    # 显式 playstate（另一用户）不串扰
    other = item_dto(item, "srv", playstate={
        "position_ticks": 0, "play_count": 5, "played": 1, "favorite": 0,
        "last_played_at": None}, **kwargs)
    assert other["UserData"]["Played"] is True
    assert other["UserData"]["PlayedPercentage"] == 100.0

    # JSON 片段按 UserData 分键
    frag_base = item_dto_json_bytes(item, "srv", **kwargs)
    frag_prog = item_dto_json_bytes(progressed, "srv", **kwargs)
    frag_other = item_dto_json_bytes(item, "srv", playstate={
        "position_ticks": 0, "play_count": 5, "played": 1, "favorite": 0,
        "last_played_at": None}, **kwargs)
    assert json.loads(frag_base)["UserData"]["PlayCount"] == 0
    assert json.loads(frag_prog)["UserData"]["PlayCount"] == 2
    assert json.loads(frag_other)["UserData"]["PlayCount"] == 5
    # 回到原用户仍是原片段
    assert item_dto_json_bytes(item, "srv", **kwargs) == frag_base


def test_returned_dto_mutation_does_not_pollute():
    item = _episode()
    kwargs = {"people": _people(), "media_info": _media_info(),
              "subtitles": _subs(), "include_media_sources": True,
              "token": "tok1"}
    dto = item_dto(item, "srv", **kwargs)
    dto["Genres"].append("污染")
    dto["People"].append({"Name": "污染"})
    dto["MediaStreams"].append({"Type": "污染"})
    dto["MediaSources"][0]["Name"] = "污染"
    dto["ImageTags"]["Primary"] = "污染"
    fresh = item_dto(item, "srv", **kwargs)
    assert "污染" not in fresh["Genres"]
    assert all(p["Name"] != "污染" for p in fresh["People"])
    assert all(s["Type"] != "污染" for s in fresh["MediaStreams"])
    assert fresh["MediaSources"][0]["Name"] != "污染"
    assert fresh["ImageTags"]["Primary"] != "污染"


# -- 有界与人物隔离 -----------------------------------------------------------

def test_cache_bounded(monkeypatch):
    monkeypatch.setattr(dto_mod, "_STATIC_CACHE_MAX", 8)
    monkeypatch.setattr(dto_mod, "_JSON_CACHE_MAX", 8)
    for i in range(30):
        item_dto_json_bytes(_episode(id=3000 + i), "srv")
    stats = _dto_stats()
    assert stats["static_size"] <= 8
    assert stats["json_size"] <= 8


def test_person_uses_separate_cache():
    item_dto(_person(), "srv")
    item_dto_json_bytes(_person(), "srv")
    stats = _dto_stats()
    assert stats["person_static_size"] == 1
    assert stats["person_json_size"] == 1
    assert stats["static_size"] == 0
    assert stats["json_size"] == 0
    dto = item_dto(_person(), "srv")
    assert dto["Type"] == "Person" and "People" not in dto
    assert dto["PrimaryImageTag"]


def test_uncacheable_item_falls_back():
    """id 缺失/异常字段走直算且输出不变。"""
    item = _episode(id=0)
    assert item_dto(item, "srv") == item_dto(item, "srv")
    assert json.loads(item_dto_json_bytes(item, "srv"))["Id"] == "0"


# -- 列表响应集成 -------------------------------------------------------------

@pytest.fixture()
def emby(ms_runtime, tmp_path):
    scan_sample_libraries(ms_runtime, tmp_path)
    # 样本扫描不带演职员：手工给剧集挂人物（单集继承）
    db = ms_runtime.db
    series, _ = db.ms_query_items(recursive=True, types=["series"])
    person_id = db.ms_upsert_person(101, "演员甲", poster_path="people/a.jpg")
    director_id = db.ms_upsert_person(201, "导演甲")
    db.ms_set_item_people(int(series[0]["id"]), [
        {"person_id": person_id, "role": "主角", "kind": "Actor",
         "sort_order": 0},
        {"person_id": director_id, "role": "", "kind": "Director",
         "sort_order": 1},
    ])
    admin = ms_runtime.db.ms_create_user({
        "name": "davide", "password": "secret123", "is_admin": 1})
    viewer = ms_runtime.db.ms_create_user({
        "name": "viewer", "password": "viewer123", "is_admin": 0})
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, ms_runtime, admin, viewer


def _token(client, username, password):
    resp = client.post("/Users/AuthenticateByName",
                       json={"Username": username, "Pw": password})
    assert resp.status_code == 200, resp.text
    return resp.json()["AccessToken"]


def test_items_list_bytes_and_userdata_isolation(emby):
    client, runtime, admin, viewer = emby
    admin_token = _token(client, "davide", "secret123")
    viewer_token = _token(client, "viewer", "viewer123")

    def fetch(token, uid):
        resp = client.get(
            f"/Users/{uid}/Items?Recursive=true"
            "&IncludeItemTypes=Episode&Fields=MediaStreams",
            headers={"X-Emby-Token": token})
        assert resp.status_code == 200, resp.text
        return resp

    first = fetch(admin_token, admin)
    payload = first.json()
    assert payload["TotalRecordCount"] == 3
    episode = payload["Items"][0]
    assert episode["People"] and episode["MediaStreams"]
    # 字节与整包 JSONResponse 渲染一致
    assert first.content == _starlette_bytes(payload)

    # 热请求字节不变且命中片段缓存
    second = fetch(admin_token, admin)
    assert second.content == first.content
    assert _dto_stats()["json_hit"] >= 3

    # admin 推进进度后 admin 列表更新、viewer 不受影响
    ep_id = int(episode["Id"])
    runtime.db.ms_upsert_playstate(
        admin, ep_id, position_ticks=600 * 10_000_000, play_count=1)
    admin_view = fetch(admin_token, admin).json()["Items"][0]
    viewer_view = fetch(viewer_token, viewer).json()["Items"][0]
    assert admin_view["UserData"]["PlaybackPositionTicks"] == \
        600 * 10_000_000
    assert viewer_view["UserData"]["PlaybackPositionTicks"] == 0


def test_persons_list_playstate_batch(emby):
    client, runtime, admin, _viewer = emby
    token = _token(client, "davide", "secret123")
    persons, total = runtime.db.ms_query_people(limit=5)
    assert total > 0
    person_id = int(persons[0]["id"])
    runtime.db.ms_upsert_playstate(admin, person_id, favorite=True)

    resp = client.get("/Persons?Limit=5",
                      headers={"X-Emby-Token": token})
    assert resp.status_code == 200, resp.text
    items = resp.json()["Items"]
    assert items and items[0]["Type"] == "Person"
    by_id = {int(i["Id"]): i for i in items}
    assert by_id[person_id]["UserData"]["IsFavorite"] is True
    # 字节等价
    assert resp.content == _starlette_bytes(resp.json())


def test_latest_list_fragments(emby):
    client, _runtime, admin, _viewer = emby
    token = _token(client, "davide", "secret123")
    resp = client.get(f"/Users/{admin}/Items/Latest?Limit=5",
                      headers={"X-Emby-Token": token})
    assert resp.status_code == 200, resp.text
    items = resp.json()
    assert isinstance(items, list) and items
    assert resp.content == _starlette_bytes(items)
