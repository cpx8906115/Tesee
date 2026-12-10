"""媒体服务端 DB 层测试：ms_* CRUD、令牌、分页查询、续播/下一集。"""

from __future__ import annotations

from tests.test_mediaserver_helpers import ms_db, ms_settings  # noqa: F401


def _seed(db):
    lib = db.ms_create_library({"name": "电影", "path": "/movies",
                                "lib_type": "movies"})
    tv_lib = db.ms_create_library({"name": "剧集", "path": "/tv",
                                   "lib_type": "tvshows"})
    movie_ids = []
    for i in range(1, 6):
        movie_ids.append(db.ms_upsert_item({
            "library_id": lib, "type": "movie", "name": f"电影{i}",
            "year": 2020 + i, "path": f"/movies/m{i}.strm",
            "source_path": f"/CloudNAS/115open/m{i}.mkv",
            "runtime_ticks": 3600 * 10_000_000,
        }))
    series = db.ms_upsert_item({
        "library_id": tv_lib, "type": "series", "name": "测试剧",
        "path": "/tv/测试剧", "year": 2024, "tmdb_id": 10})
    season = db.ms_upsert_item({
        "library_id": tv_lib, "parent_id": series, "type": "season",
        "name": "Season 1", "path": "/tv/测试剧/Season 1", "season_no": 1})
    episodes = []
    for ep in (1, 2, 3):
        episodes.append(db.ms_upsert_item({
            "library_id": tv_lib, "parent_id": season, "type": "episode",
            "name": f"第{ep}集", "path": f"/tv/测试剧/Season 1/e{ep}.strm",
            "season_no": 1, "episode_no": ep,
            "runtime_ticks": 1440 * 10_000_000}))
    user = db.ms_create_user({"name": "davide", "password": "secret123",
                              "is_admin": 1})
    return lib, tv_lib, movie_ids, series, season, episodes, user


def test_library_crud(ms_db):
    lib = ms_db.ms_create_library({"name": "电影", "path": "/m",
                                   "lib_type": "movies"})
    assert ms_db.ms_get_library(lib)["name"] == "电影"
    assert ms_db.ms_update_library(lib, {"name": "影片"})
    assert ms_db.ms_get_library(lib)["name"] == "影片"
    assert ms_db.ms_find_library("影片", "/m")["id"] == lib
    assert ms_db.ms_delete_library(lib)
    assert ms_db.ms_get_library(lib) is None


def test_user_and_token(ms_db):
    user = ms_db.ms_create_user({"name": "alice", "password": "pw123456"})
    stored = ms_db.ms_get_user(user)
    assert stored["password_hash"] and "pw123456" not in stored["password_hash"]
    assert ms_db.ms_get_user_by_name("ALICE")["id"] == user
    token = ms_db.ms_create_token(user)
    assert ms_db.ms_user_by_token(token)["id"] == user
    assert ms_db.ms_user_by_token("bogus") is None
    assert ms_db.ms_touch_token(token)
    assert ms_db.ms_revoke_token(token)
    assert ms_db.ms_user_by_token(token) is None
    assert ms_db.ms_update_user(user, {"password": "newpass789"})
    from app.settings_center import verify_password

    assert verify_password("newpass789", ms_db.ms_get_user(user)["password_hash"])
    try:
        ms_db.ms_create_user({"name": "alice"})
        raise AssertionError("重复用户名应抛错")
    except ValueError:
        pass


def test_upsert_idempotent_and_batch(ms_db):
    lib = ms_db.ms_create_library({"name": "电影", "path": "/m"})
    first = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "甲",
        "path": "/m/a.strm"})
    again = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "甲改名",
        "path": "/m/a.strm"})
    assert first == again
    assert ms_db.ms_get_item(first)["name"] == "甲改名"
    ids = ms_db.ms_upsert_items_batch([
        {"library_id": lib, "type": "movie", "name": "乙", "path": "/m/b.strm"},
        {"library_id": lib, "type": "movie", "name": "丙", "path": "/m/c.strm"},
        {"library_id": lib, "type": "movie", "name": "乙", "path": "/m/b.strm"},
    ])
    assert ids[0] == ids[2] and ids[1] != ids[0]
    assert ms_db.ms_count_items(library_id=lib) == 3


