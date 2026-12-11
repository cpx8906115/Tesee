"""第四轮 A+F：搜索索引/相关性排序与接口提速的 DB 层回归测试。

覆盖：内存搜索索引（中文子串、英文大小写、拼音首字母含多音字、
多 token AND、剧名命中单集）、相关性排序（精确>前缀>子串、年份
辅助、剧集先于其单集）、分组搜索计数与播放状态过滤、人物搜索、
演职员批量等价性、完整行单查、版本评分 SQL 等价性、下一集
瘦身路径、索引随改名失效。
"""

from __future__ import annotations

import time

from tests.test_mediaserver_helpers import ms_db, ms_settings  # noqa: F401


def _seed_search(db):
    lib = db.ms_create_library({"name": "电影", "path": "/movies",
                                "lib_type": "movies"})
    tv = db.ms_create_library({"name": "剧集", "path": "/tv",
                               "lib_type": "tvshows"})
    ids = {}
    ids["avengers1"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "复仇者联盟",
        "sort_name": "复仇者联盟", "year": 2012, "tmdb_id": 24428,
        "path": "/movies/avengers1.strm",
        "source_path": "/115/Avengers.2012.1080p.mkv"})
    ids["avengers4"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "复仇者联盟4：终局之战",
        "sort_name": "复仇者联盟4：终局之战", "year": 2019, "tmdb_id": 299534,
        "path": "/movies/avengers4.strm",
        "source_path": "/115/Avengers.Endgame.2019.2160p.mkv"})
    ids["avenger"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "复仇者",
        "sort_name": "复仇者", "year": 2019, "tmdb_id": 999001,
        "path": "/movies/avenger.strm",
        "source_path": "/115/Avenger.2019.mkv"})
    ids["tokyo"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "东京复仇者2",
        "sort_name": "东京复仇者2", "year": 2023, "tmdb_id": 999002,
        "path": "/movies/tokyo.strm",
        "source_path": "/115/Tokyo.Revengers.2.mkv"})
    ids["english"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "The Avengers",
        "sort_name": "The Avengers", "year": 2012, "tmdb_id": 999003,
        "path": "/movies/the-avengers.strm",
        "source_path": "/115/The.Avengers.2012.mkv"})
    ids["chongqing"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "重庆森林",
        "sort_name": "重庆森林", "year": 1994, "tmdb_id": 11104,
        "path": "/movies/chongqing.strm",
        "source_path": "/115/Chungking.Express.mkv"})
    series = db.ms_upsert_item({
        "library_id": tv, "type": "series", "name": "大夏守墓人",
        "sort_name": "大夏守墓人", "year": 2026, "tmdb_id": 999010,
        "path": "/tv/大夏守墓人"})
    season = db.ms_upsert_item({
        "library_id": tv, "parent_id": series, "type": "season",
        "name": "Season 1", "path": "/tv/大夏守墓人/Season 1",
        "season_no": 1})
    eps = []
    for ep_no, title in ((1, "血脉觉醒"), (2, "深入险境，守墓之责")):
        eps.append(db.ms_upsert_item({
            "library_id": tv, "parent_id": season, "type": "episode",
            "name": title, "sort_name": title, "season_no": 1,
            "episode_no": ep_no,
            "path": f"/tv/大夏守墓人/Season 1/e{ep_no}.strm",
            "source_path": f"/115/dxsmr/S01E{ep_no:02d}.mkv"}))
    ids["series"] = series
    ids["season"] = season
    ids["eps"] = eps
    actor = db.ms_upsert_person(5001, "刘德华", poster_path="people/ldh.jpg")
    ids["actor"] = actor
    db.ms_set_item_people(ids["avengers1"], [
        {"person_id": actor, "role": "主演", "kind": "Actor",
         "sort_order": 0}])
    db.ms_set_item_people(series, [
        {"person_id": actor, "role": "配音", "kind": "Actor",
         "sort_order": 0}])
    user = db.ms_create_user({"name": "davide", "password": "secret123",
                              "is_admin": 1})
    ids["user"] = user
    ids["lib"] = lib
    ids["tv"] = tv
    return ids


