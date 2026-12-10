"""播放直链缓存：命中/过期/TTL 取小/并发合并/错误传播（MyRedia 移植）。"""

from __future__ import annotations

import asyncio
import time

import pytest

from app.redia.cache import DirectUrlCache, cache_key
from app.redia.drives.base import DirectUrl, DriveError
from tests.redia_helpers import db  # noqa: F401


@pytest.fixture()
def cache(db):
    return DirectUrlCache(db, default_expire=1800)


def test_set_get_and_key_includes_ua(cache):
    cache.set("115", "媒体/x.mkv", "UA-A", DirectUrl(url="https://cdn/x", ttl_seconds=600))
    assert cache.get("115", "媒体/x.mkv", "UA-A") == "https://cdn/x"
    assert cache.get("115", "媒体/x.mkv", "UA-B") is None
    assert cache_key("115", "媒体/x.mkv", "UA-A") != cache_key("115", "媒体/x.mkv", "UA-B")


def test_ttl_takes_min_of_drive_and_default(cache, db):
    cache.set("115", "a.mkv", "UA", DirectUrl(url="https://cdn/a", ttl_seconds=60))
    row = db.redia_cache_get(cache_key("115", "a.mkv", "UA"))
    assert 0 < float(row["expires_at"]) - time.time() <= 60
    cache.set("115", "b.mkv", "UA", DirectUrl(url="https://cdn/b", ttl_seconds=99999))
    row = db.redia_cache_get(cache_key("115", "b.mkv", "UA"))
    assert float(row["expires_at"]) - time.time() <= 1800


def test_expired_entry_misses(cache, db):
    cache.set("115", "a.mkv", "UA", DirectUrl(url="https://cdn/a", ttl_seconds=10))
    db.execute("UPDATE redia_url_cache SET expires_at=? WHERE cache_key=?",
               (time.time() - 1, cache_key("115", "a.mkv", "UA")))
    assert cache.get("115", "a.mkv", "UA") is None


async def test_get_or_fetch_coalesces_concurrent(cache):
    calls = 0

    async def fetch():
        nonlocal calls
        calls += 1
        await asyncio.sleep(0.05)
        return DirectUrl(url="https://cdn/x", ttl_seconds=600)

    results = await asyncio.gather(*[
        cache.get_or_fetch("115", "媒体/x.mkv", "UA", fetch) for _ in range(5)
    ])
    assert calls == 1
    assert all(url == "https://cdn/x" for url, _ in results)
    # 第二轮命中缓存，不再 fetch
    url, hit = await cache.get_or_fetch("115", "媒体/x.mkv", "UA", fetch)
    assert hit is True
    assert calls == 1


async def test_get_or_fetch_error_propagates_and_not_cached(cache):
    calls = 0

    async def fetch():
        nonlocal calls
        calls += 1
        raise DriveError("boom", kind="invalid")

    with pytest.raises(DriveError):
        await cache.get_or_fetch("115", "x.mkv", "UA", fetch)
    assert cache.get("115", "x.mkv", "UA") is None
    with pytest.raises(DriveError):
        await cache.get_or_fetch("115", "x.mkv", "UA", fetch)
    assert calls == 2
