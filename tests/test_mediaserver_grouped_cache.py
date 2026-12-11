"""分组结构缓存与播放状态解耦测试（第四轮 A 续修）。

背景：播放进度每约 10 秒写入 playstate，旧实现代际包含播放
状态写，分组结构缓存恒失效、每请求冷重建（NAS 实测递归
Episode 100 热请求 1.3–2.7s）。新实现：结构只按条目/媒体流
代际失效，merged_ps 按页现算，ps 过滤单独缓存。

覆盖：
- 进度写入后默认列表不触发结构重建且 UserData 立即反映新进度
- ps 过滤结果与旧实现口径（全量合并后过滤的参照实现）一致
- 条目/媒体流变化仍失效结构（流变化可翻转主版本）
- DatePlayed 排序仍随播放状态变化（ps 依赖结构路径）
- 搜索分组结构同样不被进度写冲掉
"""

from __future__ import annotations

import time

from tests.test_mediaserver_helpers import ms_db  # noqa: F401


def _streams(width: int, height: int) -> list[dict]:
    return [
        {"Type": "Video", "Codec": "hevc", "Index": 0, "Width": width,
         "Height": height, "IsDefault": True},
        {"Type": "Audio", "Codec": "aac", "Index": 1, "Channels": 2,
         "IsDefault": True},
    ]


def _seed(db):
    """双源电影/单集 + 单源条目 + 用户，返回关键 id。"""
    movie_lib = db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    tv_lib = db.ms_create_library({
        "name": "剧集", "path": "/tv", "lib_type": "tvshows"})
    # 电影甲双源：原行 1080 真实流为主版，副版无流
    movie1 = db.ms_upsert_item({
        "library_id": movie_lib, "type": "movie", "name": "电影甲",
        "tmdb_id": 1, "year": 2024, "path": "/movies/a.strm",
        "source_path": "/115open/a.mkv", "poster_path": "posters/1.jpg",
        "runtime_ticks": 3600 * 10_000_000})
    db.ms_set_media_streams(movie1, _streams(1920, 1080), source="test")
    movie1_alt = db.ms_upsert_item({
        "library_id": movie_lib, "type": "movie", "name": "电影甲",
        "tmdb_id": 1, "year": 2024, "path": "/gy/a.strm",
        "source_path": "/光鸭/a.mkv",
        "runtime_ticks": 3600 * 10_000_000})
    movie2 = db.ms_upsert_item({
        "library_id": movie_lib, "type": "movie", "name": "电影乙",
        "tmdb_id": 2, "year": 2023, "path": "/movies/b.strm",
        "runtime_ticks": 3600 * 10_000_000})
    movie3 = db.ms_upsert_item({
        "library_id": movie_lib, "type": "movie", "name": "电影丙",
        "tmdb_id": 3, "year": 2022, "path": "/movies/c.strm",
        "runtime_ticks": 3600 * 10_000_000})
    # 流翻转主版用双源对：A 有海报无流（初始主版），B 无海报无流
    flip_a = db.ms_upsert_item({
        "library_id": movie_lib, "type": "movie", "name": "翻转片",
        "tmdb_id": 9, "year": 2024, "path": "/movies/flip-a.strm",
        "poster_path": "posters/9.jpg",
        "runtime_ticks": 3600 * 10_000_000})
    flip_b = db.ms_upsert_item({
        "library_id": movie_lib, "type": "movie", "name": "翻转片",
        "tmdb_id": 9, "year": 2024, "path": "/gy/flip-b.strm",
        "runtime_ticks": 3600 * 10_000_000})
    series = db.ms_upsert_item({
        "library_id": tv_lib, "type": "series", "name": "测试剧",
        "path": "/tv/测试剧", "year": 2024, "tmdb_id": 10})
    season = db.ms_upsert_item({
        "library_id": tv_lib, "parent_id": series, "type": "season",
        "name": "Season 1", "path": "/tv/测试剧/Season 1",
        "season_no": 1})
    eps = []
    for ep in (1, 2, 3):
        eps.append(db.ms_upsert_item({
            "library_id": tv_lib, "parent_id": season, "type": "episode",
            "name": f"第{ep}集", "path": f"/tv/测试剧/Season 1/e{ep}.strm",
            "season_no": 1, "episode_no": ep,
            "runtime_ticks": 1440 * 10_000_000}))
    # E1 光鸭副版 2160 为主版
    db.ms_set_media_streams(eps[0], _streams(1920, 1080), source="test")
    e1_alt = db.ms_upsert_item({
        "library_id": tv_lib, "parent_id": season, "type": "episode",
        "name": "第1集", "path": "/gy/测试剧/S01E01.strm",
        "source_path": "/光鸭/测试剧/S01E01.mkv",
        "season_no": 1, "episode_no": 1,
        "runtime_ticks": 1440 * 10_000_000})
    db.ms_set_media_streams(e1_alt, _streams(3840, 2160), source="test")
    user = db.ms_create_user({
        "name": "davide", "password": "secret123", "is_admin": 1})
    return {
        "movie_lib": movie_lib, "tv_lib": tv_lib, "user": user,
        "movie1": movie1, "movie1_alt": movie1_alt,
        "movie2": movie2, "movie3": movie3,
        "flip_a": flip_a, "flip_b": flip_b,
        "series": series, "eps": eps, "e1_alt": e1_alt,
    }


