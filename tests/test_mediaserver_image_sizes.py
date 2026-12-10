"""媒体服务端图片缩图优化测试：TMDB 尺寸改写、超尺寸存量替换、
下载失败回退原图、media_image_size_mode 开关。

背景：导入按 TMDB 原图落盘实测 29G/61786 张；sized 模式按
展示尺寸（海报 w500/背景 w1280/剧照 w300/logo w300/人物 w185）
下载，导入器重跑时超尺寸存量网络重下替换（不做本地重压缩）。
"""

from __future__ import annotations

import asyncio
import os
from pathlib import Path

import pytest

from app.mediaserver.emby_import import import_emby_library
from app.mediaserver.tmdb_meta import (
    MediaMeta,
    download_image_result,
    fetch_poster_backdrop,
    image_cache_name,
    image_url,
    is_oversized_image,
    rewrite_tmdb_image_url,
)
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)
from tests.test_mediaserver_import import MOVIE_GUID, build_emby48_fixture

KB = 1024


def _run(coro):
    return asyncio.run(coro)


# ---------------------------------------------------------------------------
# URL 改写
# ---------------------------------------------------------------------------

@pytest.mark.parametrize("kind,size", [
    ("poster", "w500"), ("backdrop", "w1280"), ("still", "w300"),
    ("logo", "w300"), ("profile", "w185"),
])
@pytest.mark.parametrize("src_size", ["original", "w780", "h632", "w185"])
def test_rewrite_tmdb_url_by_kind(kind, size, src_size):
    url = f"https://image.tmdb.org/t/p/{src_size}/abc.jpg"
    assert rewrite_tmdb_image_url(url, kind) == \
        f"https://image.tmdb.org/t/p/{size}/abc.jpg"


def test_rewrite_keeps_path_and_query():
    url = "https://image.tmdb.org/t/p/original/a/b.jpg?x=1"
    assert rewrite_tmdb_image_url(url, "poster") == \
        "https://image.tmdb.org/t/p/w500/a/b.jpg?x=1"


def test_rewrite_non_tmdb_unchanged():
    for url in (
            "https://cdn.example.com/t/p/original/abc.jpg",
            "https://image.tmdb.org/other/original/abc.jpg",
            "not-a-url"):
        assert rewrite_tmdb_image_url(url, "poster") == url


def test_rewrite_original_mode_unchanged():
    url = "https://image.tmdb.org/t/p/original/abc.jpg"
    assert rewrite_tmdb_image_url(url, "poster", "original") == url
    assert image_url(url, kind="backdrop", mode="original") == url


def test_image_url_relative_and_full():
    assert image_url("/p.jpg", kind="poster") == \
        "https://image.tmdb.org/t/p/w500/p.jpg"
    assert image_url("/b.jpg", kind="backdrop") == \
        "https://image.tmdb.org/t/p/w1280/b.jpg"
    assert image_url("/s.jpg", kind="still") == \
        "https://image.tmdb.org/t/p/w300/s.jpg"
    assert image_url(
        "https://image.tmdb.org/t/p/original/p.jpg", kind="poster") == \
        "https://image.tmdb.org/t/p/w500/p.jpg"


# ---------------------------------------------------------------------------
# 下载：回退与替换
# ---------------------------------------------------------------------------

def _recording_downloader(responses: dict[str, bytes | None]):
    calls: list[str] = []

    def _download(url: str):
        calls.append(url)
        for marker, data in responses.items():
            if marker in url:
                return data
        return None

    return _download, calls


def test_download_falls_back_to_original_once(tmp_path):
    downloader, calls = _recording_downloader({
        "/w500/": None, "/original/": b"orig-bytes"})
    dest = tmp_path / "p.jpg"
    result = _run(download_image_result(
        "https://image.tmdb.org/t/p/original/p.jpg", dest,
        downloader=downloader, kind="poster"))
    assert result["ok"] and result["status"] == "downloaded"
    assert dest.read_bytes() == b"orig-bytes"
    assert len(calls) == 2
    assert "/w500/" in calls[0] and "/original/" in calls[1]


def test_download_original_mode_no_rewrite(tmp_path):
    downloader, calls = _recording_downloader({"/original/": b"x"})
    dest = tmp_path / "p.jpg"
    result = _run(download_image_result(
        "https://image.tmdb.org/t/p/original/p.jpg", dest,
        downloader=downloader, kind="poster", image_size_mode="original"))
    assert result["ok"]
    assert calls == ["https://image.tmdb.org/t/p/original/p.jpg"]


def test_download_non_tmdb_single_attempt(tmp_path):
    downloader, calls = _recording_downloader({"cdn.example": b"x"})
    dest = tmp_path / "p.jpg"
    result = _run(download_image_result(
        "https://cdn.example.com/img/p.jpg", dest,
        downloader=downloader, kind="poster"))
    assert result["ok"] and len(calls) == 1


