"""第三轮优化 C/D 定向测试：直链缓存命中与自动解锁闭环断点修复。

C：光鸭键去 UA 化、预热合并计数、L1 落库窗口、TTL 续命探针、
cache_hit 落库。D：标题年份/续作序号硬否决、光鸭云添加
created 误判失败。
"""

from __future__ import annotations

import asyncio
import time

import pytest

from app.playback.cache import DirectUrlCache, cache_key
from app.playback.drives.base import DirectUrl
from tests.playback_helpers import db  # noqa: F401


@pytest.fixture()
def cache(db):
    return DirectUrlCache(db, default_expire=86400)


# ---------------------------------------------------------------- C: 缓存键

def test_guangya_key_ua_free_115_key_ua_bound(cache):
    assert cache_key("guangya", "id:1", "SenPlayer/6.4.1") == \
        cache_key("guangya", "id:1", "Mozilla/5.0")
    assert cache_key("115", "pc:1", "UA-A") != cache_key("115", "pc:1", "UA-B")


async def test_guangya_prefetch_hit_across_ua(cache):
    """预热用浏览器 UA 写入，播放器 UA 播放应同键命中（光鸭）。"""
    calls = 0

    async def fetch():
        nonlocal calls
        calls += 1
        return DirectUrl(url="https://cdn/gy", ttl_seconds=600)

    url, hit = await cache.get_or_fetch(
        "guangya", "id:42", "Mozilla/5.0", fetch, prefetch=True)
    assert (url, hit) == ("https://cdn/gy", False)
    cache.mark_prefetched("guangya", "id:42", "Mozilla/5.0")
    url, hit = await cache.get_or_fetch(
        "guangya", "id:42", "SenPlayer/6.4.1", fetch)
    assert hit is True
    assert calls == 1
    assert cache.consume_prefetched("guangya", "id:42", "SenPlayer/6.4.1")


async def test_stream_joining_prefetch_counts_as_hit(cache):
    """stream 合并进预热在途取链时记命中且可消费预热标记。"""
    started = asyncio.Event()

    async def fetch():
        started.set()
        await asyncio.sleep(0.1)
        return DirectUrl(url="https://cdn/x", ttl_seconds=600)

    prefetch_task = asyncio.ensure_future(cache.get_or_fetch(
        "115", "媒体/x.mkv", "UA", fetch, prefetch=True))
    await started.wait()
    url, hit = await cache.get_or_fetch("115", "媒体/x.mkv", "UA", fetch)
    assert url == "https://cdn/x"
    assert hit is True
    assert cache.consume_prefetched("115", "媒体/x.mkv", "UA")
    await prefetch_task


async def test_l1_covers_store_window_but_db_expiry_wins(cache, db):
    async def fetch():
        return DirectUrl(url="https://cdn/y", ttl_seconds=600)

    await cache.get_or_fetch("115", "y.mkv", "UA", fetch)
    await asyncio.sleep(0.05)  # 等后台落库
    # 落库行被清（如管理页清理）后 L1 仍服务本进程请求
    db.url_cache_delete(cache_key("115", "y.mkv", "UA"))
    assert cache.get("115", "y.mkv", "UA") == "https://cdn/y"
    # DB 行过期则以 DB 为准失效（L1 同步清除）
    cache.set("115", "y.mkv", "UA", DirectUrl(url="https://cdn/y", ttl_seconds=600))
    db.execute("UPDATE url_cache SET expires_at=? WHERE cache_key=?",
               (time.time() - 1, cache_key("115", "y.mkv", "UA")))
    assert cache.get("115", "y.mkv", "UA") is None


def test_ttl_remaining_and_expire_entry(cache):
    cache.set("guangya", "id:7", "UA", DirectUrl(url="https://cdn/z", ttl_seconds=600))
    remaining = cache.ttl_remaining("guangya", "id:7", "OtherUA")
    assert remaining is not None and 0 < remaining <= 600
    cache.expire_entry("guangya", "id:7", "UA")
    assert cache.ttl_remaining("guangya", "id:7", "UA") is None
    assert cache.get("guangya", "id:7", "UA") is None


