"""真实媒体信息测试：文件名兜底解析、ffprobe 转换、Emby 流导入、
DTO 真实流优先与字幕索引、回填跳过/失败重试、API 顶层 MediaStreams。"""

from __future__ import annotations

import asyncio
import sqlite3
import uuid
from datetime import datetime, timedelta, timezone

import pytest
from fastapi.testclient import TestClient

from app.mediaserver.dto import item_dto, media_source
from app.mediaserver.emby_api import make_emby_app
from app.mediaserver.emby_import import import_media_streams
from app.mediaserver.media_streams import (
    parse_filename_streams,
    streams_from_ffprobe,
)
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
    scan_sample_libraries,
)


def _video(streams):
    return next(s for s in streams if s["Type"] == "Video")


def _audio(streams):
    return next(s for s in streams if s["Type"] == "Audio")


# -- 文件名兜底解析 ---------------------------------------------------------

@pytest.mark.parametrize("name,width,height,codec,audio,channels", [
    ("Movie.2160p.WEB-DL.x265.DTS.mkv", 3840, 2160, "hevc", "dts", None),
    ("Movie.1080p.BluRay.x264.AAC.5.1.mkv", 1920, 1080, "h264", "aac", 6),
    ("Movie.4K.HEVC.TrueHD.7.1.mkv", 3840, 2160, "hevc", "truehd", 8),
    ("Movie.720p.AV1.EAC3.mkv", 1280, 720, "av1", "eac3", None),
    ("Movie.1920x1080.x265.mkv", 1920, 1080, "hevc", "aac", None),
])
def test_filename_parse_matrix(name, width, height, codec, audio, channels):
    streams = parse_filename_streams(
        {"source_path": f"/CloudNAS/电影/{name}", "path": ""})
    video, sound = _video(streams), _audio(streams)
    assert (video["Width"], video["Height"]) == (width, height)
    assert video["Codec"] == codec
    assert sound["Codec"] == audio
    if channels:
        assert sound["Channels"] == channels
    assert video["DisplayTitle"]


def test_filename_parse_hdr_and_placeholder():
    streams = parse_filename_streams(
        {"source_path": "x/Movie.2160p.HDR10+.DV.x265.mkv"})
    video = _video(streams)
    assert video["VideoRangeType"] == "DolbyVision"
    assert "HDR" in video["DisplayTitle"] or "Dolby" in video["DisplayTitle"]

    plain = parse_filename_streams({"source_path": "x/Movie.mkv"})
    assert _video(plain)["Codec"] == "h264"
    assert _audio(plain)["Codec"] == "aac"
    assert "Width" not in _video(plain)


# -- ffprobe 转换 -----------------------------------------------------------

def test_streams_from_ffprobe_conversion():
    payload = {
        "streams": [
            {"index": 0, "codec_type": "video", "codec_name": "hevc",
             "width": 3840, "height": 2160, "bit_rate": "40000000",
             "profile": "Main 10", "level": 153, "pix_fmt": "yuv420p10le",
             "color_transfer": "smpte2084", "r_frame_rate": "24000/1001",
             "display_aspect_ratio": "16:9",
             "disposition": {"default": 1, "forced": 0}},
            {"index": 1, "codec_type": "audio", "codec_name": "dts",
             "channels": 6, "channel_layout": "5.1(side)",
             "sample_rate": "48000", "bit_rate": "1509000",
             "tags": {"language": "chi", "title": "国语"},
             "disposition": {"default": 1}},
            {"index": 2, "codec_type": "subtitle", "codec_name": "subrip",
             "tags": {"language": "eng"}, "disposition": {"forced": 1}},
            {"index": 3, "codec_type": "video", "codec_name": "mjpeg",
             "disposition": {"attached_pic": 1}},
        ],
        "format": {"format_name": "matroska,webm", "duration": "5400.5",
                   "size": "28000000000", "bit_rate": "41480000"},
    }
    media = streams_from_ffprobe(payload)
    assert media["container"] == "mkv"
    assert media["size_bytes"] == 28000000000
    assert media["bitrate"] == 41480000
    assert media["duration_ticks"] == int(5400.5 * 10_000_000)
    assert [s["Type"] for s in media["streams"]] == [
        "Video", "Audio", "Subtitle"]  # 封面流被跳过
    video = _video(media["streams"])
    assert video["VideoRangeType"] == "HDR10"
    assert video["BitDepth"] == 10
    assert video["AverageFrameRate"] == pytest.approx(23.976, abs=0.01)
    sound = _audio(media["streams"])
    assert sound["Channels"] == 6 and sound["SampleRate"] == 48000
    assert sound["Language"] == "chi"
    sub = media["streams"][2]
    assert sub["IsForced"] is True and sub["Index"] == 2


