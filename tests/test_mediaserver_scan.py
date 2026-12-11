"""媒体服务端扫描器测试：STRM 树扫描、TMDB 元数据、字幕、增量清理。"""

from __future__ import annotations

from pathlib import Path

from tests.test_mediaserver_helpers import (  # noqa: F401
    build_library_tree,
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)


def test_scan_movies_and_series(ms_runtime, tmp_path):
    movie_lib, tv_lib, reports = scan_sample_libraries(ms_runtime, tmp_path)
    assert reports[0]["movies"] == 2 and reports[0]["status"] == "done"
    assert reports[1]["series"] == 1
    assert reports[1]["seasons"] == 1
    assert reports[1]["episodes"] == 3

    db = ms_runtime.db
    movies, total = db.ms_query_items(library_id=movie_lib)
    assert total == 2
    by_name = {m["name"]: m for m in movies}
    strm_movie = by_name["测试电影"]
    assert strm_movie["tmdb_id"] == 1
    assert strm_movie["year"] == 2024
    assert strm_movie["overview"] == "一部测试电影。"
    assert strm_movie["source_path"] == "/CloudNAS/115open/电影/测试电影.mkv"
    assert strm_movie["runtime_ticks"] == 100 * 60 * 10_000_000
    assert strm_movie["poster_path"].startswith("media-images/")
    poster_file = Path(ms_runtime.data_dir) / strm_movie["poster_path"]
    assert poster_file.is_file() and poster_file.stat().st_size > 0
    assert strm_movie["backdrop_path"]
    local_movie = by_name["本地电影"]
    assert local_movie["source_path"] == local_movie["path"]

    series, _ = db.ms_query_items(library_id=tv_lib, types=["series"])
    assert series[0]["name"] == "测试剧集" and series[0]["tmdb_id"] == 10
    seasons = db.ms_children(int(series[0]["id"]))
    assert len(seasons) == 1 and seasons[0]["season_no"] == 1
    assert seasons[0]["name"] == "第 1 季"
    episodes = db.ms_children(int(seasons[0]["id"]))
    assert [e["episode_no"] for e in episodes] == [1, 2, 3]
    assert episodes[0]["name"] == "第一集标题"
    assert episodes[0]["overview"] == "第一集简介。"
    assert episodes[0]["source_path"] == "https://example.com/show/s01e01.mkv"
    assert episodes[0]["poster_path"]  # 集剧照已下载


def test_scan_subtitles_associated(ms_runtime, tmp_path):
    scan_sample_libraries(ms_runtime, tmp_path)
    db = ms_runtime.db
    movies, _ = db.ms_query_items(recursive=True, search="测试电影")
    subs = db.ms_list_subtitles(int(movies[0]["id"]))
    assert len(subs) == 1
    assert subs[0]["language"] == "chi" and subs[0]["codec"] == "srt"
    episodes, _ = db.ms_query_items(recursive=True, types=["episode"])
    ep1 = [e for e in episodes if e["episode_no"] == 1][0]
    ep_subs = db.ms_list_subtitles(int(ep1["id"]))
    assert len(ep_subs) == 1 and ep_subs[0]["language"] == "chi"
    local, _ = db.ms_query_items(recursive=True, search="本地电影")
    local_subs = db.ms_list_subtitles(int(local[0]["id"]))
    assert len(local_subs) == 1
    assert local_subs[0]["language"] == "eng" and local_subs[0]["codec"] == "ass"


def test_scan_incremental_delete(ms_runtime, tmp_path):
    movie_lib, tv_lib, _reports = scan_sample_libraries(ms_runtime, tmp_path)
    db = ms_runtime.db
    user = db.ms_create_user({"name": "davide", "password": "secret123"})
    movies, _ = db.ms_query_items(library_id=movie_lib)
    local = [m for m in movies if m["name"] == "本地电影"][0]
    db.ms_upsert_playstate(user, int(local["id"]), played=True)

    # 删除本地电影文件后重扫：条目与 playstate 应被清理
    Path(local["path"]).unlink()
    report = ms_runtime.scan_library(movie_lib)
    assert report["deleted"] >= 1
    assert db.ms_get_item(int(local["id"])) is None
    assert db.ms_get_playstate(user, int(local["id"])) is None

    # 无变化重扫：不删除、不重复建条目
    before = db.ms_count_items(library_id=tv_lib)
    report2 = ms_runtime.scan_library(tv_lib)
    assert report2["deleted"] == 0
    assert db.ms_count_items(library_id=tv_lib) == before


def test_scan_already_running(ms_runtime, tmp_path):
    movie_lib, _tv, _reports = scan_sample_libraries(ms_runtime, tmp_path)
    assert ms_runtime._begin_scan(movie_lib) is True
    try:
        result = ms_runtime.scan_library(movie_lib)
        assert result["status"] == "already_running"
    finally:
        ms_runtime._finish_scan(movie_lib, None)


def test_scan_missing_library_path(ms_runtime, tmp_path):
    lib = ms_runtime.db.ms_create_library({
        "name": "不存在", "path": str(tmp_path / "nope"), "lib_type": "mixed"})
    report = ms_runtime.scan_library(lib)
    assert report["status"] == "error"
    assert report["errors"]


def test_scan_mixed_library(ms_runtime, tmp_path):
    root = tmp_path / "mixed"
    (root / "混合剧 {tmdb-10}" / "Season 1").mkdir(parents=True)
    (root / "混合剧 {tmdb-10}" / "Season 1" / "混合剧 S01E01.strm").write_text(
        "https://example.com/e1.mkv", encoding="utf-8")
    (root / "散装电影 (2024) {tmdb-1}.strm").write_text(
        "/CloudNAS/115open/散装.mkv", encoding="utf-8")
    lib = ms_runtime.db.ms_create_library({
        "name": "混合", "path": str(root), "lib_type": "mixed"})
    report = ms_runtime.scan_library(lib)
    assert report["movies"] == 1 and report["episodes"] == 1
    assert report["series"] == 1
