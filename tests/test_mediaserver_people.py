"""演职员（People）测试：credits 解析/落库/去重、DTO People、
/Persons 查询、单集继承剧集人物、存量回填断点续跑。"""

from __future__ import annotations

import asyncio

import pytest
from fastapi.testclient import TestClient

from app.mediaserver.emby_api import make_emby_app
from app.mediaserver.tmdb_meta import (
    MetaClient,
    PersonMeta,
    parse_credits,
    store_people,
)
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)

PASSWORD = "secret123"

MOVIE_CREDITS = {
    "cast": [
        {"id": 101, "name": "演员甲", "character": "主角", "order": 0,
         "profile_path": "/a101.jpg"},
        {"id": 102, "name": "演员乙", "character": "配角", "order": 1,
         "profile_path": ""},
        {"id": 103, "name": "无名氏", "character": "", "order": 2},
    ],
    "crew": [
        {"id": 201, "name": "导演甲", "job": "Director",
         "profile_path": "/d201.jpg"},
        {"id": 202, "name": "编剧甲", "job": "Screenplay"},
        {"id": 203, "name": "摄影甲", "job": "Director of Photography"},
        {"id": 204, "name": "制片甲", "job": "Executive Producer"},
    ],
}

TV_AGGREGATE_CREDITS = {
    "cast": [
        {"id": 101, "name": "演员甲", "order": 0,
         "roles": [{"character": "剧中主角", "episode_count": 10}],
         "profile_path": "/a101.jpg"},
    ],
    "crew": [
        {"id": 201, "name": "导演甲",
         "jobs": [{"job": "Director", "episode_count": 5}]},
    ],
}


def _seed_people(fake_meta):
    fake_meta.movies[1].people = parse_credits(MOVIE_CREDITS, "movie")
    fake_meta.movies[1].people_fetched = True
    fake_meta.shows[10].people = parse_credits(
        TV_AGGREGATE_CREDITS, "tv",
        created_by=[{"id": 301, "name": "主创甲"}])
    fake_meta.shows[10].people_fetched = True