# -- DTO 真实流 --------------------------------------------------------------

REAL_STREAMS = [
    {"Type": "Video", "Codec": "hevc", "Index": 0, "Width": 3840,
     "Height": 2160, "BitRate": 40_000_000, "IsDefault": True},
    {"Type": "Audio", "Codec": "dts", "Index": 1, "Channels": 6,
     "Language": "chi", "IsDefault": True},
    {"Type": "Subtitle", "Codec": "subrip", "Index": 2, "Language": "eng",
     "IsDefault": False, "IsExternal": False},
]


def _item(**overrides):
    item = {
        "id": 7, "type": "movie", "name": "真实流电影", "year": 2024,
        "path": "/media/电影/真实流电影.strm",
        "source_path": "/CloudNAS/电影/真实流电影.1080p.x264.mkv",
        "runtime_ticks": 5400 * 10_000_000, "file_size": 0,
        "genres_json": "[]", "added_at": "2026-12-01T00:00:00+00:00",
    }
    item.update(overrides)
    return item


def test_media_source_prefers_real_streams_and_sizes():
    info = {"streams": REAL_STREAMS, "size_bytes": 27_000_000_000,
            "container": "mkv", "bitrate": 40_000_000}
    source = media_source(_item(), "tok", [], info)
    assert source["Container"] == "mkv"
    assert source["Size"] == 27_000_000_000
    assert source["Bitrate"] == 40_000_000
    assert [s["Codec"] for s in source["MediaStreams"]] == [
        "hevc", "dts", "subrip"]
    assert _video(source["MediaStreams"])["Width"] == 3840


def test_media_source_fallback_and_bitrate_from_size():
    source = media_source(_item(file_size=5_400_000_000), "tok", [], None)
    video = _video(source["MediaStreams"])
    assert video["Codec"] == "h264" and video["Width"] == 1920
    assert source["Size"] == 5_400_000_000
    assert source["Bitrate"] == 8_000_000  # Size*8/5400s


def test_external_subtitle_index_after_real_streams():
    subtitles = [{"id": 1, "path": "/media/电影/真实流电影.zh.srt",
                  "language": "zh", "codec": "srt", "title": ""}]
    info = {"streams": REAL_STREAMS, "size_bytes": None,
            "container": "mkv", "bitrate": None}
    source = media_source(_item(), "tok", subtitles, info)
    indexes = [s["Index"] for s in source["MediaStreams"]]
    assert len(indexes) == len(set(indexes))  # 无冲突
    external = [s for s in source["MediaStreams"]
                if s["Type"] == "Subtitle" and s["IsExternal"]]
    assert len(external) == 1 and external[0]["Index"] == 3
    assert "/Subtitles/3/Stream.srt" in external[0]["DeliveryUrl"]


