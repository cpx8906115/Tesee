"""媒体第 5 批播放增强后端测试：音轨/内嵌字幕轨、章节、内嵌字幕
抽取（本地 ffmpeg / STRM 409 / 图形字幕 415）、playability.mse。
"""

from __future__ import annotations

import shutil
import subprocess

import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient

from app.mediaserver import web as media_web
from app.mediaserver.web import browser_playability, router
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)


def _client(runtime):
    app = FastAPI()
    app.state.db = runtime.db
    app.state.settings = runtime.settings
    app.state.data_dir = runtime.data_dir
    app.state.mediaserver = runtime
    app.include_router(router)
    return TestClient(app)


def _library(runtime):
    media_web._list_cache.clear()
    return runtime.db.ms_create_library({
        "name": "播放库", "path": "/media/播放库", "lib_type": "movies"})


def _movie(runtime, lib_id, name, tmdb_id, path, source="", **extra):
    return runtime.db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "name": name,
        "sort_name": name, "tmdb_id": tmdb_id, "year": 2024,
        "genres": ["剧情"], "path": path, "source_path": source,
        "added_at": "2026-12-14 00:00:00", **extra})


def test_version_tracks_payload(ms_runtime):
    runtime = ms_runtime
    client = _client(runtime)
    lib_id = _library(runtime)
    movie_id = _movie(
        runtime, lib_id, "多轨片", 501,
        "/media/播放库/多轨片.strm", "/115open/电影/多轨片.mkv")
    runtime.db.ms_set_media_streams(movie_id, [
        {"Type": "Video", "Codec": "hevc", "Index": 0, "Width": 3840,
         "Height": 2160, "IsDefault": True},
        {"Type": "Audio", "Codec": "eac3", "Index": 1, "Language": "chi",
         "Title": "国语", "Channels": 6, "ChannelLayout": "5.1",
         "IsDefault": True, "DisplayTitle": "EAC3 5.1 chi"},
        {"Type": "Audio", "Codec": "aac", "Index": 2, "Language": "eng",
         "Channels": 2, "ChannelLayout": "stereo", "IsDefault": False},
        {"Type": "Subtitle", "Codec": "subrip", "Index": 3,
         "Language": "chi", "Title": "简体中文", "IsDefault": True},
        {"Type": "Subtitle", "Codec": "ass", "Index": 4,
         "Language": "eng", "IsForced": True},
        {"Type": "Subtitle", "Codec": "hdmv_pgs_subtitle", "Index": 5,
         "Language": "chi"},
        # 外挂字幕不进 subtitle_tracks（走详情 subtitles 通道）
        {"Type": "Subtitle", "Codec": "subrip", "Index": 6,
         "Language": "chi", "IsExternal": True,
         "Path": "/subs/多轨片.zh.srt"},
    ], container="mkv", source="test")

    detail = client.get(f"/media/api/items/{movie_id}").json()
    version = detail["versions"][0]
    audio = version["audio_tracks"]
    assert [t["index"] for t in audio] == [1, 2]
    assert audio[0] == {
        "index": 1, "codec": "eac3", "language": "chi", "title": "国语",
        "channels": 6, "channel_layout": "5.1", "is_default": True,
        "display_title": "EAC3 5.1 chi"}
    assert audio[1]["codec"] == "aac" and audio[1]["is_default"] is False
    assert "aac" in audio[1]["display_title"].lower()

    subs = version["subtitle_tracks"]
    assert [t["index"] for t in subs] == [3, 4, 5]  # 外挂 Index 6 不在内
    assert subs[0]["text"] is True and subs[0]["is_default"] is True
    assert subs[0]["url"] == (
        f"/media/api/items/{movie_id}/embedded-subtitles/3"
        f"?media_source_id={movie_id}")
    assert subs[1]["text"] is True and subs[1]["is_forced"] is True
    assert "强制" in subs[1]["display_title"]
    # 图形字幕：text=False 且无 url，前端置灰
    assert subs[2]["codec"] == "hdmv_pgs_subtitle"
    assert subs[2]["text"] is False and subs[2]["url"] == ""