def _grouped_names(db, term, **kw):
    rows, total, _vm = db.ms_query_items_grouped(
        recursive=True, search=term, limit=50, **kw)
    return [r["name"] for r in rows], total


def test_search_ranking_exact_prefix_substring(ms_db):
    _seed_search(ms_db)
    names, total = _grouped_names(ms_db, "复仇者")
    # 精确「复仇者」第一，前缀次之（新年份先），子串「东京复仇者2」最后
    assert names[0] == "复仇者"
    assert names.index("复仇者联盟4：终局之战") < names.index("复仇者联盟")
    assert names[-1] == "东京复仇者2"
    assert total == 4


def test_search_series_before_episodes(ms_db):
    ids = _seed_search(ms_db)
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, types=["movie", "series", "episode"],
        search="大夏", limit=50)
    assert rows[0]["id"] == ids["series"]  # 剧集本体首条命中
    # 单集经所属剧名命中（排在剧集之后）
    ep_ids = {r["id"] for r in rows if r["type"] == "episode"}
    assert ep_ids == set(ids["eps"])
    # 单集自身标题子串命中
    names, _total = _grouped_names(ms_db, "守墓")
    assert names[0] == "大夏守墓人"
    assert "深入险境，守墓之责" in names


def test_search_pinyin_initials_and_polyphone(ms_db):
    ids = _seed_search(ms_db)
    names, _total = _grouped_names(ms_db, "dxsmr")
    assert names[0] == "大夏守墓人"
    names, _total = _grouped_names(ms_db, "fczlm")
    assert names[0] == "复仇者联盟"
    # 多音字：重庆 重读 chong，cqsl 与主读音 zqsl 均可命中
    for term in ("cqsl", "zqsl"):
        names, _total = _grouped_names(ms_db, term)
        assert names and names[0] == "重庆森林", term
    assert ids["chongqing"]


def test_search_english_casefold_and_multi_token(ms_db):
    _seed_search(ms_db)
    names, _total = _grouped_names(ms_db, "avengers")
    assert names[0] == "The Avengers"
    names, _total = _grouped_names(ms_db, "复仇者 终局")
    assert names == ["复仇者联盟4：终局之战"]


def test_search_library_and_type_filters(ms_db):
    ids = _seed_search(ms_db)
    rows, total = ms_db.ms_query_items(
        library_id=ids["tv"], search="复仇者", recursive=True)
    assert total == 0 and rows == []
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, types=["series"], search="大夏", limit=50)
    assert [r["id"] for r in rows] == [ids["series"]] and total == 1
    # 未限定类型时人物不混入；显式 Person 类型才返回人物
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, search="刘德华", limit=50)
    assert all(r["type"] != "person" for r in rows)
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, types=["person"], search="刘德华", limit=50)
    assert [r["id"] for r in rows] == [ids["actor"]]


def test_search_grouped_played_filter(ms_db):
    ids = _seed_search(ms_db)
    ms_db.ms_upsert_playstate(
        ids["user"], ids["avengers1"], played=True, play_count=1)
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, search="复仇者", user_id=ids["user"],
        played=True, limit=50)
    assert [r["id"] for r in rows] == [ids["avengers1"]] and total == 1
    rows, total, _vm = ms_db.ms_query_items_grouped(
        recursive=True, search="复仇者", user_id=ids["user"],
        played=False, limit=50)
    assert ids["avengers1"] not in {r["id"] for r in rows}


