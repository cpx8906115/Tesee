"""MP 发现：榜单解析、豆瓣降级、在库/已订阅标注、一键订阅。"""
from __future__ import annotations

import sys
from pathlib import Path

import httpx
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.db import Database
from app.mp import models
from app.mp.discover import (
    DiscoverError, DoubanClient, TMDBDiscoverClient, discover_cache_view,
    enrich_items, parse_douban_subjects, parse_tmdb_results,
    refresh_discover_cache, resolve_douban_item,
)
from app.mp.subs_service import create_subscription
from app.tesee import models as tesee_models
from mp_helpers import FakeDouban, FakeEmby, FakeTMDBDiscover, discover_item


@pytest.fixture()
def db(tmp_path):
    return Database(tmp_path / "test.db")


def test_parse_tmdb_results():
    payload = {"results": [
        {"id": 11, "title": "电影甲", "release_date": "2024-05-01",
         "poster_path": "/a.jpg", "vote_average": 8.1, "overview": "o"},
        {"id": 12, "name": "剧集乙", "first_air_date": "2023-01-01"},
        {"title": "无ID跳过"},
    ]}
    items = parse_tmdb_results(payload, "movie")
    assert len(items) == 2
    assert items[0].tmdb_id == "11" and items[0].year == "2024"
    assert items[0].poster_url.endswith("/a.jpg")
    assert items[1].title == "剧集乙" and items[1].year == "2023"


def test_parse_douban_subjects():
    payload = {"subjects": [
        {"id": "3600001", "title": "豆瓣热门片", "rate": "8.7", "cover": "https://img/x.jpg"},
        {"title": ""},
    ]}
    items = parse_douban_subjects(payload, "movie")
    assert len(items) == 1
    assert items[0].douban_id == "3600001" and items[0].vote_average == 8.7
    assert items[0].tmdb_id == ""


async def test_tmdb_board_paths():
    seen = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.url.path)
        return httpx.Response(200, json={"results": [
            {"id": 1, "title": "片", "release_date": "2024-01-01"}]})

    transport = httpx.MockTransport(handler)
    async with httpx.AsyncClient(transport=transport) as client:
        tmdb = TMDBDiscoverClient("test-tmdb-key-000", client=client)
        await tmdb.board("movie", "trending_day")
        await tmdb.board("tv", "trending_week")
        await tmdb.board("movie", "top_rated")
        counts = await tmdb.season_episode_counts("99", "tv")
    assert seen == ["/3/trending/movie/day", "/3/trending/tv/week",
                    "/3/movie/top_rated", "/3/tv/99"]
    assert counts == {}


async def test_tmdb_season_counts():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"seasons": [
            {"season_number": 0, "episode_count": 3},
            {"season_number": 1, "episode_count": 12},
            {"season_number": 2, "episode_count": 10},
        ]})

    transport = httpx.MockTransport(handler)
    async with httpx.AsyncClient(transport=transport) as client:
        tmdb = TMDBDiscoverClient("test-tmdb-key-000", client=client)
        counts = await tmdb.season_episode_counts("42")
    assert counts == {1: 12, 2: 10}


async def test_douban_hot_and_failure():
    def ok_handler(request: httpx.Request) -> httpx.Response:
        assert request.url.params.get("tag") == "热门"
        return httpx.Response(200, json={"subjects": [
            {"id": "1", "title": "热片", "rate": "9.0", "cover": ""}]})

    async with httpx.AsyncClient(transport=httpx.MockTransport(ok_handler)) as client:
        items = await DoubanClient(client=client).hot("tv")
    assert items[0].title == "热片" and items[0].media_type == "tv"

    def fail_handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(403, text="forbidden")

    async with httpx.AsyncClient(transport=httpx.MockTransport(fail_handler)) as client:
        with pytest.raises(DiscoverError):
            await DoubanClient(client=client).hot("movie")


async def test_enrich_flags(db):
    create_subscription(db, title="已订片", media_type="movie", tmdb_id="200")
    emby = FakeEmby(items=[
        {"Id": "e1", "Type": "Movie", "Name": "在库片", "ProviderIds": {"Tmdb": "100"}},
    ])
    items = [
        discover_item("在库片", "100"),
        discover_item("已订片", "200"),
        discover_item("新片", "300"),
    ]
    enriched = await enrich_items(db, items, emby=emby)
    assert enriched[0].in_library is True and enriched[0].subscribed is False
    assert enriched[1].subscribed is True and enriched[1].sub_id is not None
    assert enriched[2].in_library is False and enriched[2].subscribed is False


