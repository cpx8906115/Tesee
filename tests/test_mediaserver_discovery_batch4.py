"""第 4 批发现与推荐：合集/关键词/评分一趟回填、人物资料、
自定义标签、首页轮播、Emby BoxSet。"""

from __future__ import annotations

import asyncio
from datetime import date

import pytest
from fastapi.testclient import TestClient

from app.mediaserver.dto import item_dto
from app.mediaserver.emby_api import make_emby_app
from app.mediaserver.tmdb_meta import (
    CollectionMeta,
    MediaMeta,
    PersonDetailMeta,
    PersonMeta,
    meta_from_detail,
    person_detail_from_json,
    store_people,
)
from app.mediaserver.web import _carousel_items
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)

PASSWORD = "test-password-123"


def _seed_library(db):
    lib = db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    return lib


def _movie(db, lib, tmdb_id, name, year=2020, **kw):
    return db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": name,
        "year": year, "tmdb_id": tmdb_id,
        "path": f"/movies/{name}.strm", **kw})


def test_meta_from_detail_collection_keywords_rating():
    meta = meta_from_detail({
        "id": 11, "title": "片一", "release_date": "2020-01-01",
        "vote_average": 8.4, "vote_count": 1234,
        "belongs_to_collection": {
            "id": 99, "name": "系列合集", "poster_path": "/c.jpg",
            "backdrop_path": "/cb.jpg"},
        "keywords": {"keywords": [{"id": 1, "name": "太空"},
                                  {"id": 2, "name": "冒险"}]},
    }, "movie")
    assert meta.collection.tmdb_id == 99
    assert meta.collection.name == "系列合集"
    assert meta.keywords == ["太空", "冒险"]
    assert meta.vote_average == 8.4
    assert meta.vote_count == 1234
    tv = meta_from_detail({
        "id": 12, "name": "剧", "first_air_date": "2021-01-01",
        "keywords": {"results": [{"id": 3, "name": "悬疑"}]},
    }, "tv")
    assert tv.keywords == ["悬疑"]


def test_person_detail_parse():
    detail = person_detail_from_json({
        "id": 101, "name": "演员甲", "biography": "简介",
        "birthday": "1980-01-02", "place_of_birth": "北京",
        "known_for_department": "Acting", "profile_path": "/a.jpg"})
    assert detail.birthday == "1980-01-02"
    assert detail.department == "Acting"


def test_backfill_one_pass(ms_runtime, fake_meta):
    db = ms_runtime.db
    lib = _seed_library(db)
    first = _movie(db, lib, 1, "测试电影", 2024)
    second = _movie(db, lib, 2, "本地电影", 2023)
    fake_meta.movies[1].collection = CollectionMeta(
        tmdb_id=99, name="测试合集", poster_path="/c.jpg",
        backdrop_path="/cb.jpg")
    fake_meta.movies[1].keywords = ["太空"]
    fake_meta.movies[1].vote_average = 8.4
    fake_meta.movies[1].vote_count = 100
    fake_meta.movies[1].people = [PersonMeta(
        tmdb_id=101, name="演员甲", role="主角")]
    fake_meta.movies[1].people_fetched = True
    ms_runtime.people_backfill_interval_sec = 0
    result = asyncio.run(ms_runtime.run_metadata_backfill_once())
    assert result["processed"] == 2
    assert result["fetched"] == 2
    assert result["collections"] == 1
    row = db.ms_get_item(first)
    assert row["collection_tmdb_id"] == 99
    assert row["community_rating"] == 8.4
    assert row["vote_count"] == 100
    assert "太空" in row["keywords_json"]
    assert row["metadata_backfilled_at"]
    assert row["people_fetched_at"]
    collections, total = db.ms_list_collections()
    assert total == 1
    assert collections[0]["member_count"] == 1
    assert collections[0]["poster_path"]
    # 断点：第二轮无待回填
    again = asyncio.run(ms_runtime.run_metadata_backfill_once())
    assert again["processed"] == 0
    stats = db.ms_metadata_backfill_stats()
    assert stats["pending"] == 0
    assert stats["collections"] == 1
    assert db.ms_get_item(second)["metadata_backfilled_at"]


