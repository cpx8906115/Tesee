"""STRM 读取与路径映射。"""

from __future__ import annotations

from app.redia.strm import (
    default_mappings,
    is_http_url,
    is_strm_path,
    map_source_path,
    parse_mappings,
    read_strm_source,
)


def test_parse_and_map_115():
    rules = parse_mappings(default_mappings())
    mapped = map_source_path("/media/115/媒体/电影/x.mkv", rules)
    assert mapped is not None
    assert mapped.drive == "115"
    assert mapped.cloud_path == "媒体/电影/x.mkv"


def test_map_guangya():
    rules = parse_mappings(default_mappings())
    mapped = map_source_path("/media/guangya/media/电视剧/y.mkv", rules)
    assert mapped is not None
    assert mapped.drive == "guangya"
    assert mapped.cloud_path == "media/电视剧/y.mkv"


def test_map_with_to_prefix():
    rules = parse_mappings([{"from": "/media/115/", "to": "115/", "drive": "115"}])
    mapped = map_source_path("/media/115/媒体/x.mkv", rules)
    assert mapped.cloud_path == "115/媒体/x.mkv"


def test_map_longest_prefix_wins():
    rules = parse_mappings([
        {"from": "/media/", "to": "", "drive": "guangya"},
        {"from": "/media/115/", "to": "", "drive": "115"},
    ])
    mapped = map_source_path("/media/115/a.mkv", rules)
    assert mapped.drive == "115"


def test_map_no_hit_and_invalid_rules():
    rules = parse_mappings('[{"from": "/x/", "drive": "bogus"}, {"drive": "115"}]')
    assert rules == []
    assert map_source_path("/media/115/a.mkv", rules) is None
    assert map_source_path("", parse_mappings(default_mappings())) is None
    assert parse_mappings("not json") == []
    assert parse_mappings(None) == []


def test_read_strm_source(tmp_path):
    strm = tmp_path / "x.strm"
    strm.write_text("\n/media/115/媒体/x.mkv\n", encoding="utf-8")
    assert read_strm_source(str(strm)) == "/media/115/媒体/x.mkv"
    assert read_strm_source(str(tmp_path / "missing.strm")) == ""


def test_is_strm_and_http():
    assert is_strm_path("/media/x.STRM")
    assert not is_strm_path("/media/x.mkv")
    assert is_http_url("https://example.com/x.mkv")
    assert not is_http_url("/media/x.mkv")