def test_search_index_follows_rename(ms_db):
    ids = _seed_search(ms_db)
    _names, total = _grouped_names(ms_db, "新片名")
    assert total == 0
    assert ms_db.ms_update_item(ids["tokyo"], {"name": "新片名测试"})
    # 索引 SWR 后台重建：轮询等待新名可搜到
    deadline = time.monotonic() + 5
    found = []
    while time.monotonic() < deadline:
        found, _total = _grouped_names(ms_db, "新片名")
        if found:
            break
        time.sleep(0.05)
    assert found == ["新片名测试"]


def test_people_search_pinyin(ms_db):
    ids = _seed_search(ms_db)
    rows, total = ms_db.ms_query_people(search="ldh")
    assert total == 1 and rows[0]["id"] == ids["actor"]
    rows, total = ms_db.ms_query_people(search="刘")
    assert total == 1 and rows[0]["id"] == ids["actor"]


def test_effective_people_batch_matches_single(ms_db):
    ids = _seed_search(ms_db)
    items, _total = ms_db.ms_query_items(
        ids=[ids["avengers1"], ids["series"], *ids["eps"]], limit=10)
    batch = ms_db.ms_effective_people_batch(items)
    for item in items:
        single = ms_db.ms_get_item_people_effective(int(item["id"]))
        assert [p["person_id"] for p in batch[int(item["id"])]] == [
            p["person_id"] for p in single]
    # 单集继承剧集演职员
    assert batch[ids["eps"][0]][0]["name"] == "刘德华"


def test_get_item_full_fields(ms_db):
    ids = _seed_search(ms_db)
    ms_db.ms_upsert_playstate(
        ids["user"], ids["eps"][0], position_ticks=12345)
    row = ms_db.ms_get_item_full(ids["eps"][0], user_id=ids["user"])
    assert row["series_id"] == ids["series"]
    assert row["series_name"] == "大夏守墓人"
    assert row["ps_position_ticks"] == 12345
    assert row["child_count"] == 0 and row["recursive_item_count"] == 0
    series = ms_db.ms_get_item_full(ids["series"])
    assert series["child_count"] == 1
    assert series["recursive_item_count"] == 2
    assert ms_db.ms_get_item_full(999999) is None


def test_version_scores_match_media_batch(ms_db):
    ids = _seed_search(ms_db)
    from app.mediaserver.versions import order_versions

    ms_db.ms_set_media_streams(ids["avengers1"], [
        {"Type": "Video", "Codec": "hevc", "Index": 0,
         "Width": 1920, "Height": 1080}])
    ms_db.ms_set_media_streams(ids["avengers4"], [
        {"Type": "Video", "Codec": "hevc", "Index": 0,
         "Width": 3840, "Height": 2160}])
    item_ids = [ids["avengers1"], ids["avengers4"], ids["avenger"]]
    scores = ms_db.ms_media_version_scores(item_ids)
    assert scores[ids["avengers1"]] == (1, 1920 * 1080)
    assert scores[ids["avengers4"]] == (1, 3840 * 2160)
    assert ids["avenger"] not in scores  # 无流记录不入表
    rows = [ms_db.ms_get_item(i) for i in item_ids]
    by_scores = [r["id"] for r in order_versions(rows, scores=scores)]
    media_map = ms_db.ms_get_media_streams_batch(item_ids)
    by_media = [r["id"] for r in order_versions(rows, media_map)]
    assert by_scores == by_media


def test_mv_stem_group_prefilter(ms_db):
    lib = ms_db.ms_create_library({"name": "电影", "path": "/m",
                                   "lib_type": "movies"})
    first = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "无TMDB片",
        "path": "/m/Some.Movie.2020.1080p.strm",
        "source_path": "/115/Some.Movie.2020.1080p.mkv"})
    second = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "无TMDB片",
        "path": "/gy/Some.Movie.2020.2160p.strm",
        "source_path": "/光鸭/Some.Movie.2020.2160p.mkv"})
    # 两版 stem 不同（1080p/2160p）不合并；同 stem 才合并
    group = ms_db.ms_version_group(first)
    assert [g["id"] for g in group] == [first]
    third = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "无TMDB片",
        "path": "/gy/Some.Movie.2020.1080p.strm",
        "source_path": "/光鸭/Some.Movie.2020.1080p.mkv"})
    group = ms_db.ms_version_group(first)
    assert {g["id"] for g in group} == {first, third}
    assert second not in {g["id"] for g in group}


