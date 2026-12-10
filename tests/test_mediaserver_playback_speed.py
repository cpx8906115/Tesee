"""起播提速：直链预解析/下一集预取、光鸭与 115 路径缓存、冷解析
single-flight 与超时、PlaybackInfo 不阻塞时长探测。mock 驱动计数口径。
"""

from __future__ import annotations

import asyncio
import time

import pytest
from fastapi.testclient import TestClient

from app.mediaserver.emby_api import make_emby_app
from app.redia.cache import DirectUrlCache, cache_key
from app.redia.drives.base import DirectUrl, DriveEntry, DriveError, FileRef
from app.redia.drives.guangya_drive import GuangyaDrive
from app.redia.drives.p115_drive import P115Drive
from app.redia.playback import resolve_source_direct_url
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)


class FakeDrive:
    """计数假驱动：resolve/direct_url 各记一次，可注入延迟。"""

    name = "guangya"

    def __init__(self, delay: float = 0.0, ttl: float | None = 600.0):
        self.delay = delay
        self.ttl = ttl
        self.resolve_calls: list[str] = []
        self.direct_calls: list[str] = []

    async def resolve(self, cloud_path: str) -> FileRef:
        self.resolve_calls.append(cloud_path)
        if self.delay:
            await asyncio.sleep(self.delay)
        return FileRef(drive=self.name, cloud_path=cloud_path,
                       file_id=f"id-{cloud_path}", name=cloud_path)

    async def direct_url(self, ref: FileRef, ua: str = "") -> DirectUrl:
        self.direct_calls.append(ref.cloud_path)
        if self.delay:
            await asyncio.sleep(self.delay)
        return DirectUrl(url=f"https://cdn.example/{ref.file_id}",
                         ttl_seconds=self.ttl)


def _inject_drives(runtime, drive):
    runtime._own_cache = DirectUrlCache(runtime.db, default_expire=1800)
    runtime._own_drives = {"guangya": drive, "115": drive}
    return runtime._own_cache


def _make_episodes(runtime, tmp_path, count=3):
    """建剧/季/集：STRM 源为 /media/光鸭云盘 形态（映射回落覆盖）。"""
    lib = runtime.db.ms_create_library({
        "name": "剧集", "path": str(tmp_path / "tv"), "lib_type": "tvshows"})
    series = runtime.db.ms_upsert_item({
        "library_id": lib, "type": "series", "name": "测试剧",
        "path": "/tv/测试剧"})
    season = runtime.db.ms_upsert_item({
        "library_id": lib, "parent_id": series, "type": "season",
        "name": "Season 1", "path": "/tv/测试剧/Season 1", "season_no": 1})
    episodes = []
    for ep in range(1, count + 1):
        strm = tmp_path / f"e{ep}.strm"
        strm.write_text(
            f"/media/光鸭云盘/剧集/测试剧/Season 1/E{ep:02d}.mkv",
            encoding="utf-8")
        episodes.append(runtime.db.ms_upsert_item({
            "library_id": lib, "parent_id": season, "type": "episode",
            "name": f"第{ep}集", "path": str(strm),
            "season_no": 1, "episode_no": ep,
            "runtime_ticks": 1440 * 10_000_000}))
    return episodes


# -- 直链缓存 TTL 与超时 ------------------------------------------------------

def test_cache_ttl_unknown_defaults_20min_and_caps_30min(ms_db):
    cache = DirectUrlCache(ms_db, default_expire=1800)
    cache.set("guangya", "a.mkv", "UA", DirectUrl(url="https://cdn/a"))
    row = ms_db.redia_cache_get(cache_key("guangya", "a.mkv", "UA"))
    assert 1100 < float(row["expires_at"]) - time.time() <= 1200
    cache.set("guangya", "b.mkv", "UA",
              DirectUrl(url="https://cdn/b", ttl_seconds=99999))
    row = ms_db.redia_cache_get(cache_key("guangya", "b.mkv", "UA"))
    assert float(row["expires_at"]) - time.time() <= 1800
    cache.set("guangya", "c.mkv", "UA",
              DirectUrl(url="https://cdn/c", ttl_seconds=60))
    row = ms_db.redia_cache_get(cache_key("guangya", "c.mkv", "UA"))
    assert 0 < float(row["expires_at"]) - time.time() <= 60


