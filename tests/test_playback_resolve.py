"""播放解析：STRM 直链 / 本地回退 / 失败标记 / http STRM / UA 策略。"""

from __future__ import annotations

from app.playback.resolve import effective_ua, resolve_source_direct_url
from tests.playback_helpers import FakeDrive
from tests.playback_helpers import db, make_cache, mappings, settings  # noqa: F401


async def test_strm_redirects_to_drive_url(make_cache, mappings):
    drive = FakeDrive(files={"媒体/电影/x.mkv": "https://cdn115.example/x.mkv?t=9999999999"})
    decision = await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/电影/x.mkv", mappings, "PlayerUA/1.0",
        item_name="测试电影", cache=make_cache(), drives={"115": drive})
    assert decision.action == "redirect"
    assert decision.url == "https://cdn115.example/x.mkv?t=9999999999"
    assert decision.drive == "115"
    assert decision.cloud_path == "媒体/电影/x.mkv"
    assert drive.last_ua == "PlayerUA/1.0"


async def test_second_play_hits_cache(make_cache, mappings):
    drive = FakeDrive(files={"媒体/x.mkv": "https://cdn/x"})
    cache = make_cache()
    first = await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/x.mkv", mappings, "UA",
        cache=cache, drives={"115": drive})
    second = await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/x.mkv", mappings, "UA",
        cache=cache, drives={"115": drive})
    assert first.cache_hit is False
    assert second.cache_hit is True
    assert drive.url_calls == 1


async def test_local_file_proxies(make_cache, mappings):
    decision = await resolve_source_direct_url(
        "/media/local/x.mkv", mappings, "UA",
        cache=make_cache(), drives={"115": FakeDrive()})
    assert decision.action == "proxy"


async def test_http_strm_redirects_directly(make_cache, mappings):
    decision = await resolve_source_direct_url(
        "https://example.com/stream/x.mkv", mappings, "UA",
        cache=make_cache(), drives={"115": FakeDrive()})
    assert decision.action == "redirect"
    assert decision.url == "https://example.com/stream/x.mkv"
    assert decision.drive == "http"


async def test_unmapped_strm_proxies(make_cache, mappings):
    decision = await resolve_source_direct_url(
        "/somewhere/else/x.mkv", mappings, "UA",
        cache=make_cache(), drives={"115": FakeDrive()})
    assert decision.action == "proxy"


async def test_drive_failure_marks_failed(make_cache, mappings):
    drive = FakeDrive(name="guangya", fail=True)
    decision = await resolve_source_direct_url(
        "/CloudNAS/光鸭云盘/media/x.mkv", mappings, "UA",
        cache=make_cache(), drives={"guangya": drive})
    assert decision.action == "failed"
    assert decision.drive == "guangya"
    assert "模拟直链失败" in decision.error


async def test_missing_drive_marks_failed(make_cache, mappings):
    decision = await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/x.mkv", mappings, "UA",
        cache=make_cache(), drives={})
    assert decision.action == "failed"


async def test_fixed_ua_strategy(make_cache, mappings, settings):
    settings.set("ua_strategy", "fixed")
    settings.set("ua_fixed", "FixedUA/9.9")
    drive = FakeDrive(files={"媒体/x.mkv": "https://cdn/x"})
    ua = effective_ua(settings, "PlayerUA/1.0")
    assert ua == "FixedUA/9.9"
    await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/x.mkv", mappings, ua,
        cache=make_cache(), drives={"115": drive})
    assert drive.last_ua == "FixedUA/9.9"
    # client 策略透传客户端 UA
    settings.set("ua_strategy", "client")
    assert effective_ua(settings, "PlayerUA/1.0") == "PlayerUA/1.0"