def test_next_up_grouped_dual_source(ms_db):
    ids = _seed_search(ms_db)
    # 双源同集：光鸭版 E2 与 115 版 E2 同组
    dup_ep = ms_db.ms_upsert_item({
        "library_id": ids["tv"], "parent_id": ids["season"],
        "type": "episode", "name": "深入险境，守墓之责",
        "season_no": 1, "episode_no": 2,
        "path": "/gy/大夏守墓人/S01E02.strm",
        "source_path": "/光鸭/dxsmr/S01E02.mkv"})
    ms_db.ms_upsert_playstate(
        ids["user"], ids["eps"][0], played=True, play_count=1,
        last_played_at="2026-12-11T10:00:00+00:00")
    picks = ms_db.ms_next_up(ids["user"], limit=12, grouped=True)
    assert len(picks) == 1
    assert int(picks[0]["episode_no"]) == 2
    assert picks[0]["series_name"] == "大夏守墓人"  # 完整行字段齐备
    # 任一版本已看则整集跳过
    ms_db.ms_upsert_playstate(
        ids["user"], dup_ep, played=True, play_count=1,
        last_played_at="2026-12-11T11:00:00+00:00")
    assert ms_db.ms_next_up(ids["user"], limit=12, grouped=True) == []


def test_search_hot_path_speed_smoke(ms_db):
    """规模冒烟：3000 条目下热搜索应远低于 LIKE 全表扫描量级。"""
    lib = ms_db.ms_create_library({"name": "电影", "path": "/m",
                                   "lib_type": "movies"})
    batch = [{
        "library_id": lib, "type": "movie", "name": f"规模电影{i}",
        "sort_name": f"规模电影{i}", "year": 2000 + (i % 25),
        "tmdb_id": 100000 + i, "path": f"/m/{i}.strm",
        "source_path": f"/115/{i}.mkv",
    } for i in range(3000)]
    ms_db.ms_upsert_items_batch(batch)
    ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "目标影片",
        "sort_name": "目标影片", "year": 2024, "tmdb_id": 999999,
        "path": "/m/target.strm", "source_path": "/115/target.mkv"})
    _grouped_names(ms_db, "目标")  # 预热索引
    started = time.perf_counter()
    for _ in range(20):
        names, _total = _grouped_names(ms_db, "目标")
    elapsed_ms = (time.perf_counter() - started) * 1000 / 20
    assert names[0] == "目标影片"
    assert elapsed_ms < 100, f"热搜索均值 {elapsed_ms:.1f}ms"


# -- 第四轮 F 热路径专项：分片/分层短路/结果缓存等价性 ----------------


