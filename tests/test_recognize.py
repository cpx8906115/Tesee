import asyncio

from app.recognize import recognize
from app.tmdb import TMDBMatch

EXAMPLE = TMDBMatch(
    id=123456, title="示例动画", original_title="Example Animation",
    year=2023, media_type="tv", genre_ids=[16], origin_country=["CN"],
    popularity=42.5,
)


def _run(coro):
    return asyncio.run(coro)


class FakeTMDB:
    """可编程的假 TMDB：search_results 按标题关键字返回，detail 按 id 返回。"""

    def __init__(self, search_map=None, detail_map=None):
        self.search_map = search_map or {}
        self.detail_map = detail_map or {}
        self.search_calls = []
        self.detail_calls = []

    async def search_tv(self, title, year=None):
        self.search_calls.append(("tv", title, year))
        return list(self.search_map.get(title, []))

    async def search_movie(self, title, year=None):
        self.search_calls.append(("movie", title, year))
        return list(self.search_map.get(title, []))

    async def get_tv(self, tmdb_id):
        self.detail_calls.append(("tv", tmdb_id))
        return self.detail_map.get(("tv", tmdb_id))

    async def get_movie(self, tmdb_id):
        self.detail_calls.append(("movie", tmdb_id))
        return self.detail_map.get(("movie", tmdb_id))


class FakeAI:
    def __init__(self, result):
        self.result = result
        self.calls = []

    async def parse(self, name):
        self.calls.append(name)
        return self.result


def test_hint_direct_hit():
    tmdb = FakeTMDB(detail_map={("tv", 123456): EXAMPLE})
    hint = {"tmdb_id": 123456, "media_type": "tv", "season": 2}
    rec = _run(recognize("示例动画 EP107.mkv", hint, tmdb, None))
    assert rec.match is not None and rec.match.id == 123456
    assert rec.confidence == 1.0
    assert rec.used_ai is False
    assert rec.season == 2  # 季取 hint
    assert rec.episode == 107
    assert tmdb.search_calls == []  # 直达不搜索


def test_search_hit_without_ai():
    tmdb = FakeTMDB(search_map={"示例动画": [EXAMPLE]})
    ai = FakeAI({"title": "不应被调用"})
    rec = _run(recognize("示例动画 第107集 4K.mkv", None, tmdb, ai, use_ai=True))
    assert rec.match is not None and rec.match.id == 123456
    assert rec.confidence >= 0.6
    assert rec.used_ai is False
    assert ai.calls == []


def test_low_confidence_triggers_ai_then_hit():
    # 规则标题 ExampleAnimation 搜不到；AI 给出中文名后命中
    tmdb = FakeTMDB(search_map={"示例动画": [EXAMPLE]})
    ai = FakeAI({
        "type": "tv", "title": "示例动画", "original_title": "Example Animation",
        "year": 2023, "season": 1, "episode": 107,
        "resolution": "2160p", "source": "WEB-DL", "release_group": None,
    })
    rec = _run(recognize("ExampleAnimation.EP107.2160p.WEB-DL.H.265.mkv", None, tmdb, ai, use_ai=True))
    assert ai.calls, "低置信应触发 AI"
    assert rec.used_ai is True
    assert rec.ai_result is not None
    assert rec.match is not None and rec.match.id == 123456
    assert rec.confidence >= 0.6
    assert rec.episode == 107


def test_low_confidence_ai_disabled_no_match():
    tmdb = FakeTMDB(search_map={})
    ai = FakeAI({"title": "示例动画"})
    rec = _run(recognize("ExampleAnimation.EP107.mkv", None, tmdb, ai, use_ai=False))
    assert ai.calls == []
    assert rec.match is None
    assert rec.used_ai is False


def test_ai_fails_still_unmatched():
    tmdb = FakeTMDB(search_map={})
    ai = FakeAI(None)
    rec = _run(recognize("ExampleAnimation.EP107.mkv", None, tmdb, ai, use_ai=True))
    assert ai.calls
    assert rec.match is None
    assert rec.used_ai is False


def test_ai_season_episode_fallback():
    # 文件名无集数信息，AI 补季集
    tmdb = FakeTMDB(search_map={"示例动画": [EXAMPLE]})
    ai = FakeAI({
        "type": "tv", "title": "示例动画", "original_title": None,
        "year": 2023, "season": 3, "episode": 9,
        "resolution": None, "source": None, "release_group": None,
    })
    rec = _run(recognize("ExampleAnimation.mkv", None, tmdb, ai, use_ai=True))
    assert rec.match is not None
    assert rec.season == 3
    assert rec.episode == 9


def test_hint_miss_falls_back_to_search():
    tmdb = FakeTMDB(search_map={"示例动画": [EXAMPLE]}, detail_map={})
    hint = {"tmdb_id": 424242, "media_type": "tv", "season": None}
    rec = _run(recognize("示例动画 第107集.mkv", hint, tmdb, None))
    assert rec.match is not None and rec.match.id == 123456
    assert rec.confidence < 1.0  # 走搜索路径，不是直达
