"""第四轮 G+H 测试：图片构成/保守孤儿判定/变体 LRU；
订阅搜索退避/同轮去重/TMDB 节流与客户端缓存。"""

from __future__ import annotations

import asyncio
import json
import os
import tempfile
import time
from pathlib import Path

import httpx

from app.mediaserver.image_maint import (
    classify_image_rel,
    delete_orphans,
    prune_variants,
    scan_orphans,
)
from app.tesee.engine.subs import missing_signature, search_backoff_delay
from tests.test_image_maintenance import _add_item, _seed_images
from tests.test_mediaserver_helpers import ms_db, ms_settings  # noqa: F401


# ---------------------------------------------------------------------------
# G：构成分类与保守保护
# ---------------------------------------------------------------------------

def test_classify_image_rel():
    assert classify_image_rel("media-images/variants/a__w185.webp") == "variant"
    assert classify_image_rel("media-images/libraries/3.webp") == "library_cover"
    assert classify_image_rel("media-images/libraries/3.gen") == "library_cover"
    assert classify_image_rel("media-images/tmdb-person-9-profile.jpg") == "profile"
    assert classify_image_rel("media-images/tmdb-movie-1-poster.jpg") == "poster"
    assert classify_image_rel("media-images/tmdb-movie-1-backdrop.jpg") == "backdrop"


def test_variant_and_cover_protected_from_orphan_delete(ms_db, tmp_path):
    data_dir = tmp_path / "data"
    lib_item = _add_item(ms_db, poster="media-images/keep-poster.jpg")
    lib_id = ms_db.ms_get_item(lib_item)["library_id"]
    _seed_images(data_dir, {
        "keep-poster.jpg": b"k" * 100,
        # 基座被引用的变体：保护
        "variants/keep-poster__w185.webp": b"v" * 50,
        "variants/keep-poster__w342.webp": b"v" * 60,
        # 基座缺失的变体：孤儿
        "variants/ghost-poster__w185.webp": b"g" * 40,
        # 基座存在但无引用的变体：孤儿（基座本身也是孤儿）
        "loose-poster.jpg": b"l" * 70,
        "variants/loose-poster__w185.webp": b"v" * 30,
        # 现存库封面 + 边车：保护
        f"libraries/{lib_id}.webp": b"c" * 80,
        f"libraries/{lib_id}.gen": b"1",
        # 已删库的封面：孤儿
        "libraries/99999.webp": b"x" * 90,
        "libraries/99999.gen": b"1",
        "plain-orphan.jpg": b"o" * 10,
    })
    report = scan_orphans(ms_db, data_dir)
    orphan_paths = {o["path"] for o in report["orphans"]}
    assert "media-images/variants/keep-poster__w185.webp" not in orphan_paths
    assert "media-images/variants/keep-poster__w342.webp" not in orphan_paths
    assert f"media-images/libraries/{lib_id}.webp" not in orphan_paths
    assert f"media-images/libraries/{lib_id}.gen" not in orphan_paths
    assert "media-images/variants/ghost-poster__w185.webp" in orphan_paths
    assert "media-images/variants/loose-poster__w185.webp" in orphan_paths
    assert "media-images/libraries/99999.webp" in orphan_paths
    assert report["protected_files"] == 4
    assert report["by_category"]["variant"]["files"] == 4
    assert report["by_category"]["variant"]["orphan_files"] == 2
    assert report["by_category"]["library_cover"]["files"] == 4
    assert report["variant_files"] == 4
    assert report["variant_bytes"] == 180

    result = delete_orphans(ms_db, data_dir)
    base = data_dir / "media-images"
    assert (base / "variants/keep-poster__w185.webp").is_file()
    assert (base / f"libraries/{lib_id}.webp").is_file()
    assert not (base / "variants/ghost-poster__w185.webp").exists()
    assert not (base / "libraries/99999.webp").exists()
    assert result["deleted"] == len(orphan_paths)
    assert scan_orphans(ms_db, data_dir)["orphan_files"] == 0