@pytest.fixture()
def people_env(ms_runtime, tmp_path, fake_meta):
    _seed_people(fake_meta)
    scan_sample_libraries(ms_runtime, tmp_path)
    ms_runtime.db.ms_create_user({
        "name": "davide", "password": PASSWORD, "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, ms_runtime


def _auth(client):
    resp = client.post("/Users/AuthenticateByName",
                       json={"Username": "davide", "Pw": PASSWORD})
    assert resp.status_code == 200, resp.text
    return {"X-Emby-Token": resp.json()["AccessToken"]}


def _item_id(runtime, type_, name=None):
    items, _ = runtime.db.ms_query_items(
        recursive=True, types=[type_], search=name, limit=None)
    return int(items[0]["id"])


# -- credits 解析 -----------------------------------------------------------


def test_parse_credits_movie_cast_and_crew():
    people = parse_credits(MOVIE_CREDITS, "movie")
    by_name = {p.name: p for p in people}
    assert by_name["演员甲"].kind == "Actor"
    assert by_name["演员甲"].role == "主角"
    assert by_name["导演甲"].kind == "Director"
    assert by_name["编剧甲"].kind == "Writer"
    assert by_name["制片甲"].kind == "Producer"
    assert "摄影甲" not in by_name  # 未映射职务不收录
    # 演员在前且 order 连续
    assert [p.order for p in people] == list(range(len(people)))
    assert people[0].name == "演员甲"


def test_parse_credits_cast_limit_and_dedup():
    data = {"cast": [
        {"id": 1000 + i, "name": f"演员{i}", "character": f"角色{i}",
         "order": i} for i in range(30)] + [
        {"id": 1000, "name": "演员0", "character": "角色0", "order": 0}],
        "crew": []}
    people = parse_credits(data, "movie")
    assert len(people) == 20


def test_parse_credits_tv_aggregate_and_created_by():
    people = parse_credits(
        TV_AGGREGATE_CREDITS, "tv",
        created_by=[{"id": 301, "name": "主创甲"},
                    {"id": 101, "name": "演员甲"}])
    by_name = {p.name: p for p in people}
    actor = next(p for p in people if p.tmdb_id == 101 and p.kind == "Actor")
    assert actor.role == "剧中主角"  # roles[0].character
    assert by_name["导演甲"].kind == "Director"  # jobs[].job
    assert by_name["主创甲"].kind == "Creator"
    # 同一人物 Actor + Creator 两条链接并存（kind 不同不去重）
    kinds = {(p.tmdb_id, p.kind) for p in people}
    assert (101, "Actor") in kinds and (101, "Creator") in kinds


class _LowLevelClient:
    """只实现 _get_json/_params 的 TMDB 客户端替身（aggregate 失败）。"""

    def __init__(self):
        self.paths = []

    def _params(self):
        return {"language": "zh-CN"}

    async def _get_json(self, path, params):
        self.paths.append(path)
        if "aggregate_credits" in path:
            return None  # 模拟失败 -> 回落 credits
        if path.endswith("/credits"):
            return MOVIE_CREDITS
        return None


def test_meta_client_credits_fallback():
    client = _LowLevelClient()
    meta_client = MetaClient(client)
    people = asyncio.run(meta_client.credits("tv", 10))
    assert people is not None and len(people) == 6
    assert client.paths == ["/tv/10/aggregate_credits", "/tv/10/credits"]
    people = asyncio.run(meta_client.credits("movie", 1))
    assert people is not None and people[0].name == "演员甲"
    assert client.paths[-1] == "/movie/1/credits"


def test_meta_client_credits_failure_returns_none():
    class Dead:
        def _params(self):
            return {}

        async def _get_json(self, path, params):
            raise RuntimeError("network down")

    assert asyncio.run(MetaClient(Dead()).credits("movie", 1)) is None


# -- 落库与去重 --------------------------------------------------------------


def test_scan_stores_people_and_dedups_person(people_env):
    _client, runtime = people_env
    db = runtime.db
    movie_id = _item_id(runtime, "movie", "测试电影")
    series_id = _item_id(runtime, "series", "测试剧集")
    movie_people = db.ms_get_item_people(movie_id)
    assert [p["name"] for p in movie_people][:2] == ["演员甲", "演员乙"]
    assert movie_people[0]["poster_path"].endswith(
        "tmdb-person-101-poster.jpg")
    # 同一 TMDB 人物（101/201）在电影与剧集共用一条人物记录
    rows, total = db.ms_query_people(search="演员甲")
    assert total == 1
    person_id = int(rows[0]["id"])
    works = db.ms_person_items(person_id)
    assert {int(w["id"]) for w in works} == {movie_id, series_id}
    # 扫描后已标记已拉取（回填不会重复处理）
    assert db.ms_people_stats()["pending"] == 1  # 本地电影 tmdb-2 未拉
    assert db.ms_people_stats()["people"] == 7


def test_store_people_replaces_links(ms_db, tmp_path):
    item_id = ms_db.ms_upsert_item({
        "library_id": None, "type": "movie", "name": "片", "path": "/x",
        "tmdb_id": 5})
    images = tmp_path / "media-images"
    images.mkdir()
    people = [PersonMeta(11, "甲", "角", "Actor", "", 0),
              PersonMeta(12, "乙", "", "Director", "", 1)]
    count = asyncio.run(store_people(
        ms_db, item_id, people, images, download=False))
    assert count == 2
    # 再次写入不同名单 -> 整体替换
    asyncio.run(store_people(
        ms_db, item_id, [PersonMeta(13, "丙", "", "Actor", "", 0)],
        images, download=False))
    rows = ms_db.ms_get_item_people(item_id)
    assert [r["name"] for r in rows] == ["丙"]


def test_tmdb_change_clears_people_links(ms_db):
    lib = ms_db.ms_create_library({"name": "电影", "path": "/m"})
    item_id = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "片", "path": "/m/x",
        "tmdb_id": 5})
    person_id = ms_db.ms_upsert_person(11, "甲")
    ms_db.ms_set_item_people(item_id, [{"person_id": person_id}])
    ms_db.ms_mark_people_fetched(item_id)
    # 批量 upsert 换 tmdb_id -> 链接清空、标记重置待回填
    ms_db.ms_upsert_items_batch([{
        "library_id": lib, "type": "movie", "name": "片", "path": "/m/x",
        "tmdb_id": 6}])
    assert ms_db.ms_get_item_people(item_id) == []
    row = ms_db.ms_get_item(item_id)
    assert not row.get("people_fetched_at")


# -- Emby API ----------------------------------------------------------------