def test_external_subtitle_reuses_emby_external_stream():
    """Emby 外挂字幕流与 ms_subtitles 同路径：复用 Index 不重复追加。"""
    streams = REAL_STREAMS + [
        {"Type": "Subtitle", "Codec": "srt", "Index": 3,
         "Language": "chi", "IsExternal": True,
         "Path": "/media/电影/真实流电影.zh.srt"}]
    subtitles = [{"id": 1, "path": "/media/电影/真实流电影.zh.srt",
                  "language": "zh", "codec": "srt", "title": ""}]
    info = {"streams": streams, "size_bytes": None,
            "container": "mkv", "bitrate": None}
    source = media_source(_item(), "tok", subtitles, info)
    subs = [s for s in source["MediaStreams"] if s["Type"] == "Subtitle"]
    assert len(subs) == 2  # 内嵌 eng + 外挂 zh，未重复
    external = [s for s in subs if s["IsExternal"]][0]
    assert external["Index"] == 3
    assert "/Subtitles/3/Stream.srt" in external["DeliveryUrl"]


def test_item_dto_top_level_media_streams():
    info = {"streams": REAL_STREAMS, "size_bytes": 100,
            "container": "mkv", "bitrate": 5000}
    dto = item_dto(_item(), "server", include_media_sources=True,
                   media_info=info)
    assert dto["MediaStreams"] == dto["MediaSources"][0]["MediaStreams"]
    listed = item_dto(_item(), "server", include_media_streams=True,
                      media_info=info)
    assert listed["MediaStreams"][0]["Codec"] == "hevc"
    assert "MediaSources" not in listed


# -- DB 存储与回填候选 --------------------------------------------------------

def _add_movie(db, name="流电影", emby_id=""):
    lib_id = db.ms_create_library(
        {"name": "电影", "path": "/media/电影", "lib_type": "movies"})
    item_id = db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "name": name,
        "path": f"/media/电影/{name}.strm",
        "source_path": f"/CloudNAS/电影/{name}.mkv",
        "emby_id": emby_id, "runtime_ticks": 3600 * 10_000_000,
    })
    return int(item_id)


def test_db_streams_roundtrip_and_missing(ms_db):
    item_id = _add_movie(ms_db)
    other_id = _add_movie(ms_db, "另一部")
    missing = ms_db.ms_items_missing_streams(limit=10)
    assert {int(r["id"]) for r in missing} == {item_id, other_id}

    ms_db.ms_set_media_streams(
        item_id, REAL_STREAMS, size_bytes=123, container="mkv",
        bitrate=456, source="emby")
    info = ms_db.ms_get_media_streams(item_id)
    assert info["streams"] == REAL_STREAMS
    assert info["size_bytes"] == 123 and info["container"] == "mkv"
    assert info["bitrate"] == 456 and info["source"] == "emby"
    missing = ms_db.ms_items_missing_streams(limit=10)
    assert [int(r["id"]) for r in missing] == [other_id]

    # 探测失败标记：7 天内不再进回填候选，过期后重试
    ms_db.ms_mark_media_streams_probe_failed(other_id)
    assert ms_db.ms_items_missing_streams(limit=10) == []
    stale = (datetime.now(timezone.utc) - timedelta(days=8)).isoformat()
    ms_db.ms_set_media_streams(
        other_id, [], probed_at=stale, source="ffprobe")
    missing = ms_db.ms_items_missing_streams(limit=10)
    assert [int(r["id"]) for r in missing] == [other_id]

    stats = ms_db.ms_media_streams_stats()
    assert stats["with_streams"] == 1 and stats["playable"] == 2


# -- Emby 流导入 --------------------------------------------------------------

MOVIE_GUID = "11111111-2222-3333-4444-555555555555"


