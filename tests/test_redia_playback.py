"""播放解析：STRM 直链 / 本地代理 / 失败回退 / http STRM / UA 策略。"""

from __future__ import annotations

from tests.redia_helpers import FakeDrive
from tests.redia_helpers import db, emby_server, make_resolver, settings  # noqa: F401


def _item(path, media_sources=None):
    return {
        "Name": "测试电影",
        "Path": path,
        "MediaSources": media_sources if media_sources is not None else [{"Id": "ms1", "Path": path}],
    }


def _write_strm(tmp_path, content, name="x.strm"):
    strm = tmp_path / name
    strm.write_text(content, encoding="utf-8")
    return str(strm)


async def test_strm_redirects_to_drive_url(make_resolver, emby_server, tmp_path):
    strm = _write_strm(tmp_path, "/CloudNAS/115open/媒体/电影/x.mkv")
    drive = FakeDrive(files={"媒体/电影/x.mkv": "https://cdn115.example/x.mkv?t=9999999999"})
    resolver = make_resolver(_item(strm), {"115": drive})
    decision = await resolver.resolve(emby_server, "42", "", "PlayerUA/1.0")
    assert decision.action == "redirect"
    assert decision.url == "https://cdn115.example/x.mkv?t=9999999999"
    assert decision.drive == "115"
    assert decision.cloud_path == "媒体/电影/x.mkv"
    assert drive.last_ua == "PlayerUA/1.0"


async def test_second_play_hits_cache(make_resolver, emby_server, tmp_path):
    strm = _write_strm(tmp_path, "/CloudNAS/115open/媒体/x.mkv")
    drive = FakeDrive(files={"媒体/x.mkv": "https://cdn/x"})
    resolver = make_resolver(_item(strm), {"115": drive})
    first = await resolver.resolve(emby_server, "42", "", "UA")
    second = await resolver.resolve(emby_server, "42", "", "UA")
    assert first.cache_hit is False
    assert second.cache_hit is True
    assert drive.url_calls == 1


async def test_local_file_proxies(make_resolver, emby_server):
    resolver = make_resolver(_item("/media/local/x.mkv"), {"115": FakeDrive()})
    decision = await resolver.resolve(emby_server, "42", "", "UA")
    assert decision.action == "proxy"


async def test_http_strm_redirects_directly(make_resolver, emby_server, tmp_path):
    strm = _write_strm(tmp_path, "https://example.com/stream/x.mkv")
    resolver = make_resolver(_item(strm), {"115": FakeDrive()})
    decision = await resolver.resolve(emby_server, "42", "", "UA")
    assert decision.action == "redirect"
    assert decision.url == "https://example.com/stream/x.mkv"
    assert decision.drive == "http"


async def test_unmapped_strm_proxies(make_resolver, emby_server, tmp_path):
    strm = _write_strm(tmp_path, "/somewhere/else/x.mkv")
    resolver = make_resolver(_item(strm), {"115": FakeDrive()})
    decision = await resolver.resolve(emby_server, "42", "", "UA")
    assert decision.action == "proxy"


async def test_drive_failure_marks_failed(make_resolver, emby_server, tmp_path):
    strm = _write_strm(tmp_path, "/CloudNAS/光鸭云盘/media/x.mkv")
    drive = FakeDrive(name="guangya", fail=True)
    resolver = make_resolver(_item(strm), {"guangya": drive})
    decision = await resolver.resolve(emby_server, "42", "", "UA")
    assert decision.action == "failed"
    assert decision.drive == "guangya"
    assert "模拟直链失败" in decision.error


async def test_missing_drive_marks_failed(make_resolver, emby_server, tmp_path):
    strm = _write_strm(tmp_path, "/CloudNAS/115open/媒体/x.mkv")
    resolver = make_resolver(_item(strm), {})
    decision = await resolver.resolve(emby_server, "42", "", "UA")
    assert decision.action == "failed"


async def test_media_source_id_selection(make_resolver, emby_server, tmp_path):
    strm = _write_strm(tmp_path, "/CloudNAS/115open/媒体/x.mkv")
    item = _item("/media/local/other.mkv", media_sources=[
        {"Id": "ms-local", "Path": "/media/local/other.mkv"},
        {"Id": "ms-strm", "Path": strm},
    ])
    drive = FakeDrive(files={"媒体/x.mkv": "https://cdn/x"})
    resolver = make_resolver(item, {"115": drive})
    decision = await resolver.resolve(emby_server, "42", "ms-strm", "UA")
    assert decision.action == "redirect"
    decision2 = await resolver.resolve(emby_server, "42", "ms-local", "UA")
    assert decision2.action == "proxy"


async def test_fixed_ua_strategy(make_resolver, emby_server, tmp_path, settings):
    settings.set("ua_strategy", "fixed")
    settings.set("ua_fixed", "FixedUA/9.9")
    strm = _write_strm(tmp_path, "/CloudNAS/115open/媒体/x.mkv")
    drive = FakeDrive(files={"媒体/x.mkv": "https://cdn/x"})
    resolver = make_resolver(_item(strm), {"115": drive})
    await resolver.resolve(emby_server, "42", "", "PlayerUA/1.0")
    assert drive.last_ua == "FixedUA/9.9"