def test_movie_detail_people_and_episode_inheritance(people_env):
    client, runtime = people_env
    headers = _auth(client)
    movie_id = _item_id(runtime, "movie", "测试电影")
    detail = client.get(f"/Items/{movie_id}", headers=headers)
    assert detail.status_code == 200
    people = detail.json()["People"]
    assert people[0]["Name"] == "演员甲"
    assert people[0]["Role"] == "主角"
    assert people[0]["Type"] == "Actor"
    assert people[0]["PrimaryImageTag"]
    kinds = {p["Type"] for p in people}
    assert {"Actor", "Director", "Writer", "Producer"} <= kinds

    # 单集继承剧集人物
    episode_id = _item_id(runtime, "episode")
    ep_detail = client.get(f"/Items/{episode_id}", headers=headers)
    ep_people = ep_detail.json()["People"]
    names = {p["Name"] for p in ep_people}
    assert "演员甲" in names and "主创甲" in names

    # 列表恒带 People（部分播放器 Fields 不含 People 也期望演员表，
    # 2026-12-11 演员修复）；Fields=People 时同样带
    listing = client.get(
        "/Items", params={"Ids": str(movie_id)}, headers=headers)
    assert listing.json()["Items"][0]["People"][0]["Name"] == "演员甲"
    listing = client.get(
        "/Items", params={"Ids": str(movie_id), "Fields": "People"},
        headers=headers)
    assert listing.json()["Items"][0]["People"][0]["Name"] == "演员甲"


def test_persons_endpoint_and_person_item(people_env):
    client, runtime = people_env
    headers = _auth(client)
    resp = client.get("/Persons", params={"SearchTerm": "演员"},
                      headers=headers)
    assert resp.status_code == 200
    body = resp.json()
    assert body["TotalRecordCount"] == 2  # 演员甲/演员乙（无名氏不含"演员"）
    first = body["Items"][0]
    assert first["Type"] == "Person"
    assert first["MediaType"] == ""

    # 取有头像的演员甲验证 PrimaryImageTag 与图片端点
    actor = next(i for i in body["Items"] if i["Name"] == "演员甲")
    person_id = int(actor["Id"])
    detail = client.get(f"/Persons/{person_id}", headers=headers)
    assert detail.status_code == 200
    assert detail.json()["Type"] == "Person"

    # 人物经 /Items?Ids= 可查
    by_ids = client.get("/Items", params={"Ids": str(person_id)},
                        headers=headers)
    assert by_ids.json()["Items"][0]["Type"] == "Person"
    assert by_ids.json()["Items"][0]["PrimaryImageTag"]

    # 人物图片走 Images 端点
    image = client.get(f"/Items/{person_id}/Images/Primary",
                       headers=headers)
    assert image.status_code == 200
    assert image.content

    # 人物不混入默认媒体列表
    listing = client.get(
        "/Items", params={"Recursive": "true"}, headers=headers)
    types = {i["Type"] for i in listing.json()["Items"]}
    assert "Person" not in types

    # 按人物过滤作品
    works = client.get("/Items", params={"PersonIds": str(person_id)},
                       headers=headers)
    assert works.json()["TotalRecordCount"] >= 1
    assert all(i["Type"] in ("Movie", "Series")
               for i in works.json()["Items"])

    # 搜索提示包含人物
    hints = client.get("/Search/Hints", params={"SearchTerm": "演员甲"},
                       headers=headers)
    assert any(h["Type"] == "Person" for h in hints.json()["SearchHints"])


# -- 回填 --------------------------------------------------------------------


def test_backfill_resume_and_failure_retry(ms_runtime, tmp_path, fake_meta):
    runtime = ms_runtime
    runtime.people_backfill_interval_sec = 0
    scan_sample_libraries(runtime, tmp_path)  # 假元数据未带 people
    stats = runtime.db.ms_people_stats()
    assert stats["works"] == 3 and stats["pending"] == 3

    # 第一轮：credits 拉取失败（people_fetched=False）-> 不标记
    result = asyncio.run(runtime.run_people_backfill_once(max_items=2))
    assert result["processed"] == 2 and result["failed"] == 2
    assert runtime.db.ms_people_stats()["pending"] == 3

    # 补上 credits 后续跑：限量 2 条，剩 1 条下轮
    _seed_people(fake_meta)
    fake_meta.movies[2].people = parse_credits(MOVIE_CREDITS, "movie")
    fake_meta.movies[2].people_fetched = True
    result = asyncio.run(runtime.run_people_backfill_once(max_items=2))
    assert result["fetched"] == 2 and result["links"] > 0
    assert runtime.db.ms_people_stats()["pending"] == 1

    result = asyncio.run(runtime.run_people_backfill_once(max_items=10))
    assert result["fetched"] == 1
    stats = runtime.db.ms_people_stats()
    assert stats["pending"] == 0 and stats["people"] == 7

    status = runtime.people_backfill_status()
    assert status["fetched"] == 3 and status["running"] is False


