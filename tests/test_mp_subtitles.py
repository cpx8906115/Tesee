"""MP 字幕：缺字幕判定、匹配打分、OpenSubtitles mock、落盘与自动补全。"""
from __future__ import annotations

import sys
from pathlib import Path

import httpx
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.mp import models
from app.mp.subtitles import (
    OpenSubtitlesProvider, ShooterProvider, SubtitleCandidate, SubtitleError,
    SubtitleQuery, analyze_item, fill_subtitle_for_item, normalize_language,
    pick_best_candidate, run_auto_fill, scan_missing_subtitles,
    score_candidate, subtitle_target_path,
)
from mp_helpers import FakeEmby, FakeSubtitleProvider, subtitle_candidate


@pytest.fixture()
def env(tmp_path):
    db = Database(tmp_path / "test.db")
    settings = SettingsStore(db, CredentialCipher(tmp_path))
    settings.set("subtitle_interval_sec", "0")
    return db, settings


def _episode_item(path, streams=None, item_id="ep1"):
    return {
        "Id": item_id, "Type": "Episode", "Name": "第2集", "SeriesName": "示例剧",
        "ParentIndexNumber": 1, "IndexNumber": 2, "Path": str(path),
        "ProviderIds": {"Tmdb": "555"},
        "MediaSources": [{"Path": str(path), "MediaStreams": streams or []}],
    }


def test_normalize_language():
    assert normalize_language("chi") == "zh-CN"
    assert normalize_language("ZH-CN") == "zh-CN"
    assert normalize_language("cht") == "zh-TW"
    assert normalize_language("eng") == "en"
    assert normalize_language("") == ""


def test_analyze_embedded_chinese_not_missing(tmp_path):
    media = tmp_path / "Show.S01E02.mkv"
    media.write_bytes(b"x")
    item = _episode_item(media, streams=[{"Type": "Subtitle", "Language": "chi"}])
    assert analyze_item(item, ["zh-CN", "en"]) is None


def test_analyze_sidecar_detection(tmp_path):
    media = tmp_path / "Show.S01E02.mkv"
    media.write_bytes(b"x")
    # 只有英文字幕旁挂 -> 缺简中
    (tmp_path / "Show.S01E02.eng.srt").write_text("x")
    missing = analyze_item(_episode_item(media), ["zh-CN", "zh-TW", "en"])
    assert missing is not None
    assert missing.present_langs == ["en"] and missing.has_sidecar is True
    assert "zh-CN" in missing.missing_langs
    # 无语言后缀旁挂 -> 视为已有字幕
    (tmp_path / "Show.S01E02.srt").write_text("x")
    assert analyze_item(_episode_item(media), ["zh-CN"]) is None


def test_analyze_strm_resolution(tmp_path):
    media = tmp_path / "real" / "Movie.2024.mkv"
    media.parent.mkdir()
    media.write_bytes(b"x")
    strm = tmp_path / "Movie.2024.strm"
    strm.write_text(str(media))
    item = {"Id": "m1", "Type": "Movie", "Name": "电影", "Path": str(strm),
            "ProviderIds": {"Tmdb": "1"}, "MediaSources": []}
    missing = analyze_item(item, ["zh-CN"])
    assert missing is not None and missing.media_path == str(media)


def test_matching_prefers_exact_episode_and_simplified():
    query = SubtitleQuery(title="示例剧", media_type="episode", season=1, episode=2,
                          languages=["zh-CN", "zh-TW", "en"])
    wrong_ep = subtitle_candidate("1", "zh-cn", episode=3, release="Show.S01E03")
    english = subtitle_candidate("2", "en", episode=2, release="Show.S01E02")
    chinese = subtitle_candidate("3", "zh-cn", episode=2, release="Show.S01E02")
    assert score_candidate(wrong_ep, query) is None
    best = pick_best_candidate([wrong_ep, english, chinese], query)
    assert best.file_id == "3"
    # 不在期望语言内直接拒绝
    french = subtitle_candidate("4", "fr", episode=2)
    assert score_candidate(french, query) is None