def test_prune_variants_lru_oldest_first(ms_db, ms_settings, tmp_path):
    data_dir = tmp_path / "data"
    now = time.time()
    _seed_images(data_dir, {
        "a-poster.jpg": b"a" * 100,
        "variants/a-poster__w185.webp": b"1" * 100,
        "variants/a-poster__w342.webp": b"2" * 100,
        "variants/a-poster__w780.webp": b"3" * 100,
    })
    base = data_dir / "media-images" / "variants"
    # mtime：w185 最旧、w342 次之、w780 较新（但都超过淘汰宽限期）
    for name, age in (("a-poster__w185.webp", 10000),
                      ("a-poster__w342.webp", 5000),
                      ("a-poster__w780.webp", 1000)):
        ts = now - age
        os.utime(base / name, (ts, ts))
    ms_settings.set("image_variant_max_bytes", "150")
    ms_settings.set("image_variant_prune_enabled", "1")
    result = prune_variants(ms_db, data_dir, ms_settings, now=now)
    assert result["bytes_before"] == 300
    assert result["deleted"] == 2  # 删最旧两个后 100 <= 150
    assert result["bytes_after"] == 100
    assert not (base / "a-poster__w185.webp").exists()
    assert not (base / "a-poster__w342.webp").exists()
    assert (base / "a-poster__w780.webp").is_file()
    assert (data_dir / "media-images" / "a-poster.jpg").is_file()  # 基座不动
    manifest = Path(result["manifest"])
    assert manifest.is_file()
    doc = json.loads(manifest.read_text(encoding="utf-8"))
    assert doc["action"] == "prune_variants"
    assert len(doc["items"]) == 2
    # 未超限时无操作
    again = prune_variants(ms_db, data_dir, ms_settings, now=now)
    assert again["deleted"] == 0 and again["manifest"] == ""
    # 关闭开关时不淘汰
    ms_settings.set("image_variant_max_bytes", "10")
    ms_settings.set("image_variant_prune_enabled", "0")
    off = prune_variants(ms_db, data_dir, ms_settings, now=now)
    assert off["deleted"] == 0 and (base / "a-poster__w780.webp").is_file()


def test_prune_variants_grace_skips_fresh(ms_db, ms_settings, tmp_path):
    data_dir = tmp_path / "data"
    _seed_images(data_dir, {"variants/a__w185.webp": b"1" * 100})
    ms_settings.set("image_variant_max_bytes", "10")
    result = prune_variants(ms_db, data_dir, ms_settings)
    assert result["deleted"] == 0  # 刚生成（宽限期内）不删


def test_normalize_ref_ignores_json_fragments():
    from app.mediaserver.image_maint import normalize_ref

    # settings 图片统计缓存 JSON 中的目录名片段不应误判为引用
    assert normalize_ref('{"by_dir": {"media-images/libraries": {"files": 10}}}') \
        is None
    assert normalize_ref("media-images/a-poster.jpg") == "media-images/a-poster.jpg"


def test_fetch_backdrop_explicit_empty_skips_episode_copies(tmp_path):
    """季/集扫描显式 backdrop_path="" 时不再下载剧级背景副本。"""
    from app.mediaserver.tmdb_meta import MediaMeta, fetch_poster_backdrop

    meta = MediaMeta(tmdb_id=10, media_type="tv", title="剧",
                     poster_path="/p.jpg", backdrop_path="/bg.jpg")
    calls: list[str] = []

    async def downloader(url):
        calls.append(url)
        return b"img"

    poster, backdrop = asyncio.run(fetch_poster_backdrop(
        meta, tmp_path, downloader=downloader, season_no=1, episode_no=2,
        poster_path="/still.jpg", backdrop_path="", poster_kind="still"))
    assert poster.endswith("-poster.jpg") and backdrop == ""
    assert len(calls) == 1 and "still" in calls[0]
    assert not list(tmp_path.glob("*-backdrop.*"))

    # 默认（None）仍下载背景（剧/电影路径不变）
    poster2, backdrop2 = asyncio.run(fetch_poster_backdrop(
        meta, tmp_path, downloader=downloader))
    assert backdrop2.endswith("-backdrop.jpg")