def test_web_person_api(people_env):
    _emby_client, runtime = people_env
    from fastapi import FastAPI

    from app.mediaserver.web import router as web_router

    app = FastAPI()
    app.state.db = runtime.db
    app.state.settings = runtime.settings
    app.state.data_dir = runtime.data_dir
    app.state.mediaserver = runtime
    app.include_router(web_router)
    client = TestClient(app)
    movie_id = _item_id(runtime, "movie", "测试电影")
    detail = client.get(f"/media/api/items/{movie_id}")
    assert detail.status_code == 200
    people = detail.json()["people"]
    assert people[0]["name"] == "演员甲"
    assert people[0]["poster_url"].endswith("/image/Primary")

    person_id = people[0]["id"]
    person = client.get(f"/media/api/persons/{person_id}")
    assert person.status_code == 200
    body = person.json()
    assert body["person"]["name"] == "演员甲"
    assert body["total"] == 2  # 电影 + 剧集
    assert client.get(f"/media/api/persons/{movie_id}").status_code == 404


# -- 海报墙页面 ----------------------------------------------------------------


def test_poster_wall_people_pages(tmp_path):
    from app.main import create_app

    app = create_app(tmp_path / "data", start_watcher=False)
    db = app.state.db
    lib_id = int(db.ms_create_library(
        {"name": "电影", "path": "/media/电影", "lib_type": "movies"}))
    movie_id = int(db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "name": "测试电影",
        "path": "/media/电影/测试电影.strm", "tmdb_id": 1}))
    person_id = db.ms_upsert_person(
        101, "演员甲", poster_path="media-images/tmdb-person-101-poster.jpg")
    db.ms_set_item_people(movie_id, [
        {"person_id": person_id, "role": "主角", "kind": "Actor",
         "sort_order": 0}])

    with TestClient(app) as client:
        resp = client.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text

        detail = client.get(f"/media/items/{movie_id}")
        assert detail.status_code == 200
        assert "演职员" in detail.text
        assert "演员甲" in detail.text and "主角" in detail.text
        assert f'href="/media/persons/{person_id}"' in detail.text

        person = client.get(f"/media/persons/{person_id}")
        assert person.status_code == 200
        assert "参演作品" in person.text
        assert "测试电影" in person.text

        missing = client.get("/media/persons/999999",
                             follow_redirects=False)
        assert missing.headers["location"].startswith("/media")

        # 演职员回填入口已收归媒体服务端面板
        settings_page = client.get("/media-server")
        assert "演职员回填" in settings_page.text
        assert "启动演职员回填" in settings_page.text


def test_people_backfill_tmdb_404_terminal(ms_runtime, fake_meta):
    """TMDB 详情 404 的条目终局标记，不再每轮重试；瞬时失败仍重试。"""
    fake_meta.missing_ids = {999}
    lib_id = ms_runtime.db.ms_create_library({"name": "电影", "type": "movie"})
    gone_id = ms_runtime.db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "tmdb_id": 999,
        "name": "已删条目", "path": "/media/电影/已删条目.strm"})
    flaky_id = ms_runtime.db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "tmdb_id": 998,
        "name": "瞬时失败", "path": "/media/电影/瞬时失败.strm"})

    async def _run():
        result = await ms_runtime.run_people_backfill_once()
        assert result["missing"] == 1 and result["failed"] == 1, result
        gone = ms_runtime.db.ms_get_item(gone_id)
        flaky = ms_runtime.db.ms_get_item(flaky_id)
        assert gone["people_fetched_at"], gone
        assert not flaky["people_fetched_at"], flaky
        # 第二轮只剩瞬时失败条目
        result2 = await ms_runtime.run_people_backfill_once()
        assert result2["processed"] == 1 and result2["failed"] == 1, result2

    asyncio.run(_run())