def _reference_search(db, search, *, types=None, library_id=None,
                      parent_id=None, recursive=False, sort="SortName",
                      sort_order="Ascending"):
    """优化前全量扫描算法的参照实现（逐条验档 + 原排序口径）。"""
    term = str(search or "").strip().casefold()
    if not term:
        return []
    tokens = term.split() or [term]
    type_set = (
        {str(t).lower() for t in types
         if str(t).lower() in db._MS_ITEM_TYPES} if types else None)
    if type_set is not None and not type_set:
        type_set = set()
    descendant_ids = None
    if parent_id is not None and recursive:
        descendant_ids = {
            int(r["id"]) for r in db.query_all(
                "WITH RECURSIVE sub(id) AS ("
                "SELECT id FROM ms_items WHERE parent_id=? "
                "UNION ALL SELECT c.id FROM ms_items c "
                "JOIN sub ON c.parent_id=sub.id) SELECT id FROM sub",
                (int(parent_id),))}
    matches = []
    for entry in db._ms_search_index():
        item_type = entry[1]
        if type_set:
            if item_type not in type_set:
                continue
        elif type_set is None and item_type == "person":
            continue
        if library_id is not None and entry[2] != int(library_id):
            continue
        if parent_id is not None:
            if recursive:
                if entry[0] not in (descendant_ids or set()):
                    continue
            elif entry[3] != int(parent_id):
                continue
        tiers = []
        for token in tokens:
            tier = db._ms_search_token_tier(token, entry)
            if tier is None:
                tiers = None
                break
            tiers.append(tier)
        if tiers is not None:
            matches.append(((max(tiers), sum(tiers)), entry))
    type_rank = {"movie": 0, "series": 0, "season": 1,
                 "episode": 2, "person": 3}
    sort_key = str(sort or "SortName").strip().lower()
    descending = str(sort_order or "").strip().lower().startswith("desc")
    if sort_key in ("datecreated", "date_created", "added"):
        matches.sort(key=lambda m: (
            int(m[1][4] or 0), int(m[1][5] or 0), m[1][15], m[1][0]))
        matches.sort(key=lambda m: m[1][10], reverse=descending)
        matches.sort(key=lambda m: (
            m[0][0], m[0][1], type_rank.get(m[1][1], 4)))
        return matches
    if sort_key in ("productionyear", "premieredate", "year"):
        year_sign = -1 if descending else 1
    else:
        year_sign = -1
    matches.sort(key=lambda m: (
        m[0][0], m[0][1], type_rank.get(m[1][1], 4),
        year_sign * int(m[1][9] or 0),
        int(m[1][4] or 0), int(m[1][5] or 0), m[1][15], m[1][0]))
    return matches


def _seed_search_extra(db, ids):
    """等价性种子补充：sort 名异于片名、多音字溢出片名、英文剧集。"""
    lib, tv = ids["lib"], ids["tv"]
    ids["sortdiff"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "无间道",
        "sort_name": "Infernal Affairs 无间道", "year": 2002,
        "tmdb_id": 999020, "path": "/movies/wjd.strm",
        "source_path": "/115/wjd.mkv"})
    # 8 个多音字位（展开 256 > 上限 64）-> overflow 逐条验档路径
    ids["poly"] = db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "重庆长乐行觉都朝曾",
        "sort_name": "重庆长乐行觉都朝曾", "year": 2020,
        "tmdb_id": 999021, "path": "/movies/poly.strm",
        "source_path": "/115/poly.mkv"})
    series = db.ms_upsert_item({
        "library_id": tv, "type": "series", "name": "The Long Season",
        "sort_name": "Long Season, The", "year": 2023,
        "tmdb_id": 999022, "path": "/tv/longseason"})
    season = db.ms_upsert_item({
        "library_id": tv, "parent_id": series, "type": "season",
        "name": "Season 1", "path": "/tv/longseason/Season 1",
        "season_no": 1})
    ids["en_eps"] = [db.ms_upsert_item({
        "library_id": tv, "parent_id": season, "type": "episode",
        "name": f"Chapter {n}", "sort_name": f"Chapter {n}",
        "season_no": 1, "episode_no": n,
        "path": f"/tv/longseason/Season 1/e{n}.strm",
        "source_path": f"/115/longseason/e{n}.mkv",
    }) for n in (1, 2)]
    ids["zeng"] = db.ms_upsert_person(5002, "曾小贤")
    return ids


def _assert_search_equivalent(db, search, **kw):
    expected = _reference_search(db, search, **kw)
    actual = db._ms_search_matches_compute(search, **kw)
    assert [(t, e[0]) for t, e in actual] == [
        (t, e[0]) for t, e in expected], (search, kw)
    full_ids = [e[0] for _t, e in expected]
    for need in (0, 1, 3, 50):
        cache = getattr(db, "_ms_search_result_cache", None)
        if isinstance(cache, dict):
            cache.clear()
        ids, total = db._ms_search_top_ids(search, need=need, **kw)
        assert ids == full_ids[:need], (search, kw, need)
        assert total == len(full_ids), (search, kw, need)