def _builds(db) -> int:
    return int(getattr(db, "_ms_grouped_structure_builds", 0))


def _poll(fn, predicate, timeout: float = 15.0):
    """SWR 路径轮询至 predicate 成立（后台重建完成）后返回结果。

    SWR 后台重建同键 10 秒节流：紧邻两次代际变化时第二次
    重建须等节流窗过后由后续请求触发，轮询窗须覆盖之。
    """
    result = fn()
    deadline = time.monotonic() + timeout
    while not predicate(result) and time.monotonic() < deadline:
        time.sleep(0.02)
        result = fn()
    return result


def _grouped_episodes(db, user, **kwargs):
    return db.ms_query_items_grouped(
        recursive=True, types=["episode"], limit=100,
        user_id=user, **kwargs)


def _reference_filtered_ids(db, user, *, types, played=None,
                            favorite=None, resumable=None):
    """旧实现口径参照：全量行分组 -> 组级 merged_ps -> 过滤。"""
    rows, _total = db.ms_query_items(
        recursive=True, types=types, limit=None, user_id=user)
    primaries, version_map = db.ms_group_item_rows(rows, user_id=user)
    out = []
    for primary in primaries:
        merged = db._ms_merged_ps(version_map[int(primary["id"])])
        if db._ms_ps_filter_match(merged, played, favorite, resumable):
            out.append(int(primary["id"]))
    return out


def test_progress_writes_do_not_rebuild_structure(ms_db):
    ids = _seed(ms_db)
    user = ids["user"]
    rows, total, _vm = _grouped_episodes(ms_db, user)
    assert total == 3
    builds0 = _builds(ms_db)
    structure_gen0 = ms_db.ms_structure_generation()
    playstate_gen0 = ms_db.ms_playstate_generation()
    items_gen0 = ms_db.ms_items_generation()

    e2 = ids["eps"][1]
    for i in range(1, 21):
        position = i * 100_000
        ms_db.ms_upsert_playstate(
            user, e2, position_ticks=position, played=False,
            last_played_at=f"2026-12-11T10:{i:02d}:00+00:00")
        rows, total, _vm = _grouped_episodes(ms_db, user)
        assert total == 3
        row = [r for r in rows if int(r["id"]) == e2][0]
        # 按页现算：进度写入后 UserData 立即反映新进度
        assert int(row["ps_position_ticks"]) == position
    # 20 次进度写 + 20 次列表：结构零重建、结构代际未动
    assert _builds(ms_db) == builds0
    assert ms_db.ms_structure_generation() == structure_gen0
    # ps 代际与对外条目代际（网页列表/快照失效口径）仍递增
    assert ms_db.ms_playstate_generation() > playstate_gen0
    assert ms_db.ms_items_generation() > items_gen0

    # 双源组：副版本进度（最近活动）立即合并到主条目
    ms_db.ms_upsert_playstate(
        user, ids["eps"][0], position_ticks=777_000, played=False,
        last_played_at="2026-12-11T12:00:00+00:00")
    rows, _total, _vm = _grouped_episodes(ms_db, user)
    e1 = [r for r in rows if int(r["episode_no"] or 0) == 1][0]
    assert int(e1["id"]) == ids["e1_alt"]  # 主版仍为光鸭 2160
    assert int(e1["ps_position_ticks"]) == 777_000
    assert _builds(ms_db) == builds0