def _make_emby_db(tmp_path):
    path = tmp_path / "library.db"
    conn = sqlite3.connect(path)
    conn.executescript(
        """
        CREATE TABLE MediaItems (
            Id INTEGER PRIMARY KEY, guid BLOB, Size INTEGER,
            Container TEXT, RunTimeTicks INTEGER, Path TEXT);
        CREATE TABLE MediaStreams2 (
            ItemId INTEGER, StreamIndex INTEGER, StreamType INTEGER,
            Codec TEXT, Language TEXT, ChannelLayout TEXT, Profile TEXT,
            AspectRatio TEXT, BitRate INTEGER, Channels INTEGER,
            SampleRate INTEGER, IsDefault INTEGER, IsForced INTEGER,
            IsExternal INTEGER, Height INTEGER, Width INTEGER,
            AverageFrameRate REAL, BitDepth INTEGER, Title TEXT, Path TEXT);
        """
    )
    conn.execute(
        "INSERT INTO MediaItems VALUES (?,?,?,?,?,?)",
        (100, uuid.UUID(MOVIE_GUID).bytes_le, 5_400_000_000, "mkv",
         5400 * 10_000_000, "/media/电影/流电影.mkv"))
    conn.execute(
        "INSERT INTO MediaItems VALUES (?,?,?,?,?,?)",
        (101, None, 999, "mp4", 100 * 10_000_000, "/media/电影/未匹配.mp4"))
    conn.executemany(
        "INSERT INTO MediaStreams2 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)",
        [
            (100, 0, 2, "HEVC", None, None, "Main 10", "16:9",
             8_000_000, None, None, 1, 0, 0, 2160, 3840, 23.976, 10,
             None, None),
            (100, 1, 1, "DTS", "chi", "5.1", None, None,
             1_509_000, 6, 48000, 1, 0, 0, None, None, None, None,
             "国语", None),
            (100, 2, 3, "subrip", "eng", None, None, None,
             None, None, None, 0, 1, 0, None, None, None, None,
             None, None),
            (101, 0, 2, "h264", None, None, None, None,
             1_000_000, None, None, 1, 0, 0, 720, 1280, 25.0, 8,
             None, None),
        ])
    conn.commit()
    conn.close()
    return path


def test_import_media_streams(ms_db, tmp_path):
    item_id = _add_movie(ms_db, emby_id=MOVIE_GUID.replace("-", ""))
    emby_db = _make_emby_db(tmp_path)
    report = import_media_streams(ms_db, str(emby_db))
    assert report["matched_items"] == 1
    assert report["imported_items"] == 1
    assert report["streams"] == 3
    assert report["skipped_unmatched_items"] == 1

    info = ms_db.ms_get_media_streams(item_id)
    assert info["size_bytes"] == 5_400_000_000
    assert info["container"] == "mkv"
    assert info["bitrate"] == 8_000_000  # Size*8/5400s
    assert info["source"] == "emby"
    video, audio, sub = info["streams"]
    assert video["Type"] == "Video" and video["Codec"] == "hevc"
    assert video["Width"] == 3840 and video["BitDepth"] == 10
    assert video["Profile"] == "Main 10"
    assert audio["Type"] == "Audio" and audio["Channels"] == 6
    assert audio["ChannelLayout"] == "5.1" and audio["Title"] == "国语"
    assert sub["Type"] == "Subtitle" and sub["IsForced"] is True

    # 幂等重跑
    again = import_media_streams(ms_db, str(emby_db))
    assert again["imported_items"] == 1
    assert ms_db.ms_get_media_streams(item_id)["streams"] == info["streams"]


# -- 回填与懒探测 --------------------------------------------------------------