def test_search_sharded_engine_matches_full_scan(ms_db):
    ids = _seed_search_extra(ms_db, _seed_search(ms_db))
    queries = [
        "大夏", "dxsmr", "复仇者", "守墓", "cqsl", "zqsl", "重庆",
        "复仇者 终局", "大", "the", "avengers", "刘", "刘德华", "ldh",
        "不存在", "重", "c", "z", "cq", "重 长", "a", "e", "1",
        "season", "Season 1", "infernal", "无间", "chapter",
        "long season", "曾", "zxq", "cxq", "大夏 dxsmr", "守墓 深入",
    ]
    for term in queries:
        _assert_search_equivalent(ms_db, term)
    for term in ("大夏", "刘德华", "the", "cqsl"):
        for types in (["movie"], ["series", "episode"], ["person"],
                      ["bogus"], ["movie", "person"]):
            _assert_search_equivalent(ms_db, term, types=types)
    for term in ("复仇者", "大夏"):
        _assert_search_equivalent(
            ms_db, term, sort="DateCreated", sort_order="Descending")
        _assert_search_equivalent(
            ms_db, term, sort="ProductionYear", sort_order="Ascending")
        _assert_search_equivalent(ms_db, term, library_id=ids["tv"])
        _assert_search_equivalent(ms_db, term, library_id=ids["lib"])
    _assert_search_equivalent(
        ms_db, "守墓", parent_id=ids["series"], recursive=True)
    _assert_search_equivalent(
        ms_db, "season", parent_id=ids["series"], recursive=False)
    _assert_search_equivalent(
        ms_db, "chapter", parent_id=ids["series"], recursive=True)


def test_search_early_exit_keeps_exact_total(ms_db):
    ids = _seed_search(ms_db)
    # 「大」前缀层命中剧集本体（need=1 已满足），单集经剧名
    # 子串命中只计数：总数与全量扫描一致且首条为剧集
    top_ids, total = ms_db._ms_search_top_ids("大", need=1)
    stats = ms_db._ms_search_last_stats
    assert stats["early_exit"] is True
    expected = _reference_search(ms_db, "大")
    assert total == len(expected) and total > 1
    assert top_ids == [ids["series"]]
    # need 大于前缀命中时不短路，逐条验档全量返回
    top_ids, total = ms_db._ms_search_top_ids("大", need=1000)
    assert ms_db._ms_search_last_stats["early_exit"] is False
    assert top_ids == [e[0] for _t, e in expected]


def test_search_shards_isolate_people(ms_db):
    ids = _seed_search(ms_db)
    shards = ms_db._ms_search_shards()
    assert "person" in shards["shards"]
    assert "movie" in shards["shards"]
    person_ids = {
        shards["entries"][g][0]
        for g in range(len(shards["entries"]))
        if shards["entries"][g][1] == "person"}
    top_ids, total = ms_db._ms_search_top_ids("刘", need=10)
    assert total == 0 and top_ids == []  # 默认搜索不扫人物分片
    top_ids, total = ms_db._ms_search_top_ids(
        "刘", types=["person"], need=10)
    assert top_ids == [ids["actor"]] and set(top_ids) <= person_ids
    stats = ms_db._ms_search_last_stats
    assert stats["cand_prefix"] + stats["cand_sub"] < stats["index"]