def test_query_pagination_search_sort(ms_db):
    lib, _tv, movie_ids, *_rest = _seed(ms_db)
    items, total = ms_db.ms_query_items(library_id=lib, start=0, limit=2)
    assert total == 5 and len(items) == 2
    items2, _ = ms_db.ms_query_items(library_id=lib, start=2, limit=2)
    assert [i["id"] for i in items] != [i["id"] for i in items2]
    found, found_total = ms_db.ms_query_items(
        library_id=lib, recursive=True, search="电影3")
    assert found_total == 1 and found[0]["id"] == movie_ids[2]
    by_year, _ = ms_db.ms_query_items(
        library_id=lib, sort="ProductionYear", sort_order="Descending")
    assert by_year[0]["year"] == 2025
    by_date, _ = ms_db.ms_query_items(
        library_id=lib, sort="DateCreated", sort_order="Descending")
    assert by_date[0]["id"] == movie_ids[-1]


def test_query_parent_recursive_and_children(ms_db):
    _lib, _tv, _movies, series, season, episodes, _user = _seed(ms_db)
    children = ms_db.ms_children(season)
    assert [c["id"] for c in children] == episodes
    assert children[0]["series_name"] == "测试剧"
    assert children[0]["child_count"] == 0
    series_row, _ = ms_db.ms_query_items(ids=[series])
    assert series_row[0]["child_count"] == 1
    assert series_row[0]["recursive_item_count"] == 3
    descendants, total = ms_db.ms_query_items(
        parent_id=series, recursive=True, types=["episode"])
    assert total == 3


def test_playstate_filters_resume_nextup(ms_db):
    _lib, _tv, movie_ids, _series, _season, episodes, user = _seed(ms_db)
    ms_db.ms_upsert_playstate(user, movie_ids[0], played=True, play_count=1)
    ms_db.ms_upsert_playstate(user, movie_ids[1], favorite=True)
    ms_db.ms_upsert_playstate(
        user, movie_ids[2], position_ticks=1000, last_played_at="2026-12-10T00:00:00+00:00")
    ms_db.ms_upsert_playstate(
        user, episodes[0], played=True, play_count=1,
        last_played_at="2026-12-10T01:00:00+00:00")

    played_items, total = ms_db.ms_query_items(
        recursive=True, user_id=user, played=True)
    assert total == 2
    fav_items, fav_total = ms_db.ms_query_items(
        recursive=True, user_id=user, favorite=True)
    assert fav_total == 1 and fav_items[0]["id"] == movie_ids[1]
    resumable, res_total = ms_db.ms_query_items(
        recursive=True, user_id=user, resumable=True)
    assert res_total == 1 and resumable[0]["id"] == movie_ids[2]

    resume = ms_db.ms_resume(user)
    assert [r["id"] for r in resume] == [movie_ids[2]]
    next_up = ms_db.ms_next_up(user)
    assert [r["id"] for r in next_up] == [episodes[1]]

    state = ms_db.ms_get_playstate(user, movie_ids[0])
    assert state["played"] == 1 and state["play_count"] == 1
    partial = ms_db.ms_upsert_playstate(user, movie_ids[0], favorite=True)
    assert partial["played"] == 1 and partial["favorite"] == 1


def test_delete_not_seen_cascades(ms_db):
    lib, _tv, movie_ids, *_rest, user = _seed(ms_db)
    ms_db.ms_upsert_playstate(user, movie_ids[4], played=True)
    ms_db.ms_replace_subtitles(movie_ids[4], [
        {"path": "/movies/m5.zh.srt", "language": "chi", "codec": "srt"}])
    seen = [f"/movies/m{i}.strm" for i in range(1, 5)]
    deleted = ms_db.ms_delete_items_not_seen(lib, seen)
    assert deleted == 1
    assert ms_db.ms_get_item(movie_ids[4]) is None
    assert ms_db.ms_get_playstate(user, movie_ids[4]) is None
    assert ms_db.ms_list_subtitles(movie_ids[4]) == []


def test_subtitles_replace(ms_db):
    lib = ms_db.ms_create_library({"name": "电影", "path": "/m"})
    item = ms_db.ms_upsert_item({
        "library_id": lib, "type": "movie", "name": "甲", "path": "/m/a.mp4"})
    ms_db.ms_replace_subtitles(item, [
        {"path": "/m/a.zh.srt", "language": "chi", "codec": "srt"},
        {"path": "/m/a.zh.srt", "language": "chi", "codec": "srt"},
        {"path": "/m/a.en.ass", "language": "eng", "codec": "ass"},
    ])
    subs = ms_db.ms_list_subtitles(item)
    assert len(subs) == 2
    assert [s["index_no"] for s in subs] == [0, 1]