def test_person_detail_backfill_and_avatar_retry(ms_runtime, fake_meta):
    db = ms_runtime.db
    lib = _seed_library(db)
    movie = _movie(db, lib, 1, "测试电影", 2024)
    asyncio.run(store_people(
        db, movie,
        [PersonMeta(tmdb_id=101, name="演员甲", role="主角")],
        ms_runtime.data_dir / "media-images",
        downloader=fake_image_downloader))
    people = db.ms_get_item_people(movie)
    person_id = int(people[0]["person_id"])
    assert not db.ms_get_item(person_id)["poster_path"]

    async def person_detail(tmdb_id):
        return PersonDetailMeta(
            tmdb_id=tmdb_id, name="演员甲", biography="人物简介",
            birthday="1980-01-02", place_of_birth="北京",
            department="Acting", profile_path="/a101.jpg")

    fake_meta.person_detail = person_detail
    ms_runtime.people_backfill_interval_sec = 0
    result = asyncio.run(ms_runtime.run_person_detail_backfill_once())
    assert result["fetched"] == 1
    assert result["avatars"] == 1
    person = db.ms_get_item(person_id)
    assert person["overview"] == "人物简介"
    assert person["person_birthday"] == "1980-01-02"
    assert person["poster_path"]
    # 角色展示
    items = db.ms_person_items(person_id)
    assert items[0]["person_role"] == "主角"


def test_custom_tags_and_dto(ms_db):
    lib = _seed_library(ms_db)
    movie = _movie(ms_db, lib, 1, "片", keywords=["太空"])
    saved = ms_db.ms_set_custom_tags(movie, ["收藏", "收藏", " 周末看 "])
    assert saved == ["收藏", "周末看"]
    dto = item_dto(ms_db.ms_get_item(movie), "server")
    assert dto["Tags"] == ["收藏", "周末看", "太空"]


def test_carousel_daily_seed_and_cooling(ms_db):
    lib = _seed_library(ms_db)
    ids = []
    for index in range(12):
        ids.append(_movie(
            ms_db, lib, 100 + index, f"片{index}", 2020,
            backdrop_path=f"media-images/b{index}.jpg",
            community_rating=7.0 + index / 10, vote_count=100))
    user = ms_db.ms_create_user({
        "name": "u", "password": PASSWORD, "is_admin": 1})
    # 已播完的排除
    ms_db.ms_upsert_playstate(user, ids[-1], played=True, play_count=1)
    first = _carousel_items(ms_db, user, today=date(2026, 12, 14))
    second = _carousel_items(ms_db, user, today=date(2026, 12, 14))
    assert [i["id"] for i in first] == [i["id"] for i in second]
    assert len(first) == 8
    assert ids[-1] not in [i["id"] for i in first]


def test_emby_boxset_views_and_members(ms_runtime, fake_meta):
    db = ms_runtime.db
    lib = _seed_library(db)
    _movie(db, lib, 1, "测试电影", 2024,
           collection_tmdb_id=99, collection_name="测试合集")
    _movie(db, lib, 2, "本地电影", 2023,
           collection_tmdb_id=99, collection_name="测试合集")
    boxset_id = db.ms_upsert_collection(99, "测试合集")
    db.ms_create_user({
        "name": "davide", "password": PASSWORD, "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        resp = client.post("/Users/AuthenticateByName", json={
            "Username": "davide", "Pw": PASSWORD})
        headers = {"X-Emby-Token": resp.json()["AccessToken"]}
        user_id = resp.json()["User"]["Id"]
        views = client.get(
            f"/Users/{user_id}/Views", headers=headers).json()
        assert any(v["CollectionType"] == "boxsets"
                   for v in views["Items"])
        listing = client.get(
            "/Items", headers=headers,
            params={"IncludeItemTypes": "BoxSet"}).json()
        assert listing["TotalRecordCount"] == 1
        assert listing["Items"][0]["Type"] == "BoxSet"
        assert listing["Items"][0]["ChildCount"] == 2
        members = client.get(
            "/Items", headers=headers,
            params={"ParentId": str(boxset_id)}).json()
        assert members["TotalRecordCount"] == 2
        assert [m["Name"] for m in members["Items"]] == [
            "本地电影", "测试电影"]
        counts = client.get("/Items/Counts", headers=headers).json()
        assert counts["BoxSetCount"] == 1
