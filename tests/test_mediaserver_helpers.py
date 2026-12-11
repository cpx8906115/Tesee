"""媒体服务端测试共享假件：假 TMDB 元数据客户端、假图片下载、运行时装配。

本文件命名为 test_mediaserver_helpers 以符合核心测试所有权范围；
无测试函数，仅供其他 test_mediaserver_* 文件 import。
"""

from __future__ import annotations

import pytest

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.mediaserver import build_runtime
from app.mediaserver.tmdb_meta import EpisodeMeta, MediaMeta, SeasonMeta

FAKE_POSTER = b"\xff\xd8\xff\xe0fake-jpeg-poster"
FAKE_BACKDROP = b"\xff\xd8\xff\xe0fake-jpeg-backdrop"


class FakeMetaClient:
    """高层接口形态的假 TMDB 元数据客户端（movie_meta 等）。"""

    def __init__(self):
        self.movies = {
            1: MediaMeta(
                tmdb_id=1, media_type="movie", title="测试电影", year=2024,
                overview="一部测试电影。", poster_path="/movie1.jpg",
                backdrop_path="/movie1-bg.jpg", genres=["剧情"],
                runtime_minutes=100),
            2: MediaMeta(
                tmdb_id=2, media_type="movie", title="本地电影", year=2023,
                overview="本地文件电影。", poster_path="/movie2.jpg",
                backdrop_path="", genres=["喜剧"], runtime_minutes=90),
        }
        self.shows = {
            10: MediaMeta(
                tmdb_id=10, media_type="tv", title="测试剧集", year=2024,
                overview="一部测试剧集。", poster_path="/show10.jpg",
                backdrop_path="/show10-bg.jpg", genres=["动画"],
                episode_runtime_minutes=24,
                seasons={1: SeasonMeta(
                    season_no=1, name="第 1 季", overview="第一季简介。",
                    poster_path="/show10-s1.jpg")}),
        }
        self.season_episodes = {
            (10, 1): {
                1: EpisodeMeta(1, "第一集标题", "第一集简介。", 24, "/ep1.jpg"),
                2: EpisodeMeta(2, "第二集标题", "第二集简介。", 24, "/ep2.jpg"),
                3: EpisodeMeta(3, "第三集标题", "第三集简介。", 24, "/ep3.jpg"),
            },
        }
        self.calls = []

    async def is_missing(self, media_type, tmdb_id):
        return int(tmdb_id) in getattr(self, "missing_ids", set())

    async def movie_meta(self, tmdb_id):
        self.calls.append(("movie", tmdb_id))
        return self.movies.get(int(tmdb_id))

    async def tv_meta(self, tmdb_id):
        self.calls.append(("tv", tmdb_id))
        return self.shows.get(int(tmdb_id))

    async def season_meta(self, tmdb_id, season_no):
        self.calls.append(("season", tmdb_id, season_no))
        episodes = self.season_episodes.get((int(tmdb_id), int(season_no)))
        if episodes is None:
            return None
        base = self.shows[int(tmdb_id)].seasons.get(int(season_no))
        return SeasonMeta(
            season_no=int(season_no),
            name=base.name if base else "",
            overview=base.overview if base else "",
            poster_path=base.poster_path if base else "",
            episodes=dict(episodes))

    async def search_movie_meta(self, title, year=None, parsed=None):
        self.calls.append(("search_movie", title, year))
        for meta in self.movies.values():
            if meta.title == title:
                return meta
        return None

    async def search_tv_meta(self, title, year=None, parsed=None):
        self.calls.append(("search_tv", title, year))
        for meta in self.shows.values():
            if meta.title == title:
                return meta
        return None


async def fake_image_downloader(url: str):
    if "bg" in url or "w1280" in url:
        return FAKE_BACKDROP
    return FAKE_POSTER


@pytest.fixture()
def ms_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def ms_settings(ms_db, tmp_path):
    store = SettingsStore(ms_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


@pytest.fixture()
def fake_meta():
    return FakeMetaClient()


@pytest.fixture()
def ms_runtime(ms_db, ms_settings, tmp_path, fake_meta):
    return build_runtime(
        ms_db, ms_settings, tmp_path / "data",
        tmdb_client=fake_meta, image_downloader=fake_image_downloader)


def build_library_tree(tmp_path):
    """造一棵小媒体树：电影库（STRM+本地 mp4）与剧集库（S01E01..E03）。"""
    movies_root = tmp_path / "movies"
    movie_dir = movies_root / "测试电影 (2024) {tmdb-1}"
    movie_dir.mkdir(parents=True)
    (movie_dir / "测试电影 (2024).strm").write_text(
        "/CloudNAS/115open/电影/测试电影.mkv", encoding="utf-8")
    (movie_dir / "测试电影 (2024).zh.srt").write_text(
        "1\n00:00:01,000 --> 00:00:02,000\n你好\n", encoding="utf-8")
    local_dir = movies_root / "本地电影 (2023) {tmdb-2}"
    local_dir.mkdir(parents=True)
    (local_dir / "本地电影 (2023).mp4").write_bytes(b"\x00" * 4096)
    (local_dir / "本地电影 (2023).en.ass").write_text(
        "[Script Info]\nTitle: test\n", encoding="utf-8")

    tv_root = tmp_path / "tv"
    season_dir = tv_root / "测试剧集 (2024) {tmdb-10}" / "Season 1"
    season_dir.mkdir(parents=True)
    for ep in (1, 2, 3):
        (season_dir / f"测试剧集 S01E{ep:02d}.strm").write_text(
            f"https://example.com/show/s01e{ep:02d}.mkv", encoding="utf-8")
    (season_dir / "测试剧集 S01E01.chs.srt").write_text(
        "1\n00:00:01,000 --> 00:00:02,000\n第一集\n", encoding="utf-8")
    return movies_root, tv_root


def scan_sample_libraries(runtime, tmp_path):
    """建库并扫描样本树，返回 (movie_lib_id, tv_lib_id, reports)。"""
    movies_root, tv_root = build_library_tree(tmp_path)
    movie_lib = runtime.db.ms_create_library({
        "name": "电影", "path": str(movies_root), "lib_type": "movies"})
    tv_lib = runtime.db.ms_create_library({
        "name": "剧集", "path": str(tv_root), "lib_type": "tvshows"})
    reports = [runtime.scan_library(movie_lib), runtime.scan_library(tv_lib)]
    return movie_lib, tv_lib, reports
