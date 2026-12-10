"""Emby 数据迁移导入器测试：迷你 library.db 夹具（真实列名）。

夹具含 TypedBaseItems（data JSON / ProviderIds 串）、ItemValues、
UserDatas、Chapters（IntroStart#SA）、MediaStreams 外挂字幕、
CollectionFolder 与 metadata 海报；验证 dry-run 报告、正式导入、
重复导入幂等、原库未被改动、用户名映射与回退。
"""

from __future__ import annotations

import hashlib
import json
import sqlite3
import uuid
from pathlib import Path

import pytest

from app.mediaserver.emby_import import import_emby_library, inspect_emby_library
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)

MOVIE_GUID = "11111111222233334444555555555555"
SERIES_GUID = "aaaaaaaa111122223333444444444444"
SEASON_GUID = "bbbbbbbb111122223333444444444444"
EP1_GUID = "cccccccc111122223333444444444444"
EP2_GUID = "dddddddd111122223333444444444444"
LIB_MOVIE_GUID = "eeeeeeee111122223333444444444444"
LIB_TV_GUID = "ffffffff111122223333444444444444"
USER_GUID = "99999999111122223333444444444444"


def _dashed(nodash: str) -> str:
    return str(uuid.UUID(hex=nodash))


MOVIE2_GUID = "22222222333344445555666666666666"
EP1B_GUID = "33333333444455556666777777777777"