def test_audio_tracks_filename_fallback(ms_runtime):
    runtime = ms_runtime
    client = _client(runtime)
    lib_id = _library(runtime)
    # 无真实流 + 文件名显式音频标记：单轨兜底
    marked = _movie(
        runtime, lib_id, "标记片", 502,
        "/media/播放库/标记片.strm",
        "/115open/电影/标记片.2024.HEVC.DTS-HD.5.1.mkv")
    version = client.get(f"/media/api/items/{marked}").json()["versions"][0]
    assert version["audio_tracks"] == [{
        "index": 1, "codec": "dts", "language": "", "title": "",
        "channels": 6, "channel_layout": "5.1", "is_default": True,
        "display_title": "DTS 5.1"}]
    assert version["subtitle_tracks"] == []
    # 无真实流 + 无标记：空列表，不以占位 aac 冒充
    plain = _movie(
        runtime, lib_id, "无标记片", 503,
        "/media/播放库/无标记片.strm", "/115open/电影/无标记片.mkv")
    version = client.get(f"/media/api/items/{plain}").json()["versions"][0]
    assert version["audio_tracks"] == []
    assert version["subtitle_tracks"] == []


def test_detail_chapters_and_next_episode(ms_runtime):
    runtime = ms_runtime
    client = _client(runtime)
    lib_id = _library(runtime)
    ticks = 10_000_000
    movie_id = _movie(
        runtime, lib_id, "章节片", 504,
        "/media/播放库/章节片.strm", "/115open/电影/章节片.mkv",
        intro_start_ticks=5 * ticks, intro_end_ticks=65 * ticks,
        credits_start_ticks=1400 * ticks)
    detail = client.get(f"/media/api/items/{movie_id}").json()
    assert detail["chapters"] == [
        {"type": "intro", "start_seconds": 5.0, "end_seconds": 65.0,
         "label": "片头"},
        {"type": "credits", "start_seconds": 1400.0,
         "end_seconds": None, "label": "片尾"},
    ]
    # 无标记：空列表
    plain = _movie(
        runtime, lib_id, "无章节片", 505,
        "/media/播放库/无章节片.strm", "/115open/电影/无章节片.mkv")
    assert client.get(f"/media/api/items/{plain}").json()["chapters"] == []
    # 仅片头起点：end 为 None
    partial = _movie(
        runtime, lib_id, "半章节片", 506,
        "/media/播放库/半章节片.strm", "/115open/电影/半章节片.mkv",
        intro_start_ticks=3 * ticks)
    chapters = client.get(f"/media/api/items/{partial}").json()["chapters"]
    assert chapters == [{
        "type": "intro", "start_seconds": 3.0, "end_seconds": None,
        "label": "片头"}]

    # 单集：chapters 与既有 next_episode 并存
    db = runtime.db
    series_id = db.ms_upsert_item({
        "library_id": lib_id, "type": "series", "name": "章节剧",
        "sort_name": "章节剧", "tmdb_id": 510, "year": 2024,
        "genres": ["剧情"], "path": "/media/播放库/章节剧"})
    season_id = db.ms_upsert_item({
        "library_id": lib_id, "parent_id": series_id, "type": "season",
        "name": "第 1 季", "sort_name": "第 1 季", "season_no": 1,
        "path": "/media/播放库/章节剧/Season 1"})
    ep_ids = []
    for ep_no in (1, 2):
        ep_ids.append(db.ms_upsert_item({
            "library_id": lib_id, "parent_id": season_id,
            "type": "episode", "name": f"第{ep_no}集",
            "sort_name": f"第{ep_no}集", "season_no": 1,
            "episode_no": ep_no,
            "path": f"/media/播放库/章节剧/S01E{ep_no:02d}.strm",
            "source_path": f"/115open/剧集/章节剧 S01E{ep_no:02d}.mkv",
            "intro_start_ticks": 10 * ticks,
            "intro_end_ticks": 90 * ticks}))
    ep_detail = client.get(f"/media/api/items/{ep_ids[0]}").json()
    assert ep_detail["next_episode"]["episode_no"] == 2
    assert ep_detail["chapters"][0]["type"] == "intro"
    assert ep_detail["chapters"][0]["end_seconds"] == 90.0