def test_backfill_probes_missing_and_skips_done(ms_runtime, monkeypatch):
    db = ms_runtime.db
    item_id = _add_movie(db)
    done_id = _add_movie(db, "已探测")
    db.ms_set_media_streams(done_id, REAL_STREAMS, source="emby")
    ms_runtime.media_probe_backfill_interval_sec = 0
    # CI 环境可能没有 ffprobe 二进制、负载也不可控：探测已 mock，
    # 固定 ffprobe_path 与负载读数，避免环境门控把本轮整轮跳过
    ms_runtime.ffprobe_path = "/usr/bin/ffprobe"
    monkeypatch.setattr("app.mediaserver.runtime._loadavg1", lambda: 0.0)

    async def fake_ffprobe_media(target):
        return {"streams": REAL_STREAMS, "size_bytes": 999,
                "container": "mkv", "bitrate": 1234,
                "duration_ticks": 3600 * 10_000_000}

    async def fake_target(item):
        return "https://example.com/movie.mkv"

    ms_runtime._ffprobe_media = fake_ffprobe_media
    ms_runtime._probe_target = fake_target
    result = asyncio.run(ms_runtime.run_media_probe_backfill_once())
    assert result["processed"] == 1 and result["probed"] == 1
    info = db.ms_get_media_streams(item_id)
    assert info["source"] == "ffprobe" and info["size_bytes"] == 999

    # 全部已探测：不再处理
    result = asyncio.run(ms_runtime.run_media_probe_backfill_once())
    assert result["processed"] == 0

    # 失败标记后 7 天内回填跳过
    failed_id = _add_movie(db, "探测失败")

    async def failing_media(target):
        return None

    ms_runtime._ffprobe_media = failing_media
    result = asyncio.run(ms_runtime.run_media_probe_backfill_once())
    assert result["processed"] == 1 and result["failed"] == 1
    result = asyncio.run(ms_runtime.run_media_probe_backfill_once())
    assert result["processed"] == 0
    assert db.ms_get_media_streams(failed_id)["streams"] == []


def test_maybe_probe_media_streams_due_logic(ms_runtime):
    item_id = _add_movie(ms_runtime.db)
    item = ms_runtime.db.ms_get_item(item_id)
    ms_runtime.ffprobe_path = "/bin/ffprobe"

    async def _check():
        first = ms_runtime.maybe_probe_media_streams(item)
        ms_runtime.db.ms_set_media_streams(
            item_id, REAL_STREAMS, source="emby")
        second = ms_runtime.maybe_probe_media_streams(item)
        return first, second

    first, second = asyncio.run(_check())
    assert first is True and second is False


# -- API 集成 -----------------------------------------------------------------

@pytest.fixture()
def emby(ms_runtime, tmp_path):
    scan_sample_libraries(ms_runtime, tmp_path)
    admin = ms_runtime.db.ms_create_user({
        "name": "davide", "password": "secret123", "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, ms_runtime, admin


def _auth(client):
    resp = client.post("/Users/AuthenticateByName",
                       json={"Username": "davide", "Pw": "secret123"})
    assert resp.status_code == 200, resp.text
    return resp.json()["AccessToken"]


def test_api_detail_and_playback_info_real_streams(emby):
    client, runtime, admin = emby
    token = _auth(client)
    headers = {"X-Emby-Token": token}
    items, _ = runtime.db.ms_query_items(recursive=True, search="测试电影")
    movie_id = int(items[0]["id"])
    runtime.db.ms_set_media_streams(
        movie_id, REAL_STREAMS, size_bytes=27_000_000_000,
        container="mkv", bitrate=40_000_000, source="emby")

    detail = client.get(f"/Users/{admin}/Items/{movie_id}",
                        headers=headers).json()
    assert detail["MediaStreams"][0]["Codec"] == "hevc"
    assert detail["MediaSources"][0]["Size"] == 27_000_000_000
    assert detail["MediaSources"][0]["Bitrate"] == 40_000_000

    info = client.post(f"/Items/{movie_id}/PlaybackInfo",
                       headers=headers, json={}).json()
    source = info["MediaSources"][0]
    assert [s["Codec"] for s in source["MediaStreams"]][:2] == ["hevc", "dts"]
    # 外挂字幕（样本树 zh.srt）Index 在真实流之后
    external = [s for s in source["MediaStreams"]
                if s["Type"] == "Subtitle" and s["IsExternal"]]
    assert external and external[0]["Index"] == 3
    sub_resp = client.get(
        f"/Videos/{movie_id}/{movie_id}/Subtitles/3/Stream.srt", headers=headers)
    assert sub_resp.status_code == 200
    assert "你好" in sub_resp.text

    # 列表带 Fields=MediaStreams 时顶层给出真实流
    listed = client.get(
        f"/Users/{admin}/Items?Ids={movie_id}&Fields=MediaStreams",
        headers=headers).json()
    assert listed["Items"][0]["MediaStreams"][0]["Codec"] == "hevc"