async def test_prefetch_refresh_renews_short_ttl(db, tmp_path):
    """光鸭短 TTL：续命循环应在过期前重新预取并保持标记。"""
    from app.config import SettingsStore
    from app.crypto import CredentialCipher
    from app.mediaserver.runtime import MediaServerRuntime

    settings = SettingsStore(db, CredentialCipher(tmp_path))
    settings.seed_defaults()
    runtime = MediaServerRuntime(db, settings, tmp_path)
    cache = DirectUrlCache(db, default_expire=86400)
    runtime._own_cache = cache
    runtime._own_drives = {}
    item = {"id": 99, "type": "episode", "name": "E2"}
    calls = 0

    async def fake_prefetch_one(it, ua, priority=0):
        nonlocal calls
        calls += 1
        cache.set("guangya", "id:99", ua,
                  DirectUrl(url="https://cdn/e2", ttl_seconds=0.4))
        cache.mark_prefetched("guangya", "id:99", ua)
        return "guangya", "id:99"

    runtime._prefetch_one = fake_prefetch_one  # type: ignore[method-assign]
    await fake_prefetch_one(item, "UA")
    task = asyncio.ensure_future(
        runtime._prefetch_refresh_loop(item, "UA", "guangya", "id:99"))
    await asyncio.sleep(1.4)
    # 已被播放消费后循环应自行退出
    assert cache.consume_prefetched("guangya", "id:99", "UA")
    await asyncio.wait_for(task, timeout=3)
    assert calls >= 2  # 至少续命一次


def test_play_record_cache_hit_roundtrip(db):
    db.add_play_record(
        item_id="1", item_name="x", result="redirect", drive="guangya",
        duration_ms=3, prefetch_hit=1, cache_hit=1)
    row = db.query_one(
        "SELECT prefetch_hit, cache_hit FROM play_records ORDER BY id DESC")
    assert int(row["prefetch_hit"]) == 1
    assert int(row["cache_hit"]) == 1


# ---------------------------------------------------------------- D: 标题可信

def test_title_trusted_rejects_wrong_year_and_predecessor():
    from app.tesee.engine.tracking import candidate_title_trusted

    sub = {"title": "复仇者联盟5", "year": "2026", "tmdb_id": "1003596"}
    trusted, reason = candidate_title_trusted(
        sub, {"title": "复仇者联盟 (2012)"})
    assert not trusted and "年份" in reason
    trusted, reason = candidate_title_trusted(sub, {"title": "复仇 (2008)"})
    assert not trusted
    # 同年但无续作序号（年份缺失时靠序号否决）
    trusted, reason = candidate_title_trusted(sub, {"title": "复仇者联盟"})
    assert not trusted and "序号" in reason
    trusted, _ = candidate_title_trusted(
        sub, {"title": "复仇者联盟5：毁灭日 (2026)"})
    assert trusted


def test_title_trusted_keeps_normal_and_season_marker_cases():
    from app.tesee.engine.tracking import candidate_title_trusted

    sub = {"title": "大夏守墓人", "year": "2026", "tmdb_id": "297924"}
    trusted, _ = candidate_title_trusted(sub, {"title": "大夏守墓人 (2026)"})
    assert trusted
    # 剧集续作：第X季写法不被序号否决误伤（订阅标题为剧名、
    # 季号在 season 字段的真实形态；带序号标题的同名候选放行）
    sub2 = {"title": "庆余年", "year": "2024", "tmdb_id": ""}
    trusted, _ = candidate_title_trusted(sub2, {"title": "庆余年 第二季"})
    assert trusted
    sub3 = {"title": "庆余年2", "year": "2024", "tmdb_id": ""}
    trusted, _ = candidate_title_trusted(sub3, {"title": "庆余年2 (2024)"})
    assert trusted


# ---------------------------------------------------------------- D: 云添加

def test_result_ok_accepts_created():
    from app.tesee.engine.transfer import _result_ok

    assert _result_ok({"status": "created"})
    assert _result_ok({"ok": True})
    assert not _result_ok({"status": "failed"})
    assert not _result_ok(None)


async def test_attempt_transfer_guangya_cloud_add_created_ok():
    from app.tesee.engine.transfer import TransferEngine

    class FakeGuangya:
        async def cloud_add(self, url, target_dir=""):
            return {"task_id": "t1", "status": "created",
                    "status_text": "已创建", "target_dir": target_dir}

    engine = TransferEngine.__new__(TransferEngine)
    engine.settings = None
    engine.clients = {"guangya": FakeGuangya()}
    engine.db = None
    engine.notify = None
    engine._license_blocked = lambda: False  # type: ignore[method-assign]
    ok, status, _msg = await engine._attempt_transfer(
        "guangya", "ed2k://|file|x.iso|1|ABC|/", "来自：离线", True)
    assert ok is True and status == "ok"


async def test_attempt_transfer_not_implemented_is_terminal():
    from app.tesee.engine.transfer import TransferEngine
    from app.tesee.errors import ClientError

    class NoOffline:
        async def cloud_add(self, url, target_dir=""):
            raise ClientError("接口尚未实现", kind="not_implemented")

    engine = TransferEngine.__new__(TransferEngine)
    engine.settings = None
    engine.clients = {"guangya": NoOffline()}
    engine.db = None
    engine.notify = None
    engine._license_blocked = lambda: False  # type: ignore[method-assign]
    ok, status, _msg = await engine._attempt_transfer(
        "guangya", "magnet:?xt=urn:btih:abc", "来自：离线", True)
    assert ok is False and status == "needs_manual"
