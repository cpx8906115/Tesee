import asyncio

import httpx

from app.parser import parse_filename
from app.tmdb import TMDBClient, TMDBMatch, pick_best

TV_SEARCH_RESPONSE = {
    "results": [
        {
            "id": 123456,
            "name": "示例动画",
            "original_name": "Example Animation",
            "first_air_date": "2023-06-22",
            "genre_ids": [16, 10765],
            "origin_country": ["CN"],
            "popularity": 42.5,
        },
        {
            "id": 999,
            "name": "示例动画外传",
            "original_name": "Example Animation Extra",
            "first_air_date": "2020-01-01",
            "genre_ids": [16],
            "origin_country": ["CN"],
            "popularity": 1.0,
        },
    ]
}

MOVIE_SEARCH_RESPONSE = {
    "results": [
        {
            "id": 630586,
            "title": "致命弯道：重启版",
            "original_title": "Wrong Turn",
            "release_date": "2021-01-26",
            "genre_ids": [27],
            "popularity": 30.0,
        }
    ]
}

TV_DETAIL = {
    "id": 123456,
    "name": "示例动画",
    "original_name": "Example Animation",
    "first_air_date": "2023-06-22",
    "genres": [{"id": 16, "name": "动画"}],
    "origin_country": ["CN"],
    "popularity": 42.5,
}


def _run(coro):
    return asyncio.run(coro)


def _client(handler):
    transport = httpx.MockTransport(handler)
    return httpx.AsyncClient(transport=transport, base_url="https://api.themoviedb.org/3")


def test_search_tv_parsing():
    seen = {}

    def handler(request: httpx.Request) -> httpx.Response:
        seen["url"] = str(request.url)
        return httpx.Response(200, json=TV_SEARCH_RESPONSE)

    async def main():
        client = _client(handler)
        tmdb = TMDBClient("fake-key", client=client)
        matches = await tmdb.search_tv("示例动画", 2023)
        await client.aclose()
        return matches

    matches = _run(main())
    assert len(matches) == 2
    first = matches[0]
    assert first.id == 123456
    assert first.title == "示例动画"
    assert first.original_title == "Example Animation"
    assert first.year == 2023
    assert first.media_type == "tv"
    assert first.genre_ids == [16, 10765]
    assert first.origin_country == ["CN"]
    assert "language=zh-CN" in seen["url"]
    assert "query=" in seen["url"]


def test_search_movie_parsing():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json=MOVIE_SEARCH_RESPONSE)

    async def main():
        client = _client(handler)
        tmdb = TMDBClient("fake-key", client=client)
        matches = await tmdb.search_movie("Wrong Turn", 2021)
        await client.aclose()
        return matches

    matches = _run(main())
    assert len(matches) == 1
    assert matches[0].id == 630586
    assert matches[0].title == "致命弯道：重启版"
    assert matches[0].year == 2021
    assert matches[0].media_type == "movie"


def test_search_empty_results():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"results": []})

    async def main():
        client = _client(handler)
        tmdb = TMDBClient("fake-key", client=client)
        matches = await tmdb.search_tv("不存在的剧")
        await client.aclose()
        return matches

    assert _run(main()) == []


def test_search_http_error_returns_empty():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(401, json={"status_message": "Invalid API key"})

    async def main():
        client = _client(handler)
        tmdb = TMDBClient("bad-key", client=client)
        matches = await tmdb.search_tv("示例动画")
        await client.aclose()
        return matches

    assert _run(main()) == []


def test_get_tv_detail():
    def handler(request: httpx.Request) -> httpx.Response:
        assert "/tv/123456" in str(request.url)
        return httpx.Response(200, json=TV_DETAIL)

    async def main():
        client = _client(handler)
        tmdb = TMDBClient("fake-key", client=client)
        match = await tmdb.get_tv(123456)
        await client.aclose()
        return match

    match = _run(main())
    assert match is not None
    assert match.id == 123456
    assert match.genre_ids == [16]
    assert match.year == 2023


def test_pick_best_cn_title_hit():
    parsed = parse_filename("示例动画 第107集 4K.mkv")
    matches = [
        TMDBMatch(id=999, title="示例动画外传", original_title="Extra", year=2020, media_type="tv"),
        TMDBMatch(id=123456, title="示例动画", original_title="Example Animation", year=2023, media_type="tv"),
    ]
    best, score = pick_best(matches, parsed)
    assert best is not None and best.id == 123456
    assert score >= 0.6


def test_pick_best_original_title_hit():
    parsed = parse_filename("Wrong.Turn.2021.2160p.WEB-DL.mkv")
    matches = [
        TMDBMatch(id=630586, title="致命弯道：重启版", original_title="Wrong Turn", year=2021, media_type="movie"),
        TMDBMatch(id=111, title="致命弯道", original_title="Wrong Turn 2", year=2007, media_type="movie"),
    ]
    best, score = pick_best(matches, parsed)
    assert best is not None and best.id == 630586
    assert score > 0.9


def test_pick_best_year_bonus():
    parsed = parse_filename("仙逆.2023.S01E170.mkv")
    wrong_year = TMDBMatch(id=1, title="仙逆", original_title="", year=2010, media_type="tv")
    right_year = TMDBMatch(id=2, title="仙逆", original_title="", year=2023, media_type="tv")
    best, score = pick_best([wrong_year, right_year], parsed)
    assert best is not None and best.id == 2
    _, wrong_score = pick_best([wrong_year], parsed)
    assert score > wrong_score


def test_pick_best_no_matches():
    parsed = parse_filename("示例动画.mkv")
    best, score = pick_best([], parsed)
    assert best is None
    assert score == 0.0


def test_pick_best_unrelated_low_score():
    parsed = parse_filename("示例动画 第107集.mkv")
    matches = [TMDBMatch(id=5, title="完全无关的电影", original_title="Unrelated", year=1999, media_type="movie")]
    _, score = pick_best(matches, parsed)
    assert score < 0.6