def test_search_result_cache_reuse_and_invalidation(ms_db):
    ids = _seed_search(ms_db)
    ms_db._ms_search_top_ids("大夏", need=10)  # 预热分片
    before = ms_db._ms_search_compute_count
    first, total = ms_db._ms_search_top_ids("大夏", need=10)
    second, total2 = ms_db._ms_search_top_ids("大夏", need=10)
    assert first == second and total == total2
    assert ms_db._ms_search_compute_count == before  # 二次命中缓存
    # 全量缓存可供任意 need 切片
    full, _total = ms_db._ms_search_top_ids("大夏")
    sliced, _total = ms_db._ms_search_top_ids("大夏", need=2)
    assert sliced == full[:2]
    assert ms_db._ms_search_compute_count == before + 1
    # 用户维度入键：换用户重新计算
    ms_db._ms_search_top_ids("大夏", need=10, user_id=ids["user"])
    assert ms_db._ms_search_compute_count == before + 2
    # 代际变化（改名）后缓存失效并重新计算
    assert ms_db.ms_update_item(ids["tokyo"], {"name": "大夏新片"})
    deadline = time.monotonic() + 5
    found = []
    while time.monotonic() < deadline:
        found, _total = ms_db._ms_search_top_ids("大夏新片", need=10)
        if found:
            break
        time.sleep(0.05)
    assert found == [ids["tokyo"]]
    assert ms_db._ms_search_compute_count > before + 2


def test_search_hot_path_scale_candidates(ms_db):
    """2 万级合成库：热搜索只触及候选集，计算路径远低于全扫。"""
    from app.db import now_iso

    lib = ms_db.ms_create_library({"name": "电影", "path": "/m",
                                   "lib_type": "movies"})
    chars = "山河江湖星辰风月雪夜龙凤剑琴棋书画诗酒茶花鸟鱼虫"
    batch = [{
        "library_id": lib, "type": "movie",
        "name": f"{chars[i % 24]}{chars[(i // 24) % 24]}"
                f"{chars[(i // 576) % 24]}传{i % 9}",
        "sort_name": f"{chars[i % 24]}{chars[(i // 24) % 24]}"
                     f"{chars[(i // 576) % 24]}传{i % 9}",
        "year": 1990 + (i % 36), "tmdb_id": 200000 + i,
        "path": f"/m/{i}.strm", "source_path": f"/115/{i}.mkv",
    } for i in range(12000)]
    ms_db.ms_upsert_items_batch(batch)
    target = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "大夏守墓人外传",
        "sort_name": "大夏守墓人外传", "year": 2026, "tmdb_id": 999030,
        "path": "/m/dxsmr.strm", "source_path": "/115/dxsmr.mkv"})
    now = now_iso()
    with ms_db.connection() as conn:
        conn.executemany(
            "INSERT INTO ms_items (library_id, parent_id, type, name, "
            "sort_name, tmdb_id, path, added_at, updated_at) VALUES "
            "(NULL, NULL, 'person', ?, ?, ?, ?, ?, ?)",
            [(f"演员{i}", f"演员{i}", 800000 + i,
              f"tmdb-person-{800000 + i}", now, now)
             for i in range(12000)])
    ms_db._ms_bump_generation("search")
    ms_db._ms_search_top_ids("大夏", need=1)  # 预热分片与结果缓存

    for term in ("大夏", "dxsmr", "守墓"):
        cache = ms_db._ms_search_result_cache
        samples = []
        for _ in range(10):
            cache.clear()  # 测计算路径而非结果缓存
            started = time.perf_counter()
            top_ids, total = ms_db._ms_search_top_ids(term, need=50)
            samples.append((time.perf_counter() - started) * 1000)
        assert top_ids[0] == target and total >= 1, term
        stats = ms_db._ms_search_last_stats
        assert stats["index"] > 20000
        assert stats["cand_prefix"] + stats["cand_sub"] < 500, stats
        median_ms = sorted(samples)[len(samples) // 2]
        assert median_ms < 50, f"{term} 热搜索中位 {median_ms:.1f}ms"
    # 人物分片独立计时：拼音搜索不触及影视条目
    started = time.perf_counter()
    top_ids, total = ms_db._ms_search_top_ids(
        "yy9999", types=["person"], need=10)
    assert (time.perf_counter() - started) * 1000 < 50