def test_ps_filters_match_reference(ms_db):
    ids = _seed(ms_db)
    user = ids["user"]
    # E1 副版已看（组级已看）、E2 续播、E3 收藏+续播
    ms_db.ms_upsert_playstate(
        user, ids["eps"][0], played=True, play_count=1,
        last_played_at="2026-12-11T10:00:00+00:00")
    ms_db.ms_upsert_playstate(
        user, ids["eps"][1], position_ticks=500_000, played=False,
        last_played_at="2026-12-11T10:05:00+00:00")
    ms_db.ms_upsert_playstate(
        user, ids["eps"][2], position_ticks=900_000, favorite=True,
        played=False, last_played_at="2026-12-11T10:06:00+00:00")
    # 电影甲副版收藏、电影乙已看
    ms_db.ms_upsert_playstate(user, ids["movie1_alt"], favorite=True)
    ms_db.ms_upsert_playstate(user, ids["movie2"], played=True,
                              play_count=2)

    combos = [
        {"played": True}, {"played": False}, {"favorite": True},
        {"favorite": False}, {"resumable": True}, {"resumable": False},
        {"played": False, "resumable": True},
        {"favorite": True, "resumable": True},
    ]
    for types in (["episode"], ["movie"]):
        for combo in combos:
            expected = _reference_filtered_ids(
                ms_db, user, types=types, **combo)
            rows, total, _vm = ms_db.ms_query_items_grouped(
                recursive=True, types=types, limit=None,
                user_id=user, **combo)
            assert [int(r["id"]) for r in rows] == expected, (
                types, combo)
            assert total == len(expected), (types, combo)

    # ps 过滤查询不触发结构重建（结构已建、过滤层独立缓存）
    builds0 = _builds(ms_db)
    # 进度变化后过滤结果随之更新（SWR 后台重建，轮询至一致）
    ms_db.ms_upsert_playstate(
        user, ids["eps"][1], played=True, play_count=1,
        position_ticks=0, last_played_at="2026-12-11T11:00:00+00:00")
    expected = _reference_filtered_ids(
        ms_db, user, types=["episode"], played=True)
    rows, total, _vm = _poll(
        lambda: ms_db.ms_query_items_grouped(
            recursive=True, types=["episode"], limit=None,
            user_id=user, played=True),
        lambda res: [int(r["id"]) for r in res[0]] == expected)
    assert [int(r["id"]) for r in rows] == expected
    assert total == len(expected)
    assert _builds(ms_db) == builds0
    # 过滤页 UserData 现算：E2 已看立即反映
    e2 = [r for r in rows if int(r["id"]) == ids["eps"][1]][0]
    assert int(e2["ps_played"]) == 1