async def test_cache_timeout_errors_but_fetch_still_populates(ms_db):
    cache = DirectUrlCache(ms_db, default_expire=1800)
    calls = 0

    async def fetch():
        nonlocal calls
        calls += 1
        await asyncio.sleep(0.3)
        return DirectUrl(url="https://cdn/slow", ttl_seconds=600)

    with pytest.raises(DriveError):
        await cache.get_or_fetch("guangya", "s.mkv", "UA", fetch, timeout=0.05)
    await asyncio.sleep(0.4)
    url, hit = await cache.get_or_fetch("guangya", "s.mkv", "UA", fetch)
    assert hit is True
    assert url == "https://cdn/slow"
    assert calls == 1


# -- 映射回落 ------------------------------------------------------------------

async def test_media_prefix_mapping_fallback(ms_db):
    cache = DirectUrlCache(ms_db, default_expire=1800)
    drive = FakeDrive()
    decision = await resolve_source_direct_url(
        "/media/光鸭云盘/纪录片/片子.mkv", "[]", "UA",
        cache=cache, drives={"guangya": drive})
    assert decision.action == "redirect"
    assert drive.resolve_calls == ["media/纪录片/片子.mkv"]


# -- 预解析与 single-flight -----------------------------------------------------

async def test_prefetch_then_stream_zero_drive_calls(ms_runtime, tmp_path):
    episodes = _make_episodes(ms_runtime, tmp_path)
    drive = FakeDrive(delay=0.05)
    _inject_drives(ms_runtime, drive)
    ep1 = ms_runtime.db.ms_get_item(episodes[0])
    assert ms_runtime.prefetch_playback(ep1, "TestUA") is True
    await asyncio.gather(*list(ms_runtime._prefetch_tasks))
    # 本集 + 下一集各解析一次
    assert len(drive.resolve_calls) == 2
    assert len(drive.direct_calls) == 2
    decision = await ms_runtime.resolve_stream(ep1, "TestUA")
    assert decision.kind == "redirect"
    ep2 = ms_runtime.db.ms_get_item(episodes[1])
    decision2 = await ms_runtime.resolve_stream(ep2, "TestUA")
    assert decision2.kind == "redirect"
    # 预解析后 stream 零新增驱动调用
    assert len(drive.resolve_calls) == 2
    assert len(drive.direct_calls) == 2


async def test_concurrent_stream_single_flight(ms_runtime, tmp_path):
    episodes = _make_episodes(ms_runtime, tmp_path, count=1)
    drive = FakeDrive(delay=0.1)
    _inject_drives(ms_runtime, drive)
    ep1 = ms_runtime.db.ms_get_item(episodes[0])
    decisions = await asyncio.gather(*[
        ms_runtime.resolve_stream(ep1, "TestUA") for _ in range(5)])
    assert all(d.kind == "redirect" for d in decisions)
    assert len(drive.resolve_calls) == 1
    assert len(drive.direct_calls) == 1


async def test_guangya_second_stream_within_ttl_zero_calls(
        ms_runtime, tmp_path):
    episodes = _make_episodes(ms_runtime, tmp_path, count=1)
    drive = FakeDrive(ttl=None)  # 链路无有效期 -> 默认 20 分钟缓存
    cache = _inject_drives(ms_runtime, drive)
    ep1 = ms_runtime.db.ms_get_item(episodes[0])
    first = await ms_runtime.resolve_stream(ep1, "TestUA")
    assert first.kind == "redirect"
    second = await ms_runtime.resolve_stream(ep1, "TestUA")
    assert second.kind == "redirect"
    assert len(drive.direct_calls) == 1
    # 缓存过期后重新解析
    key = cache_key("guangya", "media/剧集/测试剧/Season 1/E01.mkv", "TestUA")
    ms_runtime.db.execute(
        "UPDATE redia_url_cache SET expires_at=? WHERE cache_key=?",
        (time.time() - 1, key))
    third = await ms_runtime.resolve_stream(ep1, "TestUA")
    assert third.kind == "redirect"
    assert len(drive.direct_calls) == 2
    # 直链缓存写入已改异步（不阻塞播放）：轮询等落盘可见
    for _ in range(50):
        if cache.get("guangya", "media/剧集/测试剧/Season 1/E01.mkv",
                     "TestUA") is not None:
            break
        time.sleep(0.05)
    assert cache.get("guangya", "media/剧集/测试剧/Season 1/E01.mkv",
                     "TestUA") is not None


# -- PlaybackInfo 不阻塞探测 -----------------------------------------------------