# ---------------------------------------------------------------------------
# H：退避纯函数
# ---------------------------------------------------------------------------

def test_search_backoff_delay_sequence():
    assert search_backoff_delay(0, 1800, 21600) == 1800
    assert search_backoff_delay(1, 1800, 21600) == 3600
    assert search_backoff_delay(2, 1800, 21600) == 7200
    assert search_backoff_delay(3, 1800, 21600) == 14400
    assert search_backoff_delay(4, 1800, 21600) == 21600  # 6h 封顶
    assert search_backoff_delay(99, 1800, 21600) == 21600


def test_missing_signature_changes_with_missing():
    a = missing_signature("tv", {(1, 3), (1, 4)}, total_eps=10)
    b = missing_signature("tv", {(1, 4), (1, 3)}, total_eps=10)
    c = missing_signature("tv", {(1, 4)}, total_eps=10)
    d = missing_signature("tv", {(1, 3), (1, 4)}, total_eps=11)
    assert a == b and a != c and a != d


# ---------------------------------------------------------------------------
# H：订阅引擎退避端到端
# ---------------------------------------------------------------------------

class _Settings:
    def __init__(self, extra=None):
        self.values = {"search_interval_sec": "0",
                       "unlock_max_per_run": "12", "unlock_daily_max": "50"}
        if extra:
            self.values.update(extra)

    def get(self, key, default=""):
        return self.values.get(key, default)

    def get_secret(self, key, default=""):
        return self.get(key, default)


def _make_engine(tmp, clients, settings=None):
    from app.db import Database
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine

    db = Database(os.path.join(tmp, "e2e.db"))
    db.init()
    settings = settings or _Settings()
    transfer = TransferEngine(db, settings, {}, notify=lambda *a, **k: None)
    engine = SubsEngine(db, settings, clients, transfer,
                        notify=lambda *a, **k: None)
    return db, engine


def test_subs_backoff_skips_unchanged_and_force_bypasses():
    from app.tesee import models

    class EmptySource:
        def __init__(self):
            self.calls = 0

        async def search(self, keyword, media_type=""):
            self.calls += 1
            return []

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            src = EmptySource()
            db, engine = _make_engine(tmp, {"jying": src})
            sub_id = models.create_sub(db, title="无资源剧", media_type="tv")
            s1 = await engine.run_once()
            assert src.calls == 1 and s1["search_skipped_backoff"] == 0
            assert s1["searches"] == {"jying": 1}
            sub = models.get_sub(db, sub_id)
            assert sub.search_backoff_streak == 1
            assert sub.next_search_at and sub.last_search_at
            # 第二轮：缺集未变且退避期内 → 跳过搜索
            s2 = await engine.run_once()
            assert src.calls == 1 and s2["search_skipped_backoff"] == 1
            assert s2["searches"] == {}
            # 手动触发：不受退避影响
            s3 = await engine.run_once(force=True)
            assert src.calls == 2 and s3["search_skipped_backoff"] == 0
            sub = models.get_sub(db, sub_id)
            assert sub.search_backoff_streak == 2  # 仍无候选，退避拉长

    asyncio.run(_run())


def test_subs_backoff_resets_when_candidate_found():
    from app.tesee import models
    from app.tesee.clients.common import ResourceCandidate

    class Source:
        def __init__(self):
            self.calls = 0

        async def search(self, keyword, media_type=""):
            self.calls += 1
            return [ResourceCandidate(
                source="jying", slug=f"s{self.calls}", title="有资源剧 第1集 1080P",
                media_type="tv", episode_range="第1集", res="1080p",
                size_bytes=int(1e9), size_text="1G", pan_type="guangya",
                points=0, needs_unlock=False)]

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            src = Source()
            db, engine = _make_engine(tmp, {"jying": src})
            sub_id = models.create_sub(db, title="有资源剧", media_type="tv")
            await engine.run_once()
            sub = models.get_sub(db, sub_id)
            assert sub.search_backoff_streak == 0  # 有候选不清零退避
            await engine.run_once()
            assert src.calls == 2  # 下轮照常搜索

    asyncio.run(_run())