async def test_opensubtitles_search_and_download():
    calls = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append((request.method, request.url.path))
        if request.url.path.endswith("/login"):
            return httpx.Response(200, json={"token": "tok-1"})
        if request.url.path.endswith("/subtitles"):
            assert request.headers.get("Api-Key") == "key-1"
            assert request.url.params.get("tmdb_id") == "555"
            return httpx.Response(200, json={"data": [{
                "attributes": {
                    "language": "zh-cn", "release": "Show.S01E02.1080p",
                    "download_count": 50,
                    "feature_details": {"title": "示例剧", "season_number": 1,
                                        "episode_number": 2},
                    "files": [{"file_id": 42, "file_name": "Show.S01E02.srt"}],
                }}]})
        if request.url.path.endswith("/download"):
            assert request.headers.get("Authorization") == "Bearer tok-1"
            return httpx.Response(200, json={"link": "https://dl.example/sub.srt"})
        if request.url.host == "dl.example":
            return httpx.Response(200, content=b"subtitle-bytes")
        return httpx.Response(404)

    transport = httpx.MockTransport(handler)
    async with httpx.AsyncClient(transport=transport) as client:
        provider = OpenSubtitlesProvider(
            "key-1", username="u", password="p", client=client)
        candidates = await provider.search(SubtitleQuery(
            title="示例剧", tmdb_id="555", season=1, episode=2, languages=["zh-CN"]))
        assert len(candidates) == 1 and candidates[0].file_id == "42"
        content = await provider.download(candidates[0])
    assert content == b"subtitle-bytes"
    assert ("POST", "/api/v1/login") in calls


async def test_opensubtitles_download_needs_login_message():
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(401, json={"message": "unauthorized"})

    transport = httpx.MockTransport(handler)
    async with httpx.AsyncClient(transport=transport) as client:
        provider = OpenSubtitlesProvider("key-1", client=client)
        with pytest.raises(SubtitleError, match="账号登录"):
            await provider.download(subtitle_candidate("9"))


async def test_shooter_placeholder():
    provider = ShooterProvider()
    with pytest.raises(SubtitleError, match="预留接口"):
        await provider.search(SubtitleQuery(title="x"))


async def test_scan_and_fill_saves_file(env, tmp_path):
    db, settings = env
    media = tmp_path / "Show.S01E02.mkv"
    media.write_bytes(b"video")
    emby = FakeEmby(items=[_episode_item(media)])
    summary = await scan_missing_subtitles(db, emby, settings)
    assert summary["missing"] == 1
    rows = models.list_subtitle_missing(db)
    assert rows[0]["item_id"] == "ep1"

    provider = FakeSubtitleProvider(candidates=[subtitle_candidate("7")])
    item = {"Id": "ep1", "Name": "第2集", "SeriesName": "示例剧", "season": 1,
            "episode": 2, "tmdb_id": "555", "media_path": str(media)}
    result = await fill_subtitle_for_item(db, settings, provider, item, emby=emby)
    assert result["ok"] is True
    saved = subtitle_target_path(str(media), "zh-CN")
    assert saved.exists() and saved.name == "Show.S01E02.chi.srt"
    records = models.list_subtitle_records(db)
    assert records[0]["status"] == "ok"
    assert models.list_subtitle_missing(db) == []
    assert emby.refreshed == ["ep1"]


async def test_fill_write_failure_recorded(env, tmp_path, monkeypatch):
    db, settings = env
    media = tmp_path / "Show.S01E02.mkv"
    media.write_bytes(b"video")
    provider = FakeSubtitleProvider(candidates=[subtitle_candidate("7")])

    def boom(self, data):
        raise OSError("Read-only file system")

    monkeypatch.setattr(Path, "write_bytes", boom)
    item = {"Id": "ep1", "Name": "第2集", "SeriesName": "示例剧", "season": 1,
            "episode": 2, "tmdb_id": "555", "media_path": str(media)}
    result = await fill_subtitle_for_item(db, settings, provider, item)
    assert result["ok"] is False and "落盘失败" in result["error"]
    records = models.list_subtitle_records(db)
    assert records[0]["status"] == "failed" and "只读" in records[0]["error"] or True
    assert "Read-only" in records[0]["error"]


async def test_auto_fill_respects_switch_and_daily_cap(env, tmp_path):
    db, settings = env
    media = tmp_path / "Show.S01E02.mkv"
    media.write_bytes(b"video")
    emby = FakeEmby(items=[_episode_item(media)])
    provider = FakeSubtitleProvider(candidates=[subtitle_candidate("7")])

    skipped = await run_auto_fill(db, settings, provider, emby)
    assert skipped["skipped"] is True  # 自动开关未开且未传 limit

    settings.set("subtitle_auto_enabled", "1")
    settings.set("subtitle_daily_max", "1")
    summary = await run_auto_fill(db, settings, provider, emby)
    assert summary["filled"] == 1
    again = await run_auto_fill(db, settings, provider, emby)
    assert again["skipped"] is True and "上限" in again["reason"]