def test_playback_info_not_blocked_by_slow_probe(ms_runtime, tmp_path):
    episodes = _make_episodes(ms_runtime, tmp_path, count=1)
    ep_id = episodes[0]
    ms_runtime.db.execute(
        "UPDATE ms_items SET runtime_ticks=0, runtime_probed_at='' "
        "WHERE id=?", (ep_id,))
    ms_runtime.ffprobe_path = "/usr/bin/ffprobe"

    async def slow_probe(_target):
        await asyncio.sleep(2.0)
        return 123 * 10_000_000

    ms_runtime._ffprobe_duration_ticks = slow_probe
    admin = ms_runtime.db.ms_create_user({
        "name": "davide", "password": "secret123", "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        auth = client.post("/Users/AuthenticateByName",
                           json={"Username": "davide", "Pw": "secret123"})
        token = auth.json()["AccessToken"]
        start = time.monotonic()
        resp = client.post(f"/Items/{ep_id}/PlaybackInfo", json={},
                           headers={"X-Emby-Token": token})
        elapsed = time.monotonic() - start
    assert resp.status_code == 200
    assert elapsed < 1.0
    assert resp.json()["MediaSources"][0]["RunTimeTicks"] == 0
    assert admin


# -- 光鸭驱动：分页早停 + 路径缓存 ------------------------------------------------

class _FakeGuangyaClient:
    """模拟光鸭分页：每目录 250 条（3 页），目标段在第 1 页。"""

    def __init__(self):
        self.page_calls: list[tuple[str, int]] = []
        self.direct_calls: list[str] = []
        self._dirs = {
            "": [("media", True, "d-media")] + [
                (f"filler{i}", True, f"d-f{i}") for i in range(249)],
            "d-media": [("纪录片", True, "d-doc")] + [
                (f"filler{i}", True, f"d-g{i}") for i in range(249)],
            "d-doc": [("片子.mkv", False, "file-1")] + [
                (f"filler{i}.mkv", False, f"file-f{i}") for i in range(249)],
        }

    async def list_dir_page(self, parent_id="", page=0, page_size=100):
        from app.tesee.clients.guangya import FileEntry

        self.page_calls.append((str(parent_id or ""), int(page)))
        raw = self._dirs.get(str(parent_id or ""), [])
        chunk = raw[page * page_size:(page + 1) * page_size]
        return [FileEntry(id=fid, name=name, is_dir=is_dir,
                          parent_id=str(parent_id or ""))
                for name, is_dir, fid in chunk], len(raw)

    async def list_dir(self, parent_id=""):
        entries, _total = await self.list_dir_page(parent_id, 0, 10000)
        return entries

    async def direct_url(self, file_id):
        self.direct_calls.append(str(file_id))
        return f"https://cdn.example/{file_id}", 3600.0


async def test_guangya_resolve_early_exit_and_ref_cache(ms_settings):
    client = _FakeGuangyaClient()
    drive = GuangyaDrive(ms_settings, client=client)
    ref = await drive.resolve("media/纪录片/片子.mkv")
    assert ref.file_id == "file-1"
    # 每段只拉第 1 页（目标在页首），共 3 次分页调用
    assert client.page_calls == [("", 0), ("d-media", 0), ("d-doc", 0)]
    ref2 = await drive.resolve("media/纪录片/片子.mkv")
    assert ref2.file_id == "file-1"
    assert len(client.page_calls) == 3  # 路径缓存命中，零新增调用
    url = await drive.direct_url(ref, "UA")
    assert url.ttl_seconds == 3600.0
    assert client.direct_calls == ["file-1"]


# -- 115 驱动：分页早停 + 登录缓存 --------------------------------------------------

async def test_p115_find_early_exit_and_login_cache(ms_settings):
    drive = P115Drive(ms_settings)
    page_calls: list[tuple[str, int]] = []

    async def fake_page(cid, offset, limit):
        page_calls.append((str(cid), int(offset)))
        entries = [
            DriveEntry(id="d1", name="媒体", is_dir=True),
            DriveEntry(id="f1", name="片子.mkv", is_dir=False,
                       pickcode="pc1", size=10),
        ]
        return {"count": 5000, "items": entries}

    drive._list_dir_page = fake_page
    ref = await drive.resolve("媒体/片子.mkv")
    assert ref.pickcode == "pc1"
    # 两段各 1 页（命中即停，不拉满 5000 条）
    assert page_calls == [("0", 0), ("d1", 0)]
    ref2 = await drive.resolve("媒体/片子.mkv")
    assert ref2.pickcode == "pc1"
    assert len(page_calls) == 2  # 路径缓存命中

    requests = 0

    async def fake_request(method, url, ua="", params=None, form=None):
        nonlocal requests
        requests += 1
        return {"data": {"uid": 42}}

    drive._request_json = fake_request
    drive._cookie = lambda: "UID=1"  # noqa: SLF001 - 测试注入
    first = await drive.check_login()
    second = await drive.check_login()
    assert first["ok"] and second["ok"]
    assert requests == 1  # 登录校验结果缓存命中