def build_emby_fixture(tmp_path: Path, with_auth: bool = True,
                       same_tmdb_variants: bool = False):
    """构造迷你 Emby config 目录：data/library.db + metadata/。"""
    config = tmp_path / "emby-config"
    data_dir = config / "data"
    data_dir.mkdir(parents=True)
    db_path = data_dir / "library.db"
    conn = sqlite3.connect(str(db_path))
    conn.executescript(
        """
        CREATE TABLE TypedBaseItems (
            guid TEXT, type TEXT, data TEXT, Name TEXT, Path TEXT,
            ParentId TEXT, TopParentId TEXT, IndexNumber INTEGER,
            ParentIndexNumber INTEGER, ProductionYear INTEGER,
            PremiereDate TEXT, RunTimeTicks INTEGER,
            CommunityRating REAL, OfficialRating TEXT,
            ProviderIds TEXT, Images TEXT, SeriesName TEXT, ShowId TEXT,
            DateCreated TEXT, IsVirtualItem INTEGER
        );
        CREATE TABLE ItemValues (ItemId TEXT, Type TEXT, Value TEXT,
                                 CleanValue TEXT);
        CREATE TABLE UserDatas (
            UserId TEXT, ItemId TEXT, PlayCount INTEGER,
            PlaybackPositionTicks INTEGER, IsFavorite INTEGER,
            LastPlayedDate TEXT, Played INTEGER
        );
        CREATE TABLE Chapters (
            ItemId TEXT, StartPositionTicks INTEGER, Name TEXT,
            MarkerType TEXT
        );
        CREATE TABLE MediaStreams (
            ItemId TEXT, StreamIndex INTEGER, StreamType TEXT,
            Codec TEXT, Language TEXT, Path TEXT, IsExternal INTEGER,
            Title TEXT
        );
        """
    )
    movie_data = {
        "Name": "导入电影", "Overview": "从 Emby 导入的电影。",
        "Genres": ["剧情", "悬疑"], "ProductionYear": 2022,
        "ProviderIds": {"Tmdb": "1", "Imdb": "tt0000001"},
        "RunTimeTicks": 5400 * 10_000_000,
    }
    series_data = {
        "Name": "导入剧集", "Overview": "从 Emby 导入的剧集。",
        "Genres": ["动画"], "ProductionYear": 2023,
    }
    lib_movie_data = {
        "Name": "电影", "CollectionType": "movies",
        "LibraryOptions": {"PathInfos": [{"Path": "/media/movies"}]},
    }
    lib_tv_data = {"Name": "剧集"}  # 无 CollectionType，走推断
    rows = [
        (_dashed(LIB_MOVIE_GUID),
         "MediaBrowser.Controller.Entities.CollectionFolder",
         json.dumps(lib_movie_data), "电影", "/media/movies",
         None, None, None, None, None, None, None, None, None,
         None, None, None, None, "2024-01-01", 0),
        (_dashed(LIB_TV_GUID),
         "MediaBrowser.Controller.Entities.CollectionFolder",
         json.dumps(lib_tv_data), "剧集", "/media/tv",
         None, None, None, None, None, None, None, None, None,
         None, None, None, None, "2024-01-01", 0),
        (_dashed(MOVIE_GUID),
         "MediaBrowser.Controller.Entities.Movies.Movie",
         json.dumps(movie_data), "导入电影",
         "/media/movies/导入电影 (2022)/导入电影.strm",
         _dashed(LIB_MOVIE_GUID), _dashed(LIB_MOVIE_GUID),
         None, None, 2022, "2022-05-01T00:00:00Z", 5400 * 10_000_000,
         8.5, "PG-13", "Tmdb=1|Imdb=tt0000001", None, None, None,
         "2024-02-01", 0),
        (_dashed(SERIES_GUID),
         "MediaBrowser.Controller.Entities.TV.Series",
         json.dumps(series_data), "导入剧集", "/media/tv/导入剧集",
         _dashed(LIB_TV_GUID), _dashed(LIB_TV_GUID),
         None, None, 2023, "2023-03-01T00:00:00Z", None,
         9.1, "TV-14", "Tmdb=10", None, None, None, "2024-02-02", 0),
        (_dashed(SEASON_GUID),
         "MediaBrowser.Controller.Entities.TV.Season",
         json.dumps({"Name": "Season 1"}), "Season 1",
         "/media/tv/导入剧集/Season 1",
         _dashed(SERIES_GUID), _dashed(LIB_TV_GUID),
         1, None, 2023, None, None, None, None, None, None,
         "导入剧集", _dashed(SERIES_GUID), "2024-02-02", 0),
        (_dashed(EP1_GUID),
         "MediaBrowser.Controller.Entities.TV.Episode",
         json.dumps({"Name": "导入第一集", "Overview": "第一集简介。"}),
         "导入第一集", "/media/tv/导入剧集/Season 1/S01E01.strm",
         _dashed(SEASON_GUID), _dashed(LIB_TV_GUID),
         1, 1, 2023, None, 1440 * 10_000_000, None, None,
         None, None, "导入剧集", _dashed(SERIES_GUID), "2024-02-03", 0),
        (_dashed(EP2_GUID),
         "MediaBrowser.Controller.Entities.TV.Episode",
         json.dumps({"Name": "导入第二集"}), "导入第二集",
         "/media/tv/导入剧集/Season 1/S01E02.strm",
         _dashed(SEASON_GUID), _dashed(LIB_TV_GUID),
         2, 1, 2023, None, 1440 * 10_000_000, None, None,
         None, None, "导入剧集", _dashed(SERIES_GUID), "2024-02-03", 0),
    ]
    if same_tmdb_variants:
        # 同 TMDB 不同 path 的多版本：电影 4K 版 + 同集 4K 版
        rows.append((
            _dashed(MOVIE2_GUID),
            "MediaBrowser.Controller.Entities.Movies.Movie",
            json.dumps(movie_data), "导入电影",
            "/media/movies/导入电影 (2022) 4K/导入电影.strm",
            _dashed(LIB_MOVIE_GUID), _dashed(LIB_MOVIE_GUID),
            None, None, 2022, "2022-05-01T00:00:00Z", 5400 * 10_000_000,
            8.5, "PG-13", "Tmdb=1|Imdb=tt0000001", None, None, None,
            "2024-02-01", 0))
        rows.append((
            _dashed(EP1B_GUID),
            "MediaBrowser.Controller.Entities.TV.Episode",
            json.dumps({"Name": "导入第一集"}),
            "导入第一集", "/media/tv/导入剧集/Season 1/S01E01.4K.strm",
            _dashed(SEASON_GUID), _dashed(LIB_TV_GUID),
            1, 1, 2023, None, 1440 * 10_000_000, None, None,
            "Tmdb=10", None, "导入剧集", _dashed(SERIES_GUID),
            "2024-02-03", 0))
    conn.executemany(
        "INSERT INTO TypedBaseItems VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        rows)
    conn.execute(
        "INSERT INTO ItemValues VALUES (?, ?, ?, ?)",
        (_dashed(SERIES_GUID), "Genre", "动画", "动画"))
    conn.executemany(
        "INSERT INTO UserDatas VALUES (?,?,?,?,?,?,?)",
        [
            (_dashed(USER_GUID), _dashed(MOVIE_GUID), 2, 0, 1,
             "2026-12-01T10:00:00Z", 1),
            (_dashed(USER_GUID), _dashed(EP1_GUID), 0, 300 * 10_000_000, 0,
             "2026-12-02T10:00:00Z", 0),
        ])
    conn.executemany(
        "INSERT INTO Chapters VALUES (?,?,?,?)",
        [
            (_dashed(EP1_GUID), 5 * 10_000_000, "IntroStart#SA", "Chapter"),
            (_dashed(EP1_GUID), 65 * 10_000_000, "IntroEnd#SA", "Chapter"),
            (_dashed(EP1_GUID), 1400 * 10_000_000, "CreditsStart#SA", "Chapter"),
        ])
    conn.execute(
        "INSERT INTO MediaStreams VALUES (?,?,?,?,?,?,?,?)",
        (_dashed(MOVIE_GUID), 2, "Subtitle", "srt", "chi",
         "/media/movies/导入电影 (2022)/导入电影.zh.srt", 1, "中文"))
    conn.commit()
    conn.close()

    metadata = config / "metadata" / "library"
    poster_dir = metadata / MOVIE_GUID[:2] / MOVIE_GUID
    poster_dir.mkdir(parents=True)
    (poster_dir / "poster.jpg").write_bytes(b"\xff\xd8emby-poster")
    (poster_dir / "backdrop.jpg").write_bytes(b"\xff\xd8emby-backdrop")
    series_dir = metadata / SERIES_GUID[:2] / _dashed(SERIES_GUID)
    series_dir.mkdir(parents=True)
    (series_dir / "poster.jpg").write_bytes(b"\xff\xd8series-poster")

    if with_auth:
        auth_conn = sqlite3.connect(str(data_dir / "authentication.db"))
        auth_conn.execute("CREATE TABLE Users (Id TEXT, Name TEXT)")
        auth_conn.execute(
            "INSERT INTO Users VALUES (?, ?)", (_dashed(USER_GUID), "davide"))
        auth_conn.commit()
        auth_conn.close()
    return config, db_path


def _hash(path: Path) -> str:
    return hashlib.sha256(path.read_bytes()).hexdigest()


def test_dry_run_report(tmp_path):
    _config, db_path = build_emby_fixture(tmp_path)
    report = inspect_emby_library(str(db_path))
    assert report["dry_run"] is True
    totals = report["totals"]
    assert totals["movies"] == 1
    assert totals["series"] == 1
    assert totals["seasons"] == 1
    assert totals["episodes"] == 2
    assert totals["playstates"] == 2
    assert totals["images_found"] == 2  # 电影 + 剧集
    assert totals["images_missing"] == 2  # 两集
    assert report["intro_markers"] == 3
    assert report["subtitle_streams"] == 1
    libs = {lib["name"]: lib for lib in report["libraries"]}
    assert libs["电影"]["mapped_type"] == "movies"
    assert libs["剧集"]["mapped_type"] == "tvshows"  # 推断
    assert any("CollectionType" in w for w in report["warnings"])


def test_import_and_idempotent(ms_runtime, tmp_path):
    config, db_path = build_emby_fixture(tmp_path)
    before_hash = _hash(db_path)
    before_mtime = db_path.stat().st_mtime_ns

    report = ms_runtime.import_emby(str(db_path))
    assert report["dry_run"] is False
    assert report["imported"]["items"] == 5
    assert report["imported"]["playstates"] == 2
    assert report["imported"]["users_created"] == ["davide"]
    assert any("设置密码" in w for w in report["warnings"])

    db = ms_runtime.db
    movies, _ = db.ms_query_items(recursive=True, types=["movie"])
    movie = movies[0]
    assert movie["name"] == "导入电影"
    assert movie["tmdb_id"] == 1
    assert movie["overview"] == "从 Emby 导入的电影。"
    assert movie["community_rating"] == 8.5
    assert movie["official_rating"] == "PG-13"
    from app.mediaserver.dto import parse_genres

    assert parse_genres(movie) == ["剧情", "悬疑"]
    assert movie["runtime_ticks"] == 5400 * 10_000_000
    poster = Path(ms_runtime.data_dir) / movie["poster_path"]
    assert poster.is_file() and poster.read_bytes() == b"\xff\xd8emby-poster"
    assert movie["backdrop_path"]

    series, _ = db.ms_query_items(recursive=True, types=["series"])
    assert series[0]["name"] == "导入剧集"
    assert parse_genres(series[0]) == ["动画"]
    seasons = db.ms_children(int(series[0]["id"]))
    episodes = db.ms_children(int(seasons[0]["id"]))
    assert [e["episode_no"] for e in episodes] == [1, 2]
    ep1 = episodes[0]
    assert ep1["intro_start_ticks"] == 5 * 10_000_000
    assert ep1["intro_end_ticks"] == 65 * 10_000_000
    assert ep1["credits_start_ticks"] == 1400 * 10_000_000

    user = db.ms_get_user_by_name("davide")
    assert user is not None and user["password_hash"] == ""
    state = db.ms_get_playstate(int(user["id"]), int(movie["id"]))
    assert state["played"] == 1 and state["play_count"] == 2
    assert state["favorite"] == 1
    ep_state = db.ms_get_playstate(int(user["id"]), int(ep1["id"]))
    assert ep_state["position_ticks"] == 300 * 10_000_000

    subs = db.ms_list_subtitles(int(movie["id"]))
    assert len(subs) == 1 and subs[0]["language"] == "chi"

    # 原库未改动
    assert _hash(db_path) == before_hash
    assert db_path.stat().st_mtime_ns == before_mtime

    # 重复导入幂等：条目数不变
    counts_before = db.ms_count_items()
    report2 = ms_runtime.import_emby(str(db_path))
    assert report2["imported"]["items"] == 5
    assert db.ms_count_items() == counts_before
    assert len(db.ms_list_users()) == 1


def test_import_same_tmdb_different_path_keeps_both(ms_runtime, tmp_path):
    """同 TMDB 不同 path 的多版本条目不得被去重合并。"""
    _config, db_path = build_emby_fixture(
        tmp_path, same_tmdb_variants=True)
    report = ms_runtime.import_emby(str(db_path))
    assert report["imported"]["items"] == 7

    db = ms_runtime.db
    movies, movie_total = db.ms_query_items(recursive=True, types=["movie"])
    assert movie_total == 2
    assert {m["path"] for m in movies} == {
        "/media/movies/导入电影 (2022)/导入电影.strm",
        "/media/movies/导入电影 (2022) 4K/导入电影.strm",
    }
    assert all(m["tmdb_id"] == 1 for m in movies)
    assert len({int(m["id"]) for m in movies}) == 2

    episodes, ep_total = db.ms_query_items(
        recursive=True, types=["episode"])
    assert ep_total == 3
    ep1_versions = [e for e in episodes if e["episode_no"] == 1]
    assert len(ep1_versions) == 2
    assert len({e["path"] for e in ep1_versions}) == 2

    # 重复导入幂等：仍为 2 部电影、3 集，不产生重复条目
    counts_before = db.ms_count_items()
    report2 = ms_runtime.import_emby(str(db_path))
    assert report2["imported"]["items"] == 7
    assert db.ms_count_items() == counts_before
    _movies, movie_total2 = db.ms_query_items(recursive=True, types=["movie"])
    assert movie_total2 == 2


def test_import_without_auth_fallback_user(ms_runtime, tmp_path):
    _config, db_path = build_emby_fixture(tmp_path, with_auth=False)
    report = ms_runtime.import_emby(str(db_path))
    assert report["imported"]["users_created"] == ["emby-import"]
    assert any("authentication.db" in w for w in report["warnings"])
    user = ms_runtime.db.ms_get_user_by_name("emby-import")
    assert user is not None


def test_import_target_user(ms_runtime, tmp_path):
    _config, db_path = build_emby_fixture(tmp_path)
    report = ms_runtime.import_emby(str(db_path), target_user="家人")
    assert report["imported"]["users_created"] == ["家人"]


def test_import_missing_db_raises(tmp_path, ms_db, ms_settings):
    with pytest.raises(Exception):
        import_emby_library(
            ms_db, ms_settings, tmp_path / "data",
            str(tmp_path / "nope.db"), dry_run=True)


def test_dry_run_writes_nothing(ms_runtime, tmp_path):
    _config, db_path = build_emby_fixture(tmp_path)
    report = ms_runtime.import_emby(str(db_path), dry_run=True)
    assert report["dry_run"] is True
    assert ms_runtime.db.ms_count_items() == 0
    assert ms_runtime.db.ms_list_libraries() == []


# ---------------------------------------------------------------------------
# Emby 4.8 真实布局（MediaItems）
# ---------------------------------------------------------------------------

def build_emby48_fixture(tmp_path: Path, with_auth: bool = True):
    """构造迷你 Emby 4.8 config：MediaItems 布局 + 真实 STRM 文件。"""
    from datetime import datetime, timezone

    config = tmp_path / "emby48-config"
    data_dir = config / "data"
    data_dir.mkdir(parents=True)
    media = tmp_path / "media"
    movie_dir = media / "115open" / "电影" / "导入电影 (2022)"
    movie_dir.mkdir(parents=True)
    (movie_dir / "导入电影.strm").write_text(
        "/CloudNAS/115open/电影/导入电影.mkv", encoding="utf-8")
    movie2_dir = media / "光鸭云盘" / "电影"
    movie2_dir.mkdir(parents=True)
    (movie2_dir / "第二部电影.strm").write_text(
        "/CloudNAS/光鸭云盘/电影/第二部电影.mkv", encoding="utf-8")
    season_dir = media / "光鸭云盘" / "国产剧" / "导入剧集" / "Season 1"
    season_dir.mkdir(parents=True)
    (season_dir / "S01E01.strm").write_text(
        "/CloudNAS/光鸭云盘/国产剧/导入剧集/S01E01.mkv", encoding="utf-8")
    (season_dir / "S01E02.strm").write_text(
        "/CloudNAS/光鸭云盘/国产剧/导入剧集/S01E02.mkv", encoding="utf-8")

    db_path = data_dir / "library.db"
    conn = sqlite3.connect(str(db_path))
    # 真实 4.8 形态：guid 为 16 字节 BLOB、UserDataKeyId 为整数、
    # ItemLinks2 列 (ItemId, Type, LinkedId, LinkOrder)
    conn.executescript(
        """
        CREATE TABLE MediaItems (
            Id INTEGER, guid BLOB, type INTEGER, ParentId INTEGER,
            Path TEXT, Name TEXT, SortName TEXT, Overview TEXT,
            ProductionYear INTEGER, PremiereDate TEXT,
            RunTimeTicks INTEGER, IndexNumber INTEGER,
            ParentIndexNumber INTEGER, SeriesId INTEGER, SeriesName TEXT,
            ProviderIds TEXT, Images TEXT, CommunityRating REAL,
            OfficialRating TEXT, DateCreated TEXT, UserDataKeyId INTEGER,
            IsMovie INTEGER, IsSeries INTEGER
        );
        CREATE TABLE AncestorIds2 (
            ItemId INTEGER, AncestorId INTEGER, Distance INTEGER);
        CREATE TABLE UserDatas (
            UserDataKeyId INTEGER, userId INTEGER, played INTEGER,
            playCount INTEGER, isFavorite INTEGER,
            playbackPositionTicks INTEGER, LastPlayedDateInt INTEGER);
        CREATE TABLE Chapters3 (
            ItemId INTEGER, ChapterIndex INTEGER,
            StartPositionTicks INTEGER, Name TEXT, MarkerType INTEGER);
        CREATE TABLE ItemLinks2 (
            ItemId INTEGER, Type INTEGER, LinkedId INTEGER,
            LinkOrder INTEGER);
        CREATE TABLE MediaStreams2 (
            ItemId INTEGER, StreamIndex INTEGER, StreamType,
            Codec TEXT, Language TEXT, Path TEXT, IsExternal INTEGER,
            Title TEXT);
        """
    )
    m = str(media)
    movie_images = (
        "https://image.tmdb.org/t/p/original/movie1.jpg"
        "*639300661699521594*Primary*0*0*null|"
        "https://image.tmdb.org/t/p/original/movie1-bg.jpg"
        "*123456*Backdrop*0*0*null")
    # guid 16 字节 BLOB：电影用 .NET 小端（bytes_le），剧集用大端
    # （bytes）验证图片定位的双字节序候选；剧集 Images 置空，
    # 海报靠 metadata 目录按 guid 定位
    series_images = None
    items = [
        # Id, guid, type, ParentId, Path, Name, SortName, Overview, Year,
        # Premiere, Runtime, Index, ParentIndex, SeriesId, SeriesName,
        # ProviderIds, Images, Rating, Official, Created, UserDataKey,
        # IsMovie, IsSeries
        (1, None, 1, None, None, "root", None, None, None, None, None,
         None, None, None, None, None, None, None, None, None, None, 0, 0),
        (2, None, 2, 1, None, "Media Folders", None, None, None, None,
         None, None, None, None, None, None, None, None, None, None,
         None, 0, 0),
        (10, uuid.UUID(hex=LIB_MOVIE_GUID).bytes_le, 4, 2, None, "电影",
         None, None, None, None, None, None, None, None, None, None,
         None, None, None, None, None, 0, 0),
        (11, uuid.UUID(hex=LIB_TV_GUID).bytes_le, 4, 2, None, "国产剧",
         None, None, None, None, None, None, None, None, None, None,
         None, None, None, None, None, 0, 0),
        (20, None, 3, 1, f"{m}/115open/电影", "电影", None, None, None,
         None, None, None, None, None, None, None, None, None, None,
         None, None, 0, 0),
        (21, None, 3, 1, f"{m}/光鸭云盘/电影", "电影", None, None, None,
         None, None, None, None, None, None, None, None, None, None,
         None, None, 0, 0),
        (22, None, 3, 1, f"{m}/光鸭云盘/国产剧", "国产剧", None, None,
         None, None, None, None, None, None, None, None, None, None,
         None, None, None, 0, 0),
        (23, None, 3, 20, f"{m}/115open/电影/导入电影 (2022)",
         "导入电影 (2022)", None, None, None, None, None, None, None,
         None, None, None, None, None, None, None, None, 0, 0),
        (24, None, 3, 22, f"{m}/光鸭云盘/国产剧/导入剧集", "导入剧集",
         None, None, None, None, None, None, None, None, None, None,
         None, None, None, None, None, 0, 0),
        (30, None, 21, None, None, "剧情", None, None, None, None, None,
         None, None, None, None, None, None, None, None, None, None, 0, 0),
        (31, None, 21, None, None, "动画", None, None, None, None, None,
         None, None, None, None, None, None, None, None, None, None, 0, 0),
        (100, uuid.UUID(hex=MOVIE_GUID).bytes_le, 5, 23,
         f"{m}/115open/电影/导入电影 (2022)/导入电影.strm", "导入电影",
         "导入电影", "从 Emby 4.8 导入的电影。", 2022,
         "2022-05-01T00:00:00Z", 5400 * 10_000_000, None, None, None,
         None, "Tmdb=1|Imdb=tt0000001", movie_images, 8.5, "PG-13",
         "2024-02-01", 13076, 1, 0),
        (101, None, 5, 21, f"{m}/光鸭云盘/电影/第二部电影.strm",
         "第二部电影", "第二部电影", "", 2021, None, 3600 * 10_000_000,
         None, None, None, None, "Tvdb=555", None, None, None,
         "2024-02-01", 13077, 1, 0),
        (200, uuid.UUID(hex=SERIES_GUID).bytes, 6, 24,
         f"{m}/光鸭云盘/国产剧/导入剧集",
         "导入剧集", "导入剧集", "从 Emby 4.8 导入的剧集。", 2023,
         "2023-03-01T00:00:00Z", None, None, None, None, None, "Tmdb=10",
         series_images, 9.1, "TV-14", "2024-02-02", None, 0, 1),
        (201, uuid.UUID(hex=SEASON_GUID).bytes_le, 7, 200,
         f"{m}/光鸭云盘/国产剧/导入剧集/Season 1", "第 1 季", None,
         None, 2023, None, None, 1, None, 200, "导入剧集", None, None,
         None, None, "2024-02-02", None, 0, 0),
        (202, uuid.UUID(hex=EP1_GUID).bytes_le, 8, 201,
         f"{m}/光鸭云盘/国产剧/导入剧集/Season 1/S01E01.strm",
         "导入第一集", None, "第一集简介。", 2023, None,
         1440 * 10_000_000, 1, 1, 200, "导入剧集", None, None, None,
         None, "2024-02-03", 14094, 0, 0),
        (203, uuid.UUID(hex=EP2_GUID).bytes_le, 8, 201,
         f"{m}/光鸭云盘/国产剧/导入剧集/Season 1/S01E02.strm",
         "导入第二集", None, None, 2023, None, 1440 * 10_000_000,
         2, 1, 200, "导入剧集", None, None, None, None, "2024-02-03",
         None, 0, 0),
    ]
    conn.executemany(
        "INSERT INTO MediaItems VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        items)
    # 真实祖先链不含 type4 库：只到 type3 库根目录与 root(1)，
    # 含自身 distance=0；库归属靠下方 ItemLinks2 库链接
    conn.executemany(
        "INSERT INTO AncestorIds2 VALUES (?,?,?)",
        [
            (20, 20, 0), (20, 1, 1), (21, 21, 0), (21, 1, 1),
            (22, 22, 0), (22, 1, 1),
            (23, 23, 0), (23, 20, 1), (23, 1, 2),
            (24, 24, 0), (24, 22, 1), (24, 1, 2),
            (100, 100, 0), (100, 23, 1), (100, 20, 2), (100, 1, 3),
            (101, 101, 0), (101, 21, 1), (101, 1, 2),
            (200, 200, 0), (200, 24, 1), (200, 22, 2), (200, 1, 3),
            (201, 201, 0), (201, 200, 1), (201, 24, 2), (201, 22, 3),
            (201, 1, 4),
            (202, 202, 0), (202, 201, 1), (202, 200, 2), (202, 24, 3),
            (202, 22, 4), (202, 1, 5),
            (203, 203, 0), (203, 201, 1), (203, 200, 2), (203, 24, 3),
            (203, 22, 4), (203, 1, 5),
        ])
    epoch1 = int(datetime(2026, 12, 1, 10, 0, tzinfo=timezone.utc).timestamp())
    epoch2 = int(datetime(2026, 12, 2, 10, 0, tzinfo=timezone.utc).timestamp())
    conn.executemany(
        "INSERT INTO UserDatas VALUES (?,?,?,?,?,?,?)",
        [
            (13076, 1, 1, 2, 1, 0, epoch1),
            (14094, 1, 0, 0, 0, 300 * 10_000_000, epoch2),
            (99999, 1, 1, 1, 0, 0, epoch1),
        ])
    conn.executemany(
        "INSERT INTO Chapters3 VALUES (?,?,?,?,?)",
        [
            (202, 0, 0, "Chapter 1", 0),
            (202, 1, 5 * 10_000_000, "Intro", 1),
            (202, 2, 65 * 10_000_000, "", 2),
            (202, 3, 1400 * 10_000_000, "Credits", 3),
        ])
    conn.executemany(
        "INSERT INTO ItemLinks2 VALUES (?,?,?,?)",
        [
            # 库链接：type4 库 -> type3 根目录（Type=8）
            (10, 8, 20, 0), (10, 8, 21, 1), (11, 8, 22, 0),
            # 流派链接（第三条方向相反）
            (100, 0, 30, 0), (200, 0, 31, 0), (30, 0, 101, 0),
        ])
    conn.executemany(
        "INSERT INTO MediaStreams2 VALUES (?,?,?,?,?,?,?,?)",
        [
            (100, 0, 0, "h264", "", f"{m}/115open/电影/导入电影 (2022)/导入电影.strm", 0, ""),
            (100, 2, 2, "srt", "chi",
             f"{m}/115open/电影/导入电影 (2022)/导入电影.zh.srt", 1, "中文"),
            (101, 2, "Subtitle", "ass", "jpn",
             f"{m}/光鸭云盘/电影/第二部电影.ja.ass", 1, ""),
        ])
    conn.commit()
    conn.close()

    poster_dir = config / "metadata" / "library" / SERIES_GUID[:2] / SERIES_GUID
    poster_dir.mkdir(parents=True)
    (poster_dir / "poster.jpg").write_bytes(b"\xff\xd8series48-poster")

    if with_auth:
        auth_conn = sqlite3.connect(str(data_dir / "authentication.db"))
        auth_conn.execute("CREATE TABLE Users (Id INTEGER, Name TEXT)")
        auth_conn.execute("INSERT INTO Users VALUES (1, 'davide')")
        auth_conn.commit()
        auth_conn.close()
    return config, db_path


def test_48_dry_run_report(tmp_path):
    _config, db_path = build_emby48_fixture(tmp_path)
    report = inspect_emby_library(str(db_path))
    assert report["dry_run"] is True
    assert report["schema"]["layout"] == "mediaitems48"
    totals = report["totals"]
    assert totals["movies"] == 2
    assert totals["series"] == 1
    assert totals["seasons"] == 1
    assert totals["episodes"] == 2
    assert totals["playstates"] == 2
    assert totals["images_found"] == 2  # 电影 URL + 剧集 metadata 按 blob guid 定位
    assert totals["images_missing"] == 3  # 第二部电影 + 两集
    assert report["intro_markers"] == 3
    assert report["subtitle_streams"] == 2
    libs = {lib["name"]: lib for lib in report["libraries"]}
    assert libs["电影"]["mapped_type"] == "movies"
    # 库根路径来自 ItemLinks2 库链接的 type3 目录，非占位路径
    assert libs["电影"]["paths"] == [
        str(tmp_path / "media" / "115open" / "电影"),
        str(tmp_path / "media" / "光鸭云盘" / "电影"),
    ]
    assert libs["电影"]["path"] == libs["电影"]["paths"][0]
    assert libs["国产剧"]["paths"] == [
        str(tmp_path / "media" / "光鸭云盘" / "国产剧")]
    assert all("emby-import://" not in p
               for lib in libs.values() for p in lib["paths"])
    assert libs["电影"]["items"] == 2
    assert libs["国产剧"]["mapped_type"] == "tvshows"
    assert libs["国产剧"]["items"] == 4
    assert any("根路径" in w for w in report["warnings"])
    assert any("类型推断" in w for w in report["warnings"])
    reasons = {u["reason"] for u in report["unmapped"]}
    assert "playstate_no_item" in reasons


def test_48_import_and_idempotent(ms_runtime, tmp_path):
    from tests.test_mediaserver_helpers import FAKE_BACKDROP, FAKE_POSTER

    _config, db_path = build_emby48_fixture(tmp_path)
    before_hash = _hash(db_path)
    before_mtime = db_path.stat().st_mtime_ns

    report = ms_runtime.import_emby(str(db_path))
    assert report["imported"]["items"] == 6
    assert report["imported"]["playstates"] == 2
    assert report["imported"]["users_created"] == ["davide"]

    db = ms_runtime.db
    movies, _ = db.ms_query_items(recursive=True, types=["movie"])
    by_name = {m["name"]: m for m in movies}
    movie = by_name["导入电影"]
    assert movie["tmdb_id"] == 1
    assert movie["overview"] == "从 Emby 4.8 导入的电影。"
    assert movie["community_rating"] == 8.5
    assert movie["official_rating"] == "PG-13"
    assert movie["runtime_ticks"] == 5400 * 10_000_000
    assert movie["source_path"] == "/CloudNAS/115open/电影/导入电影.mkv"
    from app.mediaserver.dto import parse_genres

    assert parse_genres(movie) == ["剧情"]
    poster = Path(ms_runtime.data_dir) / movie["poster_path"]
    assert poster.is_file() and poster.read_bytes() == FAKE_POSTER
    backdrop = Path(ms_runtime.data_dir) / movie["backdrop_path"]
    assert backdrop.is_file() and backdrop.read_bytes() == FAKE_BACKDROP

    movie2 = by_name["第二部电影"]
    assert movie2["tmdb_id"] is None
    assert parse_genres(movie2) == ["剧情"]  # 反向 ItemLinks2 也识别
    assert movie2["source_path"] == "/CloudNAS/光鸭云盘/电影/第二部电影.mkv"

    series, _ = db.ms_query_items(recursive=True, types=["series"])
    assert series[0]["name"] == "导入剧集"
    assert parse_genres(series[0]) == ["动画"]
    series_poster = Path(ms_runtime.data_dir) / series[0]["poster_path"]
    assert series_poster.read_bytes() == b"\xff\xd8series48-poster"
    seasons = db.ms_children(int(series[0]["id"]))
    assert seasons[0]["name"] == "第 1 季"
    episodes = db.ms_children(int(seasons[0]["id"]))
    assert [e["episode_no"] for e in episodes] == [1, 2]
    ep1 = episodes[0]
    assert ep1["season_no"] == 1
    assert ep1["intro_start_ticks"] == 5 * 10_000_000
    assert ep1["intro_end_ticks"] == 65 * 10_000_000
    assert ep1["credits_start_ticks"] == 1400 * 10_000_000

    user = db.ms_get_user_by_name("davide")
    state = db.ms_get_playstate(int(user["id"]), int(movie["id"]))
    assert state["played"] == 1 and state["play_count"] == 2
    assert state["favorite"] == 1
    assert str(state["last_played_at"]).startswith("2026-12-01")
    ep_state = db.ms_get_playstate(int(user["id"]), int(ep1["id"]))
    assert ep_state["position_ticks"] == 300 * 10_000_000
    assert ep_state["played"] == 0

    subs = db.ms_list_subtitles(int(movie["id"]))
    assert len(subs) == 1 and subs[0]["language"] == "chi"
    subs2 = db.ms_list_subtitles(int(movie2["id"]))
    assert len(subs2) == 1 and subs2[0]["codec"] == "ass"

    assert _hash(db_path) == before_hash
    assert db_path.stat().st_mtime_ns == before_mtime

    counts_before = db.ms_count_items()
    report2 = ms_runtime.import_emby(str(db_path))
    assert report2["imported"]["items"] == 6
    assert db.ms_count_items() == counts_before
    assert len(db.ms_list_users()) == 1
    assert len(db.ms_list_libraries()) == 2


def test_48_import_without_auth_fallback_user(ms_runtime, tmp_path):
    _config, db_path = build_emby48_fixture(tmp_path, with_auth=False)
    report = ms_runtime.import_emby(str(db_path))
    assert report["imported"]["users_created"] == ["emby-import"]


def test_no_items_table_report(tmp_path):
    db_path = tmp_path / "empty.db"
    conn = sqlite3.connect(str(db_path))
    conn.execute("CREATE TABLE Something (Id INTEGER)")
    conn.commit()
    conn.close()
    report = inspect_emby_library(str(db_path))
    assert report["schema"]["layout"] == "unknown"
    assert report["unmapped"][0]["reason"] == "no_items_table"


# ---------------------------------------------------------------------------
# 图片导入性能：本地优先 + 有界并发批量下载
# ---------------------------------------------------------------------------

def _counting_downloader(fail_marker: str = "", delay: float = 0.0):
    """同步假下载器：记录调用 URL 与峰值并发（线程内调用）。"""
    import threading
    import time

    state = {"urls": [], "active": 0, "peak": 0}
    lock = threading.Lock()

    def _download(url: str):
        with lock:
            state["urls"].append(url)
            state["active"] += 1
            state["peak"] = max(state["peak"], state["active"])
        try:
            if delay:
                time.sleep(delay)
            if fail_marker and fail_marker in url:
                return None
            return b"\xff\xd8downloaded-" + url.rsplit("/", 1)[-1].encode()
        finally:
            with lock:
                state["active"] -= 1

    return _download, state


def test_48_images_local_priority_no_download(ms_db, ms_settings, fake_meta,
                                              tmp_path):
    """本地 metadata 与 Images URL 都有时走本地拷贝，不发下载请求。"""
    config, db_path = build_emby48_fixture(tmp_path)
    local_dir = (config / "metadata" / "library" / MOVIE_GUID[:2]
                 / MOVIE_GUID)
    local_dir.mkdir(parents=True)
    (local_dir / "poster.jpg").write_bytes(b"\xff\xd8local-movie-poster")
    (local_dir / "backdrop.jpg").write_bytes(b"\xff\xd8local-movie-backdrop")

    downloader, state = _counting_downloader()
    data_dir = tmp_path / "data"
    report = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader)
    # 电影的两个 URL 都不应被下载（本地命中）
    assert not any("movie1" in url for url in state["urls"])
    movies, _ = ms_db.ms_query_items(recursive=True, types=["movie"])
    movie = {m["name"]: m for m in movies}["导入电影"]
    assert (data_dir / movie["poster_path"]).read_bytes() == \
        b"\xff\xd8local-movie-poster"
    assert (data_dir / movie["backdrop_path"]).read_bytes() == \
        b"\xff\xd8local-movie-backdrop"
    # 电影海报+背景、剧集海报均为本地拷贝
    assert report["imported"]["images_local"] == 3
    assert report["totals"]["images_local"] == 3


def test_48_images_url_batch_backfill_concurrent(ms_db, ms_settings,
                                                 fake_meta, tmp_path):
    """URL 图片在条目落库后批量并发下载并回填 poster_path。"""
    _config, db_path = build_emby48_fixture(tmp_path)
    downloader, state = _counting_downloader(delay=0.1)
    data_dir = tmp_path / "data"
    report = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader)
    movies, _ = ms_db.ms_query_items(recursive=True, types=["movie"])
    movie = {m["name"]: m for m in movies}["导入电影"]
    assert movie["poster_path"] and movie["backdrop_path"]
    assert (data_dir / movie["poster_path"]).is_file()
    assert (data_dir / movie["backdrop_path"]).is_file()
    assert report["imported"]["images_downloaded"] >= 2
    assert report["imported"]["images_failed"] == 0
    # 两张 URL 图并发下载（峰值并发 > 1），非串行
    assert state["peak"] >= 2


def test_48_images_download_failure_does_not_block(ms_db, ms_settings,
                                                   fake_meta, tmp_path):
    """单张图片下载失败只计 failed，不阻塞条目与播放状态导入。"""
    _config, db_path = build_emby48_fixture(tmp_path)
    downloader, _state = _counting_downloader(fail_marker="movie1.jpg")
    data_dir = tmp_path / "data"
    report = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader)
    assert report["imported"]["items"] == 6
    assert report["imported"]["playstates"] == 2
    assert report["imported"]["images_failed"] >= 1
    movies, _ = ms_db.ms_query_items(recursive=True, types=["movie"])
    movie = {m["name"]: m for m in movies}["导入电影"]
    assert not movie["poster_path"]  # URL 与 TMDB 兜底同源图均失败
    assert movie["backdrop_path"]  # 背景图正常回填
    user = ms_db.ms_get_user_by_name("davide")
    state = ms_db.ms_get_playstate(int(user["id"]), int(movie["id"]))
    assert state["played"] == 1