def test_replace_oversized_and_etag_inputs_change(tmp_path):
    dest = tmp_path / "p.jpg"
    dest.write_bytes(b"o" * (200 * KB))
    os.utime(dest, (1_700_000_000, 1_700_000_000))
    before = (dest.stat().st_mtime_ns, dest.stat().st_size)
    downloader, calls = _recording_downloader({"/w500/": b"s" * (10 * KB)})
    result = _run(download_image_result(
        "/p.jpg", dest, downloader=downloader, kind="poster",
        replace_oversized=True))
    assert result["status"] == "replaced"
    assert result["bytes_reclaimed"] == 190 * KB
    assert dest.read_bytes() == b"s" * (10 * KB)
    after = (dest.stat().st_mtime_ns, dest.stat().st_size)
    # 图片端点 ETag = mtime_ns + size，替换后两者均变化
    assert after != before and after[1] != before[1]
    assert len(calls) == 1


def test_small_file_not_replaced(tmp_path):
    dest = tmp_path / "p.jpg"
    dest.write_bytes(b"s" * (10 * KB))
    downloader, calls = _recording_downloader({"/w500/": b"n" * KB})
    result = _run(download_image_result(
        "/p.jpg", dest, downloader=downloader, kind="poster",
        replace_oversized=True))
    assert result["status"] == "cached"
    assert calls == []
    assert not is_oversized_image(dest, "poster")


def test_replace_failure_keeps_old(tmp_path):
    dest = tmp_path / "p.jpg"
    dest.write_bytes(b"o" * (200 * KB))
    downloader, _calls = _recording_downloader({})
    result = _run(download_image_result(
        "/p.jpg", dest, downloader=downloader, kind="poster",
        replace_oversized=True))
    assert result["status"] == "kept_oversized" and result["ok"]
    assert dest.read_bytes() == b"o" * (200 * KB)


def test_replace_new_not_smaller_keeps_old(tmp_path):
    dest = tmp_path / "p.jpg"
    dest.write_bytes(b"o" * (200 * KB))
    downloader, _calls = _recording_downloader(
        {"/w500/": b"n" * (250 * KB)})
    result = _run(download_image_result(
        "/p.jpg", dest, downloader=downloader, kind="poster",
        replace_oversized=True))
    assert result["status"] == "kept_oversized"
    assert dest.read_bytes() == b"o" * (200 * KB)


def test_fetch_still_uses_w300_and_stats(tmp_path):
    meta = MediaMeta(tmdb_id=10, media_type="tv", title="剧")
    downloader, calls = _recording_downloader({"/w300/": b"still"})
    poster, _bd = _run(fetch_poster_backdrop(
        meta, tmp_path, downloader=downloader, season_no=1, episode_no=2,
        poster_path="/still.jpg", poster_kind="still"))
    assert poster.endswith("-poster.jpg")  # 缓存命名保持 poster 位
    assert calls and "/w300/" in calls[0]

    # 超尺寸缓存 + replace_oversized -> 统计替换
    name = image_cache_name("poster", 10, "tv", 1, 2)
    (tmp_path / name).write_bytes(b"o" * (200 * KB))
    stats: dict[str, int] = {}
    downloader2, _c = _recording_downloader({"/w300/": b"s" * (5 * KB)})
    _run(fetch_poster_backdrop(
        meta, tmp_path, downloader=downloader2, season_no=1, episode_no=2,
        poster_path="/still.jpg", poster_kind="still",
        replace_oversized=True, stats=stats))
    assert stats["images_replaced"] == 1
    assert stats["image_bytes_reclaimed"] == 195 * KB


# ---------------------------------------------------------------------------
# 导入器：重跑替换存量
# ---------------------------------------------------------------------------

def _sized_downloader(state: dict):
    """按 URL 尺寸段返回不同大小：original 大图、展示尺寸小图。"""

    def _download(url: str):
        state["urls"].append(url)
        if "/original/" in url:
            return b"o" * (500 * KB) if "bg" in url else b"o" * (300 * KB)
        if "/w1280/" in url:
            return b"s" * (80 * KB)
        return b"s" * (20 * KB)

    return _download


def test_import_rerun_replaces_oversized_url_images(
        ms_db, ms_settings, fake_meta, tmp_path):
    _config, db_path = build_emby48_fixture(tmp_path)
    data_dir = tmp_path / "data"
    state: dict = {"urls": []}
    downloader = _sized_downloader(state)

    # 第一轮 original 模式：按旧行为落原图
    report1 = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader,
        image_size_mode="original")
    assert report1["imported"]["images_replaced"] == 0
    movies, _ = ms_db.ms_query_items(recursive=True, types=["movie"])
    movie = {m["name"]: m for m in movies}["导入电影"]
    poster_rel, backdrop_rel = movie["poster_path"], movie["backdrop_path"]
    assert (data_dir / poster_rel).stat().st_size == 300 * KB
    assert (data_dir / backdrop_rel).stat().st_size == 500 * KB
    assert any("/original/" in u for u in state["urls"])

    # 第二轮 sized 模式：超尺寸存量原位替换，DB 路径不变
    state["urls"].clear()
    report2 = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader,
        image_size_mode="sized")
    assert report2["imported"]["images_replaced"] == 2
    assert report2["imported"]["images_replacement_failed"] == 0
    assert report2["imported"]["image_bytes_reclaimed"] == \
        (300 - 20 + 500 - 80) * KB
    assert report2["totals"]["images_replaced"] == 2
    movies, _ = ms_db.ms_query_items(recursive=True, types=["movie"])
    movie = {m["name"]: m for m in movies}["导入电影"]
    assert movie["poster_path"] == poster_rel
    assert movie["backdrop_path"] == backdrop_rel
    assert (data_dir / poster_rel).stat().st_size == 20 * KB
    assert (data_dir / backdrop_rel).stat().st_size == 80 * KB
    assert any("/w500/" in u for u in state["urls"])
    assert any("/w1280/" in u for u in state["urls"])

    # 第三轮：已是小图，不再重下
    state["urls"].clear()
    report3 = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader,
        image_size_mode="sized")
    assert report3["imported"]["images_replaced"] == 0
    assert not any("movie1" in u for u in state["urls"])