def test_subs_backoff_when_only_seen_candidates():
    """源每轮只返回已见旧候选（无新候选）时同样退避。"""
    from app.tesee import models
    from app.tesee.clients.common import ResourceCandidate

    class Source:
        def __init__(self):
            self.calls = 0

        async def search(self, keyword, media_type=""):
            self.calls += 1
            return [ResourceCandidate(
                source="jying", slug="same", title="旧候选剧 第1集 1080P",
                media_type="tv", episode_range="第1集", res="1080p",
                size_bytes=int(1e9), size_text="1G", pan_type="guangya",
                points=0, needs_unlock=False)]

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            src = Source()
            db, engine = _make_engine(tmp, {"jying": src})
            sub_id = models.create_sub(db, title="旧候选剧", media_type="tv")
            await engine.run_once()
            assert models.get_sub(db, sub_id).search_backoff_streak == 0
            await engine.run_once()  # 候选已见，无新候选 → streak+1
            assert src.calls == 2
            assert models.get_sub(db, sub_id).search_backoff_streak == 1
            s3 = await engine.run_once()  # 退避期内跳过
            assert src.calls == 2 and s3["search_skipped_backoff"] == 1

    asyncio.run(_run())


def test_subs_same_round_dedup_and_tmdb_throttle():
    from app.tesee import models

    class EmptySource:
        def __init__(self):
            self.calls = 0

        async def search(self, keyword, media_type=""):
            self.calls += 1
            return []

    class FakeTMDB:
        def __init__(self):
            self.calls = 0

        async def details(self, tmdb_id, media_type):
            self.calls += 1
            return {"status": "Returning Series", "number_of_episodes": 12,
                    "seasons": [{"season_number": 1, "episode_count": 12}]}

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            src, tmdb = EmptySource(), FakeTMDB()
            db, engine = _make_engine(tmp, {"jying": src, "tmdb": tmdb})
            # 两个同名同 TMDB 订阅：同轮搜索与 TMDB 详情各只请求一次
            models.create_sub(db, title="同名剧", media_type="tv", tmdb_id="777")
            models.create_sub(db, title="同名剧", media_type="tv", tmdb_id="777")
            s1 = await engine.run_once()
            assert src.calls == 1 and tmdb.calls == 1, (src.calls, tmdb.calls)
            assert s1["search_dedup_hits"] >= 2
            assert s1["tmdb_requests"] == 1
            # force 第二轮：搜索照常，但 TMDB 回填在节流间隔内不重查
            s2 = await engine.run_once(force=True)
            assert src.calls == 2 and tmdb.calls == 1
            assert s2["tmdb_requests"] == 0

    asyncio.run(_run())


def test_tmdb_client_response_cache():
    from app.tesee.clients.tmdb import TMDBClient

    calls = {"n": 0}

    def handler(request: httpx.Request) -> httpx.Response:
        calls["n"] += 1
        return httpx.Response(200, json={
            "id": 1, "name": "剧", "status": "Returning Series",
            "number_of_episodes": 3,
            "seasons": [{"season_number": 1, "episode_count": 3}]})

    async def _run():
        settings = {"tmdb_api_key": "k", "tmdb_min_interval_sec": "0",
                    "tmdb_cache_ttl_sec": "3600"}
        client = TMDBClient(settings, transport=httpx.MockTransport(handler))
        try:
            d1 = await client.details("1", "tv")
            d2 = await client.details("1", "tv")
            assert d1 == d2 and calls["n"] == 1
            assert client.cache_hits == 1 and client.cache_misses == 1
            await client.details("2", "tv")
            assert calls["n"] == 2
        finally:
            await client.aclose()

    asyncio.run(_run())