def test_playability_mse_field():
    # MKV / HEVC：可尝试 MSE 降级，level/message 语义不变
    mkv = browser_playability("mkv", "h264", "aac")
    assert mkv["level"] == "warn"
    assert mkv["mse"]["possible"] is True
    assert "MSE" in mkv["mse"]["hint"] and "播放器" in mkv["mse"]["hint"]
    hevc = browser_playability("mp4", "hevc", "aac")
    assert hevc["mse"]["possible"] is True
    # 其余：possible=False、hint 空串
    ok = browser_playability("mp4", "h264", "aac")
    assert ok["level"] == "ok" and ok["mse"] == {
        "possible": False, "hint": ""}
    blocked = browser_playability("avi", "mpeg4", "mp3")
    assert blocked["level"] == "blocked"
    assert blocked["mse"]["possible"] is False
    unknown = browser_playability("", "", "")
    assert unknown["mse"]["possible"] is False


def _make_mkv_with_subtitle(tmp_path):
    """ffmpeg 生成带 subrip 内嵌字幕轨的小 mkv（流序 v/a/s）。"""
    ffmpeg = shutil.which("ffmpeg")
    if not ffmpeg:
        pytest.skip("环境无 ffmpeg")
    srt = tmp_path / "subs.srt"
    srt.write_text(
        "1\n00:00:00,100 --> 00:00:00,900\n你好世界\n",
        encoding="utf-8")
    mkv = tmp_path / "local.mkv"
    subprocess.run(
        [ffmpeg, "-v", "error", "-y",
         "-f", "lavfi", "-i", "color=black:s=64x64:r=5:d=1",
         "-f", "lavfi", "-i", "sine=frequency=440:duration=1",
         "-i", str(srt),
         "-map", "0:v", "-map", "1:a", "-map", "2:s",
         "-c:v", "mpeg4", "-c:a", "aac", "-c:s", "srt",
         "-shortest", str(mkv)],
        check=True, timeout=60)
    return mkv


def _set_local_streams(runtime, item_id, subtitle_codec="subrip"):
    runtime.db.ms_set_media_streams(item_id, [
        {"Type": "Video", "Codec": "mpeg4", "Index": 0,
         "Width": 64, "Height": 64, "IsDefault": True},
        {"Type": "Audio", "Codec": "aac", "Index": 1,
         "Channels": 1, "IsDefault": True},
        {"Type": "Subtitle", "Codec": subtitle_codec, "Index": 2,
         "Language": "chi", "IsDefault": True},
    ], container="mkv", source="test")