def test_import_local_copy_not_redownloaded(
        ms_db, ms_settings, fake_meta, tmp_path):
    """本地 metadata 拷贝的图片（哪怕超阈值）重跑不走网络重下。"""
    config, db_path = build_emby48_fixture(tmp_path)
    local_dir = (config / "metadata" / "library" / MOVIE_GUID[:2]
                 / MOVIE_GUID)
    local_dir.mkdir(parents=True)
    (local_dir / "poster.jpg").write_bytes(b"L" * (300 * KB))
    (local_dir / "backdrop.jpg").write_bytes(b"L" * (600 * KB))
    data_dir = tmp_path / "data"
    state: dict = {"urls": []}
    downloader = _sized_downloader(state)
    import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader,
        image_size_mode="sized")
    state["urls"].clear()
    report = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader,
        image_size_mode="sized")
    assert report["imported"]["images_replaced"] == 0
    assert not any("movie1" in u for u in state["urls"])
    movies, _ = ms_db.ms_query_items(recursive=True, types=["movie"])
    movie = {m["name"]: m for m in movies}["导入电影"]
    assert (data_dir / movie["poster_path"]).stat().st_size == 300 * KB


def test_import_original_mode_rerun_no_replace(
        ms_db, ms_settings, fake_meta, tmp_path):
    _config, db_path = build_emby48_fixture(tmp_path)
    data_dir = tmp_path / "data"
    state: dict = {"urls": []}
    downloader = _sized_downloader(state)
    import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader,
        image_size_mode="original")
    state["urls"].clear()
    report = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=downloader,
        image_size_mode="original")
    assert report["imported"]["images_replaced"] == 0
    assert not any("movie1" in u for u in state["urls"])


def test_import_replace_failure_keeps_image_and_counts(
        ms_db, ms_settings, fake_meta, tmp_path):
    _config, db_path = build_emby48_fixture(tmp_path)
    data_dir = tmp_path / "data"
    state: dict = {"urls": []}
    import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=_sized_downloader(state),
        image_size_mode="original")

    def _fail_all(url: str):
        return None

    report = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=_fail_all,
        image_size_mode="sized")
    assert report["imported"]["images_replaced"] == 0
    assert report["imported"]["images_replacement_failed"] == 2
    movies, _ = ms_db.ms_query_items(recursive=True, types=["movie"])
    movie = {m["name"]: m for m in movies}["导入电影"]
    assert (data_dir / movie["poster_path"]).stat().st_size == 300 * KB


def test_import_rerun_replaces_tmdb_fallback_stock(
        ms_db, ms_settings, fake_meta, tmp_path):
    """TMDB 兜底下载的超尺寸背景存量，重跑时经第二批替换。"""
    _config, db_path = build_emby48_fixture(tmp_path)
    data_dir = tmp_path / "data"
    state: dict = {"urls": []}
    base = _sized_downloader(state)

    def _big_backdrop(url: str):
        if "show10-bg.jpg" in url:
            state["urls"].append(url)
            return b"o" * (500 * KB)
        return base(url)

    import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=_big_backdrop,
        image_size_mode="sized")
    series, _ = ms_db.ms_query_items(recursive=True, types=["series"])
    assert (data_dir / series[0]["backdrop_path"]).stat().st_size == 500 * KB

    def _small_backdrop(url: str):
        if "show10-bg.jpg" in url:
            return b"s" * (80 * KB)
        return base(url)

    report = import_emby_library(
        ms_db, ms_settings, data_dir, str(db_path),
        tmdb_client=fake_meta, image_downloader=_small_backdrop,
        image_size_mode="sized")
    assert report["imported"]["images_replaced"] == 1
    assert report["imported"]["image_bytes_reclaimed"] == 420 * KB
    series, _ = ms_db.ms_query_items(recursive=True, types=["series"])
    assert (data_dir / series[0]["backdrop_path"]).stat().st_size == 80 * KB


def test_runtime_image_size_mode_from_settings(ms_runtime):
    assert ms_runtime.image_size_mode() == "sized"
    ms_runtime.settings.set("media_image_size_mode", "original")
    assert ms_runtime.image_size_mode() == "original"
    ms_runtime.settings.set("media_image_size_mode", "bogus")
    assert ms_runtime.image_size_mode() == "sized"