def test_create_subscription_dedupe_and_owned(db):
    sub_id, created = create_subscription(
        db, title="缺集剧", media_type="tv", tmdb_id="500",
        owned_eps=[1, 2, 4], missing_eps=[3], total_eps=4, season=1,
        emby_item_id="emby-9",
    )
    assert created is True
    again_id, again_created = create_subscription(
        db, title="缺集剧", media_type="tv", tmdb_id="500")
    assert again_id == sub_id and again_created is False
    assert len(tesee_models.list_subs(db)) == 1
    row = db.query_one("SELECT * FROM tesee_subs WHERE id=?", (sub_id,))
    assert row["owned_eps_count"] == 3
    assert row["owned_eps_json"] == "[1, 2, 4]"
    assert row["missing_eps_json"] == "[3]"
    assert row["total_eps"] == 4 and row["emby_item_id"] == "emby-9"


async def test_enrich_douban_title_fallback(db):
    create_subscription(db, title="豆瓣片", media_type="movie", tmdb_id="")
    emby = FakeEmby(items=[
        {"Id": "e1", "Type": "Movie", "Name": "豆瓣片", "ProviderIds": {"Tmdb": "9"}}])
    item = discover_item("豆瓣片", tmdb_id="", source="douban")
    enriched = await enrich_items(db, [item], emby=emby)
    assert enriched[0].subscribed is True and enriched[0].in_library is True


async def test_refresh_discover_cache_concurrent(db):
    import asyncio

    state = {"active": 0, "max_active": 0}

    class ConcurrentTMDB:
        api_key = "test-token-000"

        async def board(self, media_type, board):
            state["active"] += 1
            state["max_active"] = max(state["max_active"], state["active"])
            await asyncio.sleep(0.05)
            state["active"] -= 1
            return [discover_item(f"{media_type}-{board}", "100", media_type=media_type)]

    class ConcurrentDouban:
        async def hot(self, media_type, limit=20):
            state["active"] += 1
            state["max_active"] = max(state["max_active"], state["active"])
            await asyncio.sleep(0.05)
            state["active"] -= 1
            return [discover_item("豆瓣片", "", media_type=media_type, source="douban")]

    result = await refresh_discover_cache(
        db,
        {"tmdb_api_key": "test-tmdb-key-000", "mp_discover_douban_enabled": "1"},
        tmdb=ConcurrentTMDB(),
        douban=ConcurrentDouban(),
        request_timeout=1,
        total_timeout=2,
    )
    assert result["refreshed"] == 8
    assert result["failed"] == 0
    assert state["max_active"] > 1
    view = discover_cache_view(db, "tmdb", "movie", "trending_week")
    assert view["fresh"] is True and view["items"][0]["title"] == "movie-trending_week"
    assert models.get_discover_cache(db, "douban", "tv", "hot")["status"] == "ok"


async def test_refresh_discover_cache_timeout_preserves_stale(db):
    import asyncio

    models.save_discover_cache(
        db,
        source="tmdb",
        media_type="movie",
        board="trending_week",
        items=[discover_item("旧缓存片", "100").to_dict()],
        status="ok",
        fetched_at="2026-12-08T00:00:00+00:00",
        attempted_at="2026-12-08T00:00:00+00:00",
        expires_at="2026-12-08T00:30:00+00:00",
    )

    class TimeoutTMDB:
        api_key = "test-token-000"

        async def board(self, media_type, board):
            await asyncio.sleep(20)
            return []

    result = await refresh_discover_cache(
        db,
        {"tmdb_api_key": "test-tmdb-key-000"},
        tmdb=TimeoutTMDB(),
        douban=FakeDouban(),
        targets=[("tmdb", "movie", "trending_week")],
        request_timeout=0.05,
        total_timeout=0.2,
    )
    assert result["failed"] == 1
    view = discover_cache_view(db, "tmdb", "movie", "trending_week")
    assert view["status"] == "error"
    assert "超时" in view["error"]
    assert view["items"][0]["title"] == "旧缓存片"


async def test_resolve_douban_item():
    tmdb = FakeTMDBDiscover(search_items=[discover_item("解析片", "777")])
    resolved = await resolve_douban_item(tmdb, "解析片", "movie")
    assert resolved.tmdb_id == "777"
    assert await resolve_douban_item(None, "x", "movie") is None