def test_embedded_subtitle_extract_local(ms_runtime, tmp_path):
    runtime = ms_runtime
    client = _client(runtime)
    lib_id = _library(runtime)
    mkv = _make_mkv_with_subtitle(tmp_path)
    movie_id = _movie(runtime, lib_id, "本地片", 507, str(mkv), str(mkv))
    _set_local_streams(runtime, movie_id)
    # 同片 STRM 副版本：media_source_id 选它应 409，选本地版抽取
    strm_id = _movie(
        runtime, lib_id, "本地片", 507,
        "/media/播放库/本地片.strm", "/115open/电影/本地片.mkv")
    _set_local_streams(runtime, strm_id)

    detail = client.get(f"/media/api/items/{movie_id}").json()
    local_version = next(
        v for v in detail["versions"] if v["id"] == movie_id)
    url = local_version["subtitle_tracks"][0]["url"]
    assert url.endswith(f"media_source_id={movie_id}")

    resp = client.get(url)
    assert resp.status_code == 200, resp.text
    assert resp.headers["content-type"].startswith("text/vtt")
    assert resp.headers.get("x-subtitle-cache") == "MISS"
    assert resp.text.startswith("WEBVTT")
    assert "你好世界" in resp.text
    # 缓存落盘（{member}-{index}-{mtime}.vtt）且二次命中
    cache_dir = runtime.data_dir / "embedded-subtitles"
    cached = list(cache_dir.glob(f"{movie_id}-2-*.vtt"))
    assert len(cached) == 1 and "你好世界" in cached[0].read_text(
        encoding="utf-8")
    again = client.get(url)
    assert again.status_code == 200
    assert again.headers.get("x-subtitle-cache") == "HIT"
    assert "你好世界" in again.text

    # media_source_id 指向 STRM 成员：409 如实提示
    strm_resp = client.get(
        f"/media/api/items/{movie_id}/embedded-subtitles/2"
        f"?media_source_id={strm_id}")
    assert strm_resp.status_code == 409
    assert "内嵌字幕抽取仅支持本地文件" in strm_resp.json()["message"]
    assert "云盘直连不代理媒体字节" in strm_resp.json()["message"]
    # 组外 media_source_id / 非字幕轨索引 / 不存在索引：404 防任意 map
    assert client.get(
        f"/media/api/items/{movie_id}/embedded-subtitles/2"
        "?media_source_id=999999").status_code == 404
    assert client.get(
        f"/media/api/items/{movie_id}/embedded-subtitles/1"
        f"?media_source_id={movie_id}").status_code == 404
    assert client.get(
        f"/media/api/items/{movie_id}/embedded-subtitles/9"
        f"?media_source_id={movie_id}").status_code == 404


def test_embedded_subtitle_strm_409_and_graphic_415(ms_runtime, tmp_path):
    runtime = ms_runtime
    client = _client(runtime)
    lib_id = _library(runtime)
    # STRM 文本字幕：409
    strm_id = _movie(
        runtime, lib_id, "云盘片", 508,
        "/media/播放库/云盘片.strm", "/光鸭云盘/电影/云盘片.mkv")
    _set_local_streams(runtime, strm_id)
    resp = client.get(
        f"/media/api/items/{strm_id}/embedded-subtitles/2"
        f"?media_source_id={strm_id}")
    assert resp.status_code == 409
    assert resp.json()["error"] == "embedded_subtitle_local_only"
    assert "内嵌字幕抽取仅支持本地文件，云盘直连不代理媒体字节" \
        in resp.json()["message"]
    # 本地图形字幕：415（不调用 ffmpeg，假文件即可）
    local_file = tmp_path / "graphic.mkv"
    local_file.write_bytes(b"\x00" * 1024)
    graphic_id = _movie(
        runtime, lib_id, "图形片", 509, str(local_file), str(local_file))
    _set_local_streams(runtime, graphic_id, subtitle_codec="pgs")
    resp = client.get(
        f"/media/api/items/{graphic_id}/embedded-subtitles/2"
        f"?media_source_id={graphic_id}")
    assert resp.status_code == 415
    assert resp.json()["error"] == "graphic_subtitle"
    assert "图形字幕" in resp.json()["message"]


def test_embedded_subtitle_ffmpeg_missing_501(
        ms_runtime, tmp_path, monkeypatch):
    runtime = ms_runtime
    client = _client(runtime)
    lib_id = _library(runtime)
    local_file = tmp_path / "local.mkv"
    local_file.write_bytes(b"\x00" * 1024)
    movie_id = _movie(
        runtime, lib_id, "无ffmpeg片", 511, str(local_file),
        str(local_file))
    _set_local_streams(runtime, movie_id)
    monkeypatch.setattr(media_web, "_ffmpeg_path", lambda: None)
    resp = client.get(
        f"/media/api/items/{movie_id}/embedded-subtitles/2"
        f"?media_source_id={movie_id}")
    assert resp.status_code == 501
    assert resp.json()["error"] == "ffmpeg_not_available"
    assert "ffmpeg" in resp.json()["message"]