def test_item_and_stream_writes_invalidate_structure(ms_db):
    ids = _seed(ms_db)
    user = ids["user"]
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, types=["movie"], limit=None, user_id=user)
    assert total == 4  # 甲/乙/丙/翻转片（双源各合并为一）
    builds0 = _builds(ms_db)

    # 条目新增：结构代际递增、总数最终 +1、结构重建
    gen0 = ms_db.ms_structure_generation()
    ms_db.ms_upsert_item({
        "library_id": ids["movie_lib"], "type": "movie",
        "name": "电影丁", "tmdb_id": 4, "year": 2025,
        "path": "/movies/d.strm"})
    assert ms_db.ms_structure_generation() > gen0
    _rows, total, _vm = _poll(
        lambda: ms_db.ms_query_items_grouped(
            recursive=True, types=["movie"], limit=None, user_id=user),
        lambda res: res[1] == 5)
    assert total == 5
    assert _builds(ms_db) > builds0

    # 媒体流变化：结构代际递增且主版本翻转（B 获 2160 真实流）
    rows, _total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, types=["movie"], limit=None, user_id=user)
    flip = [r for r in rows if int(r["tmdb_id"] or 0) == 9][0]
    assert int(flip["id"]) == ids["flip_a"]  # 有海报者初始为主版
    gen0 = ms_db.ms_structure_generation()
    builds0 = _builds(ms_db)
    ms_db.ms_set_media_streams(
        ids["flip_b"], _streams(3840, 2160), source="test")
    assert ms_db.ms_structure_generation() > gen0
    rows, _total, _vm = _poll(
        lambda: ms_db.ms_query_items_grouped(
            recursive=True, types=["movie"], limit=None, user_id=user),
        lambda res: [int(r["id"]) for r in res[0]
                     if int(r["tmdb_id"] or 0) == 9] == [ids["flip_b"]])
    flip = [r for r in rows if int(r["tmdb_id"] or 0) == 9][0]
    assert int(flip["id"]) == ids["flip_b"]
    assert _builds(ms_db) > builds0


def test_dateplayed_order_follows_playstate(ms_db):
    ids = _seed(ms_db)
    user = ids["user"]
    ms_db.ms_upsert_playstate(
        user, ids["movie2"], position_ticks=1000,
        last_played_at="2026-12-11T10:00:00+00:00")
    ms_db.ms_upsert_playstate(
        user, ids["movie3"], position_ticks=1000,
        last_played_at="2026-12-11T11:00:00+00:00")

    def _order():
        rows, _total, _vm = ms_db.ms_query_items_grouped(
            recursive=True, types=["movie"], limit=None,
            user_id=user, sort="DatePlayed", sort_order="Descending")
        return [int(r["id"]) for r in rows]

    order = _order()
    assert order.index(ids["movie3"]) < order.index(ids["movie2"])
    # 更新最近播放后组序随之翻转（ps 依赖结构路径 SWR 重建）
    ms_db.ms_upsert_playstate(
        user, ids["movie2"], position_ticks=2000,
        last_played_at="2026-12-11T12:00:00+00:00")
    order = _poll(
        _order,
        lambda o: o.index(ids["movie2"]) < o.index(ids["movie3"]))
    assert order.index(ids["movie2"]) < order.index(ids["movie3"])


def test_search_structure_not_rebuilt_on_progress(ms_db):
    ids = _seed(ms_db)
    user = ids["user"]
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, search="电影", limit=50, user_id=user)
    assert total >= 3
    builds0 = _builds(ms_db)
    ms_db.ms_upsert_playstate(
        user, ids["movie2"], position_ticks=424_242, played=False,
        last_played_at="2026-12-11T10:00:00+00:00")
    rows, _total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, search="电影", limit=50, user_id=user)
    assert _builds(ms_db) == builds0
    row = [r for r in rows if int(r["id"]) == ids["movie2"]][0]
    assert int(row["ps_position_ticks"]) == 424_242
    # 搜索 + ps 过滤：与未过滤搜索结果按组级合并状态过滤一致
    ms_db.ms_upsert_playstate(user, ids["movie3"], played=True,
                              play_count=1)
    all_rows, _t, version_map = ms_db.ms_query_items_grouped(
        recursive=True, search="电影", limit=50, user_id=user)
    expected = [
        int(r["id"]) for r in all_rows
        if ms_db._ms_ps_filter_match(
            ms_db._ms_merged_ps(version_map[int(r["id"])]),
            True, None, None)]
    rows, total, _vm = _poll(
        lambda: ms_db.ms_query_items_grouped(
            recursive=True, search="电影", limit=50, user_id=user,
            played=True),
        lambda res: [int(r["id"]) for r in res[0]] == expected)
    assert [int(r["id"]) for r in rows] == expected
    assert total == len(expected)
    assert _builds(ms_db) == builds0
