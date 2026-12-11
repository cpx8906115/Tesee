"""115 API 原生化测试（CD2 替代二期）：目录快照增量请求数、子树
变化只重列变化链、无版本信号 TTL 兜底、列举失败清快照、逻辑
路径合成与云 STRM 取源、运行时流水线（115 先行/失败隔离/两轮
缺失删除/cloud_file_id=pickcode）、播放 pickcode 分支、归档
稳定性门/计划一致/移动核实失败回删 STRM、同步客户端
move/rename/429 退避、设置页开关。
"""

from __future__ import annotations

import asyncio
import json
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

from app.clients.p115 import P115Client as SyncP115Client
from app.clients.p115 import P115Error
from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.main import create_app
from app.mediaserver.p115_scan import (
    P115ScanError,
    P115SnapshotStore,
    compare_p115_listings,
    detect_p115_prefix,
    list_p115_library,
    p115_api_base,
)
from app.mediaserver.runtime import MediaServerRuntime
from app.parser import ParsedMedia
from app.p115_archive import (
    archive_file_api,
    compare_archive_plans,
    scan_candidates_api,
)
from app.recognize import Recognition
from app.playback.drives.base import DirectUrl, FileRef
from app.playback.resolve import resolve_source_direct_url
from app.tesee.clients.common import FileEntry
from app.tmdb import TMDBMatch

PASSWORD = "test-password-123"


# ---------------------------------------------------------------------------
# 假 115 客户端（内存目录树；version_mode 时增删沿祖先链 bump 版本）
# ---------------------------------------------------------------------------

class FakeP115Client:
    """spec: 嵌套 dict，目录为 dict，文件为 (fid, size, pickcode[, content])。"""

    def __init__(self, spec: dict, version_mode: bool = True):
        self.dirs: dict[str, list[FileEntry]] = {"0": []}
        self.parent: dict[str, str] = {}
        self.contents: dict[str, str] = {}
        self.list_calls: list[str] = []
        self.fail_dirs: set[str] = set()
        self.block_event: asyncio.Event | None = None
        self.move_noop = False
        self.version_mode = version_mode
        self._counter = 0
        self._clock = 1000.0
        self._build(spec, "0")

    def _tick(self) -> float:
        self._clock += 10.0
        return self._clock if self.version_mode else 0.0

    def _new_id(self, prefix: str) -> str:
        self._counter += 1
        return f"{prefix}{self._counter}"

    def _make_entry(self, fid, name, is_dir, parent_id, size=0,
                    pickcode=""):
        modified = self._tick()
        return FileEntry(
            id=fid, name=name, size=size, is_dir=is_dir,
            parent_id=parent_id, modified=modified,
            raw={"fid": fid, "pickcode": pickcode,
                 "sha1": f"SHA{fid}", "modified": modified})

    def _build(self, spec: dict, parent_id: str) -> None:
        for name, value in spec.items():
            if isinstance(value, dict):
                dir_id = self._new_id("d")
                self.dirs[parent_id].append(self._make_entry(
                    dir_id, name, True, parent_id,
                    pickcode=f"pc-{dir_id}"))
                self.dirs[dir_id] = []
                self.parent[dir_id] = parent_id
                self._build(value, dir_id)
            else:
                fid, size, pickcode = value[0], value[1], value[2]
                content = value[3] if len(value) > 3 else ""
                self.dirs[parent_id].append(self._make_entry(
                    fid, name, False, parent_id, size=size,
                    pickcode=pickcode))
                if content:
                    self.contents[pickcode] = content

    def dir_id_by_path(self, path: str) -> str:
        current = "0"
        for segment in [s for s in path.split("/") if s]:
            found = next(
                e for e in self.dirs[current]
                if e.is_dir and e.name == segment)
            current = found.id
        return current

    def _bump_chain(self, dir_id: str) -> None:
        current = dir_id
        while current and current != "0":
            parent_id = self.parent.get(current, "0")
            for entry in self.dirs.get(parent_id, []):
                if entry.id == current:
                    entry.modified = self._tick()
                    entry.raw["modified"] = entry.modified
            current = parent_id

    def add_file(self, dir_path: str, name: str, fid: str,
                 size: int = 100, pickcode: str = "") -> None:
        dir_id = self.dir_id_by_path(dir_path)
        self.dirs[dir_id].append(self._make_entry(
            fid, name, False, dir_id, size=size,
            pickcode=pickcode or f"pc-{fid}"))
        self._bump_chain(dir_id)

    def remove_file(self, dir_path: str, name: str) -> None:
        dir_id = self.dir_id_by_path(dir_path)
        self.dirs[dir_id] = [
            e for e in self.dirs[dir_id] if e.name != name]
        self._bump_chain(dir_id)

    def find_entry(self, fid: str) -> tuple[str, FileEntry] | None:
        for parent_id, entries in self.dirs.items():
            for entry in entries:
                if entry.id == fid:
                    return parent_id, entry
        return None

    async def list_dir(self, cid: str = "0") -> list[FileEntry]:
        cid = str(cid or "0")
        self.list_calls.append(cid)
        if self.block_event is not None:
            await self.block_event.wait()
        if cid in self.fail_dirs:
            raise RuntimeError("throttle 429")
        return list(self.dirs.get(cid, []))

    async def download_text(self, pickcode: str,
                            max_bytes: int = 65536) -> str:
        if pickcode not in self.contents:
            raise RuntimeError("download failed")
        return self.contents[pickcode][:max_bytes]

    async def ensure_dir_path(self, path: str) -> str:
        current = "0"
        for segment in [s for s in str(path or "").split("/") if s]:
            found = next(
                (e for e in self.dirs[current]
                 if e.is_dir and e.name == segment), None)
            if found is None:
                dir_id = self._new_id("d")
                self.dirs[current].append(self._make_entry(
                    dir_id, segment, True, current,
                    pickcode=f"pc-{dir_id}"))
                self.dirs[dir_id] = []
                self.parent[dir_id] = current
                self._bump_chain(current)
                found = self.dirs[current][-1]
            current = found.id
        return current

    async def move_file(self, file_id: str, target_cid: str) -> None:
        if self.move_noop:
            return
        located = self.find_entry(str(file_id))
        if located is None:
            raise RuntimeError("file not found")
        parent_id, entry = located
        self.dirs[parent_id] = [
            e for e in self.dirs[parent_id] if e.id != entry.id]
        entry.parent_id = str(target_cid)
        self.dirs.setdefault(str(target_cid), []).append(entry)
        if entry.is_dir:
            self.parent[entry.id] = str(target_cid)
        self._bump_chain(parent_id)
        self._bump_chain(str(target_cid))

    async def rename_file(self, file_id: str, new_name: str) -> None:
        located = self.find_entry(str(file_id))
        if located is None:
            raise RuntimeError("file not found")
        parent_id, entry = located
        entry.name = str(new_name)
        self._bump_chain(parent_id)

    async def delete_file(self, file_id: str) -> None:
        located = self.find_entry(str(file_id))
        if located is None:
            raise RuntimeError("file not found")
        parent_id, entry = located
        self.dirs[parent_id] = [
            e for e in self.dirs[parent_id] if e.id != entry.id]
        self._bump_chain(parent_id)


class FakeGuangyaClient:
    """最小光鸭假客户端（运行时流水线对照用）。"""

    def __init__(self):
        self.dirs: dict[str, list[FileEntry]] = {"": []}
        self.contents: dict[str, str] = {}
        self.block_event: asyncio.Event | None = None
        self._counter = 0
        self._clock = 5000.0
        self._build({"media": {"电影": {
            "光片 {tmdb-301}": {
                "光片 {tmdb-301}.strm": ("g-1", 30, "/src/g.mkv")},
        }}}, "")

    def _tick(self) -> float:
        self._clock += 10.0
        return self._clock

    def _build(self, spec: dict, parent_id: str) -> None:
        for name, value in spec.items():
            if isinstance(value, dict):
                self._counter += 1
                dir_id = f"gd{self._counter}"
                self.dirs[parent_id].append(FileEntry(
                    id=dir_id, name=name, is_dir=True,
                    parent_id=parent_id, modified=self._tick()))
                self.dirs[dir_id] = []
                self._build(value, dir_id)
            else:
                file_id, size, content = value
                self.dirs[parent_id].append(FileEntry(
                    id=file_id, name=name, size=size, is_dir=False,
                    parent_id=parent_id, modified=self._tick()))
                self.contents[file_id] = content

    async def list_dir(self, parent_id: str = "") -> list[FileEntry]:
        if self.block_event is not None:
            await self.block_event.wait()
        return list(self.dirs.get(parent_id or "", []))

    async def download_text(self, file_id: str,
                            max_bytes: int = 65536) -> str:
        return self.contents[file_id]


def p115_spec() -> dict:
    return {"媒体": {"电影": {
        "片A {tmdb-101}": {"片A {tmdb-101}.mkv": ("f-a", 1000, "pc-a")},
        "片B {tmdb-102}": {"片B {tmdb-102}.mkv": ("f-b", 2000, "pc-b")},
        "片C {tmdb-103}": {"片C {tmdb-103}.mkv": ("f-c", 3000, "pc-c")},
    }}}


def make_store(tmp_path) -> P115SnapshotStore:
    return P115SnapshotStore(tmp_path / "data" / "p115_snapshots.json")


@pytest.fixture()
def p115_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def p115_settings(p115_db, tmp_path):
    store = SettingsStore(p115_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


# ---------------------------------------------------------------------------
# 路径映射
# ---------------------------------------------------------------------------

def test_path_mapping_defaults():
    assert p115_api_base("/media/115open") == "媒体"
    assert p115_api_base("/CloudNAS/115open") == ""
    assert detect_p115_prefix("/media/115open/电影") == "/media/115open"
    assert detect_p115_prefix("/CloudNAS/115open/Tesee") == \
        "/CloudNAS/115open"
    assert detect_p115_prefix("/media/光鸭云盘/电影") is None


# ---------------------------------------------------------------------------
# 快照列举
# ---------------------------------------------------------------------------

async def test_snapshot_second_listing_one_request(tmp_path):
    """首次全量后二次列举仅库根 1 请求；逻辑路径与源合成正确。"""
    client = FakeP115Client(p115_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/115open/电影"}
    first = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store)
    assert first.media_files == [
        "/media/115open/电影/片A {tmdb-101}/片A {tmdb-101}.strm",
        "/media/115open/电影/片B {tmdb-102}/片B {tmdb-102}.strm",
        "/media/115open/电影/片C {tmdb-103}/片C {tmdb-103}.strm",
    ]
    # 定位（根+媒体）2 + 电影根 1 + 3 个片目录 = 6
    assert first.request_count == 6
    assert first.cache_hits == 0
    meta = first.file_meta[first.media_files[0]]
    assert meta["file_id"] == "pc-a"  # cloud_file_id 存 pickcode
    assert meta["fid"] == "f-a"
    assert meta["source"] == \
        "/CloudNAS/115open/媒体/电影/片A {tmdb-101}/片A {tmdb-101}.mkv"
    assert await first.fetch_source(first.media_files[0]) == meta["source"]

    client.list_calls.clear()
    second = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store)
    assert second.media_files == first.media_files
    assert second.request_count == 1  # 仅库根新鲜列举
    assert second.cache_hits == 3
    assert len(client.list_calls) == 1
    # 快照落盘：新 store 实例仍命中
    third = await list_p115_library(
        client, library, "/media/115open",
        snapshot_store=make_store(tmp_path))
    assert third.request_count == 1
    assert third.cache_hits == 3


async def test_subtree_change_relists_only_chain(tmp_path):
    """子目录新增文件：只重列变化链（根+该子目录）。"""
    client = FakeP115Client(p115_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/115open/电影"}
    await list_p115_library(
        client, library, "/media/115open", snapshot_store=store)
    client.add_file("媒体/电影/片B {tmdb-102}", "片B2 {tmdb-104}.mkv",
                    "f-b2", pickcode="pc-b2")
    listing = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store)
    assert len(listing.media_files) == 4
    assert listing.request_count == 2  # 根 + 片B 目录
    assert listing.cache_hits == 2  # 片A/片C 复用
    client.remove_file("媒体/电影/片B {tmdb-102}", "片B2 {tmdb-104}.mkv")
    listing = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store)
    assert len(listing.media_files) == 3
    assert listing.request_count == 2


async def test_snapshot_30day_expiry(tmp_path):
    """快照满 30 天强制重列一层。"""
    client = FakeP115Client(p115_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/115open/电影"}
    t0 = 1_700_000_000.0
    await list_p115_library(
        client, library, "/media/115open", snapshot_store=store, now=t0)
    listing = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store,
        now=t0 + 31 * 24 * 3600)
    assert listing.request_count == 6
    assert listing.cache_hits == 0


async def test_no_version_ttl_fallback(tmp_path):
    """无版本信号：TTL 内签名复用，TTL 过期后重列子目录。"""
    client = FakeP115Client(p115_spec(), version_mode=False)
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/115open/电影"}
    t0 = 1_700_000_000.0
    await list_p115_library(
        client, library, "/media/115open", snapshot_store=store, now=t0)
    listing = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store,
        now=t0 + 600)
    assert listing.request_count == 1  # 根新鲜 + 子目录签名复用
    assert listing.cache_hits == 3
    listing = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store,
        now=t0 + 3700)
    assert listing.request_count == 4  # 根 + 3 子目录 TTL 过期重列
    assert listing.cache_hits == 0


async def test_listing_failure_clears_snapshot(tmp_path):
    """列举失败清快照：失败目录下轮重列而非复用旧快照。"""
    client = FakeP115Client(p115_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/115open/电影"}
    await list_p115_library(
        client, library, "/media/115open", snapshot_store=store)
    dir_b = client.dir_id_by_path("媒体/电影/片B {tmdb-102}")
    client.add_file("媒体/电影/片B {tmdb-102}", "片B2 {tmdb-104}.mkv",
                    "f-b2", pickcode="pc-b2")
    client.fail_dirs = {dir_b}
    with pytest.raises(P115ScanError):
        await list_p115_library(
            client, library, "/media/115open", snapshot_store=store)
    client.fail_dirs = set()
    listing = await list_p115_library(
        client, library, "/media/115open", snapshot_store=store)
    assert any("片B2" in p for p in listing.media_files)


async def test_cloud_strm_and_collision(tmp_path):
    """云内 .strm 下载取源；同 stem 双格式只保留一个逻辑条目。"""
    spec = {"媒体": {"电影": {
        "片X {tmdb-201}": {
            "片X {tmdb-201}.strm": (
                "f-x", 40, "pc-x",
                "/CloudNAS/115open/媒体/电影/片X {tmdb-201}/片X.mkv"),
        },
        "片Y {tmdb-202}": {
            "片Y {tmdb-202}.mkv": ("f-y1", 100, "pc-y1"),
            "片Y {tmdb-202}.mp4": ("f-y2", 90, "pc-y2"),
        },
    }}}
    client = FakeP115Client(spec)
    listing = await list_p115_library(
        client, {"id": 1, "name": "电影", "path": "/media/115open/电影"},
        "/media/115open", snapshot_store=make_store(tmp_path))
    assert len(listing.media_files) == 2
    assert listing.collisions == 1
    strm_path = "/media/115open/电影/片X {tmdb-201}/片X {tmdb-201}.strm"
    assert await listing.fetch_source(strm_path) == \
        "/CloudNAS/115open/媒体/电影/片X {tmdb-201}/片X.mkv"


def test_compare_stem_level():
    report = compare_p115_listings(
        ["/media/115open/电影/A/A.strm", "/media/115open/电影/B/B.strm"],
        {"/media/115open/电影/A/A.strm": {"size": 10},
         "/media/115open/电影/C/C.strm": {"size": 10}})
    assert report["matched_count"] == 1
    assert report["only_api_count"] == 1
    assert report["only_mount_count"] == 1
    assert report["consistent"] is False


# ---------------------------------------------------------------------------
# 运行时流水线
# ---------------------------------------------------------------------------

def make_runtime(db, settings, tmp_path, p115_client, gy_client=None):
    runtime = MediaServerRuntime(
        db, settings, tmp_path / "data", download_images=False)
    runtime._p115_client = lambda: p115_client  # noqa: SLF001
    if gy_client is not None:
        runtime._guangya_client = lambda: gy_client  # noqa: SLF001
    return runtime


async def run_scan(runtime, lib_id):
    assert runtime._begin_scan(lib_id)  # noqa: SLF001
    return await runtime._scan_runner(lib_id)  # noqa: SLF001


async def test_runtime_115_scan_and_two_round_missing(
        p115_db, p115_settings, tmp_path):
    """115 根 API 入库（cloud_file_id=pickcode）；删除须两轮缺失。"""
    client = FakeP115Client(p115_spec())
    lib_id = p115_db.ms_create_library({
        "name": "电影", "root_paths": ["/media/115open/电影"],
        "lib_type": "movies"})
    runtime = make_runtime(p115_db, p115_settings, tmp_path, client)
    report = await run_scan(runtime, lib_id)
    assert report["status"] == "done", report
    assert report["mode"] == "api"
    rows = p115_db.query_all(
        "SELECT path, source_path, cloud_file_id FROM ms_items "
        "WHERE library_id=? AND type='movie'", (lib_id,))
    assert len(rows) == 3
    by_path = {r["path"]: r for r in rows}
    row_a = by_path["/media/115open/电影/片A {tmdb-101}/片A {tmdb-101}.strm"]
    assert row_a["cloud_file_id"] == "pc-a"
    assert row_a["source_path"] == \
        "/CloudNAS/115open/媒体/电影/片A {tmdb-101}/片A {tmdb-101}.mkv"

    # 云端删片C：第一轮仅标记缺失，第二轮才删除
    client.remove_file("媒体/电影/片C {tmdb-103}", "片C {tmdb-103}.mkv")
    report = await run_scan(runtime, lib_id)
    assert report["missing_pending"] >= 1
    rows = p115_db.query_all(
        "SELECT path FROM ms_items WHERE library_id=? AND type='movie'",
        (lib_id,))
    assert len(rows) == 3
    report = await run_scan(runtime, lib_id)
    assert report["deleted"] >= 1
    rows = p115_db.query_all(
        "SELECT path FROM ms_items WHERE library_id=? AND type='movie'",
        (lib_id,))
    assert len(rows) == 2
    assert not any("片C" in r["path"] for r in rows)


async def test_runtime_115_failure_isolation(
        p115_db, p115_settings, tmp_path):
    """115 根列举失败：该根条目保留，光鸭根照常入库。"""
    client = FakeP115Client(p115_spec())
    gy_client = FakeGuangyaClient()
    lib_id = p115_db.ms_create_library({
        "name": "电影",
        "root_paths": ["/media/115open/电影", "/media/光鸭云盘/电影"],
        "lib_type": "movies"})
    runtime = make_runtime(
        p115_db, p115_settings, tmp_path, client, gy_client)
    report = await run_scan(runtime, lib_id)
    assert report["status"] == "done", report
    rows = p115_db.query_all(
        "SELECT path FROM ms_items WHERE library_id=? AND type='movie'",
        (lib_id,))
    assert len(rows) == 4  # 115 三部 + 光鸭一部

    root_cid = client.dir_id_by_path("媒体/电影")
    client.fail_dirs = {root_cid}
    report = await run_scan(runtime, lib_id)
    assert "/media/115open/电影" in report["roots_skipped"]
    rows = p115_db.query_all(
        "SELECT path FROM ms_items WHERE library_id=? AND type='movie'",
        (lib_id,))
    assert len(rows) == 4  # 115 条目未被删，光鸭条目仍在


async def test_runtime_115_root_before_guangya(
        p115_db, p115_settings, tmp_path):
    """顺序：115 根先入库，光鸭列举挂起时 115 条目已可见。"""
    client = FakeP115Client(p115_spec())
    gy_client = FakeGuangyaClient()
    gy_client.block_event = asyncio.Event()
    lib_id = p115_db.ms_create_library({
        "name": "电影",
        "root_paths": ["/media/光鸭云盘/电影", "/media/115open/电影"],
        "lib_type": "movies"})
    runtime = make_runtime(
        p115_db, p115_settings, tmp_path, client, gy_client)
    assert runtime._begin_scan(lib_id)  # noqa: SLF001
    task = asyncio.create_task(runtime._scan_runner(lib_id))  # noqa: SLF001
    found = False
    for _ in range(100):
        await asyncio.sleep(0.05)
        rows = p115_db.query_all(
            "SELECT id FROM ms_items WHERE library_id=? AND path LIKE ?",
            (lib_id, "/media/115open/%"))
        if rows:
            found = True
            break
    assert found, "光鸭挂起期间 115 条目应已入库"
    gy_client.block_event.set()
    report = await task
    assert report["status"] == "done", report


# ---------------------------------------------------------------------------
# 播放 pickcode 分支
# ---------------------------------------------------------------------------

class FakeCache:
    def __init__(self):
        self.keys: list[tuple] = []

    async def get_or_fetch(self, drive, cloud_path, ua, fetch,
                           timeout=None, prefetch=False):
        self.keys.append((drive, cloud_path))
        result = await fetch()
        return result.url, False

    def consume_prefetched(self, drive, cloud_path, ua):
        return False


class FakeDrive:
    def __init__(self, drive: str, fail: bool = False):
        self.drive = drive
        self.fail = fail
        self.refs: list[FileRef] = []
        self.resolve_calls: list[str] = []

    async def resolve(self, cloud_path: str) -> FileRef:
        self.resolve_calls.append(cloud_path)
        return FileRef(drive=self.drive, cloud_path=cloud_path,
                       pickcode="pc-resolved", file_id="fid-resolved")

    async def direct_url(self, ref: FileRef, ua: str = "") -> DirectUrl:
        self.refs.append(ref)
        if self.fail:
            raise RuntimeError("direct url failed")
        return DirectUrl(url=f"https://cdn.example/{self.drive}/x")


async def test_playback_115_pickcode_branch():
    """115 条目 cloud_file_id 按 pickcode 取链，不误送光鸭驱动。"""
    cache = FakeCache()
    drive115 = FakeDrive("115")
    drive_gy = FakeDrive("guangya")
    decision = await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/电影/片A/片A.mkv", "", "UA",
        cache=cache, drives={"115": drive115, "guangya": drive_gy},
        cloud_file_id="pc-a")
    assert decision.action == "redirect"
    assert decision.drive == "115"
    assert cache.keys == [("115", "pc:pc-a")]
    assert drive115.refs[0].pickcode == "pc-a"
    assert drive_gy.refs == []
    assert drive115.resolve_calls == []  # 跳过逐段路径解析


async def test_playback_guangya_branch_unchanged():
    cache = FakeCache()
    drive115 = FakeDrive("115")
    drive_gy = FakeDrive("guangya")
    decision = await resolve_source_direct_url(
        "/CloudNAS/光鸭云盘/电影/片G/片G.mkv", "", "UA",
        cache=cache, drives={"115": drive115, "guangya": drive_gy},
        cloud_file_id="gy-fid")
    assert decision.action == "redirect"
    assert decision.drive == "guangya"
    assert cache.keys == [("guangya", "id:gy-fid")]
    assert drive_gy.refs[0].file_id == "gy-fid"
    assert drive115.refs == []


async def test_playback_115_pickcode_failure_falls_back():
    """pickcode 取链失败回落路径映射解析。"""
    cache = FakeCache()
    drive115 = FakeDrive("115", fail=True)
    decision = await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/电影/片A/片A.mkv", "", "UA",
        cache=cache, drives={"115": drive115, "guangya": FakeDrive("g")},
        cloud_file_id="pc-a")
    # pickcode 分支与路径分支都走同一失败驱动 → failed（drive=115）
    assert decision.action == "failed"
    assert decision.drive == "115"
    assert drive115.resolve_calls  # 已回落路径解析


# ---------------------------------------------------------------------------
# 归档
# ---------------------------------------------------------------------------

def movie_recognition() -> Recognition:
    return Recognition(
        parsed=ParsedMedia(title="新片", year=2024,
                           media_type_hint="movie"),
        match=TMDBMatch(id=555, title="新片", year=2024,
                        media_type="movie"),
        confidence=0.99, used_ai=False, season=None, episode=None,
        note="")


def p115_task(tmp_path, dry_run=0) -> dict:
    return {
        "id": 1, "name": "115open",
        "watch_dir": "/CloudNAS/115open/Tesee",
        "target_root": "/CloudNAS/115open/媒体",
        "strm_root": str(tmp_path / "media" / "115open"),
        "dry_run": dry_run, "enabled": 1, "delete_empty_dir": 1,
    }


def archive_spec() -> dict:
    return {
        "Tesee": {"新片.2024.mkv": ("f-new", 100, "pc-new")},
        "媒体": {"电影": {}},
    }


async def test_archive_stability_gate(p115_db, p115_settings):
    """稳定性门：首遍无候选，次遍有候选。"""
    client = FakeP115Client(archive_spec())
    task = p115_task(Path("/tmp"))
    candidates, _dirs = await scan_candidates_api(
        task, p115_db, client, "/CloudNAS/115open",
        settings=p115_settings)
    assert candidates == []
    candidates, dir_index = await scan_candidates_api(
        task, p115_db, client, "/CloudNAS/115open",
        settings=p115_settings)
    assert len(candidates) == 1
    assert candidates[0]["file_id"] == "f-new"
    assert candidates[0]["path"] == "/CloudNAS/115open/Tesee/新片.2024.mkv"
    assert "/CloudNAS/115open/Tesee" in dir_index


async def test_archive_api_success(tmp_path, p115_settings):
    """归档端到端：STRM 写入、文件移动+重命名落点、快照失效。"""
    client = FakeP115Client(archive_spec())
    task = p115_task(tmp_path)
    store = make_store(tmp_path)
    # 预置快照：目标目录链应被失效
    target_cid = client.dir_id_by_path("媒体/电影")
    store.put_entries(target_cid, 1.0, "sig", "媒体/电影", [])
    store.save()
    result = await archive_file_api(
        task, "/CloudNAS/115open/Tesee/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/CloudNAS/115open",
        settings=p115_settings, snapshot_store=store)
    assert result["status"] == "success", result
    assert result["target_path"].startswith("/CloudNAS/115open/媒体/")
    strm = Path(result["strm_path"])
    assert strm.exists()
    assert strm.read_text(encoding="utf-8") == result["target_path"]
    located = client.find_entry("f-new")
    assert located is not None
    _parent, entry = located
    assert entry.name == Path(result["target_path"]).name
    target_dir_cid = client.dir_id_by_path(
        str(Path(result["target_path"]).parent).replace(
            "/CloudNAS/115open/", ""))
    assert entry.parent_id == target_dir_cid
    # Tesee 已空
    Tesee_cid = client.dir_id_by_path("Tesee")
    assert client.dirs[Tesee_cid] == []
    # 目标目录链快照已失效（新实例读文件验证）
    store2 = make_store(tmp_path)
    assert store2.get_entries(target_cid, 1.0, "sig") is None


async def test_archive_move_verify_failure_removes_strm(
        tmp_path, p115_settings):
    """移动未落盘（核实失败）：STRM 回删、状态 failed、源文件保留。"""
    client = FakeP115Client(archive_spec())
    client.move_noop = True
    task = p115_task(tmp_path)
    result = await archive_file_api(
        task, "/CloudNAS/115open/Tesee/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/CloudNAS/115open",
        settings=p115_settings)
    assert result["status"] == "failed"
    assert not Path(result["strm_path"]).exists()
    located = client.find_entry("f-new")
    assert located is not None
    assert located[0] == client.dir_id_by_path("Tesee")


async def test_archive_dry_run_no_mutation(tmp_path, p115_settings):
    client = FakeP115Client(archive_spec())
    task = p115_task(tmp_path, dry_run=1)
    result = await archive_file_api(
        task, "/CloudNAS/115open/Tesee/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/CloudNAS/115open",
        settings=p115_settings)
    assert result["status"] == "dry_run"
    assert not Path(result["strm_path"]).exists()
    located = client.find_entry("f-new")
    assert located[0] == client.dir_id_by_path("Tesee")


async def test_archive_plan_parity(tmp_path, p115_settings):
    """归档计划与挂载模式一致（同输入同 target）。"""
    watch = tmp_path / "Tesee"
    watch.mkdir(parents=True)
    (watch / "新片.2024.mkv").write_bytes(b"x")
    task = p115_task(tmp_path)
    task["watch_dir"] = str(watch)
    client = FakeP115Client(archive_spec())

    async def recognizer(name, path):
        return movie_recognition()

    # compare_archive_plans：API watch 有 1 个待归档文件，计划可出
    task2 = p115_task(tmp_path)
    report = await compare_archive_plans(
        task2, p115_settings, client, recognizer)
    assert report["ok"] is True
    assert report["api_count"] == 1

    # 挂载侧路径为 tmp 路径，API 侧为逻辑路径：计划目标须一致
    from app.archiver import plan_archive_target

    mount_plan = plan_archive_target(
        task, "新片.2024.mkv", movie_recognition())
    result = await archive_file_api(
        {**task, "watch_dir": "/CloudNAS/115open/Tesee"},
        "/CloudNAS/115open/Tesee/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/CloudNAS/115open",
        settings=p115_settings)
    assert result["target_path"] == mount_plan["target_path"]
    assert result["strm_path"] == mount_plan["strm_path"]


# ---------------------------------------------------------------------------
# 同步客户端 move/rename/download/429
# ---------------------------------------------------------------------------

class FakeTransport:
    def __init__(self, handler):
        self.handler = handler
        self.calls: list[dict] = []

    def __call__(self, method, url, headers, data=None, params=None,
                 timeout=30):
        self.calls.append({"method": method, "url": url, "data": data,
                           "params": params})
        return self.handler(self.calls[-1])


def make_sync_client(handler, sleeps: list | None = None):
    transport = FakeTransport(handler)
    client = SyncP115Client(
        "UID=123_1; CID=x; SEID=y; KID=z",
        transport=transport, min_interval=0.0,
        sleeper=(sleeps.append if sleeps is not None else lambda s: None),
        clock=lambda: 0.0)
    return client, transport


def test_sync_move_and_rename_shapes():
    def handler(call):
        return 200, {}, json.dumps({"state": True}).encode()

    client, transport = make_sync_client(handler)
    client.move_file("fid-1", "cid-9")
    assert transport.calls[-1]["url"].endswith("/files/move")
    assert transport.calls[-1]["data"] == {"pid": "cid-9", "fid[0]": "fid-1"}
    client.rename_file("fid-1", "新名.mkv")
    assert transport.calls[-1]["url"].endswith("/files/edit")
    assert transport.calls[-1]["data"] == {
        "fid": "fid-1", "file_name": "新名.mkv"}


def test_sync_move_911_classified():
    def handler(call):
        return 200, {}, json.dumps(
            {"state": False, "errno": 911, "error": "captcha"}).encode()

    client, _transport = make_sync_client(handler)
    with pytest.raises(P115Error) as excinfo:
        client.move_file("fid-1", "cid-9")
    assert excinfo.value.errno == 911
    assert excinfo.value.transient is True


def test_sync_429_backoff():
    sleeps: list = []
    state = {"count": 0}

    def handler(call):
        state["count"] += 1
        if state["count"] <= 2:
            return 429, {}, b"rate limited"
        return 200, {}, json.dumps(
            {"state": True, "count": 0, "data": []}).encode()

    client, _transport = make_sync_client(handler, sleeps=sleeps)
    result = client.list_dir("0")
    assert result == {"count": 0, "items": []}
    assert sleeps == [2, 5]  # 429 退避 2/5/10


def test_sync_list_dir_modified_parsing():
    def handler(call):
        payload = {"state": True, "count": 2, "data": [
            {"fid": "1", "n": "a.mkv", "s": 10, "pid": "0", "pc": "p1",
             "fc": 1, "te": 111, "t": 100},
            {"cid": "2", "n": "目录", "pid": "0", "pc": "p2", "fc": 0,
             "upt": 222},
        ]}
        return 200, {}, json.dumps(payload).encode()

    client, _transport = make_sync_client(handler)
    items = client.list_dir("0")["items"]
    assert items[0]["modified"] == 111.0
    assert items[1]["modified"] == 222.0
    assert items[1]["is_dir"] is True


def test_sync_download_text():
    def handler(call):
        if "files/download" in call["url"]:
            return 200, {}, json.dumps(
                {"state": True,
                 "data": {"url": "https://cdn.example/x.strm"}}).encode()
        return 200, {}, b"/CloudNAS/115open/x.mkv\n"

    client, _transport = make_sync_client(handler)
    assert client.download_text("pc-1") == "/CloudNAS/115open/x.mkv\n"


# ---------------------------------------------------------------------------
# 设置页开关
# ---------------------------------------------------------------------------

@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


def test_settings_p115_toggles(app, client):
    html = client.get("/settings").text
    assert 'name="media_scan_api_115"' in html
    panel = client.get("/media-server").text
    assert 'action="/settings/media-server/p115-compare"' in panel
    assert 'name="archive_api_115"' in html
    assert 'action="/settings/archive-trigger/p115-compare"' in html
    # 关闭 115 API 扫描并改前缀
    resp = client.post(
        "/settings/media-server/save",
        data={
            "media_server_enabled": "1", "media_server_port": "8140",
            "media_server_name": "Tesee", "media_auto_scan_hours": "6",
            "media_p115_mount_prefix": "/mnt/115",
            "media_scan_api_115_present": "1",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert app.state.settings.get("media_scan_api_115") == "0"
    assert app.state.settings.get("media_p115_mount_prefix") == "/mnt/115"
    # 坏前缀被拒绝
    resp = client.post(
        "/settings/media-server/save",
        data={
            "media_server_enabled": "1", "media_server_port": "8140",
            "media_p115_mount_prefix": "relative/path",
            "media_scan_api_115_present": "1",
            "media_scan_api_115": "1",
        }, follow_redirects=False)
    assert "err=" in resp.headers["location"]
    # 归档 API 开关
    resp = client.post(
        "/settings/archive-trigger/save",
        data={
            "cd2_webhook_forward_url": "",
            "cd2_path_prefix_map": '{"/115open": "/CloudNAS/115open"}',
            "archive_api_115_present": "1",
            "archive_api_115": "1",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get("archive_api_115") == "1"


def test_settings_p115_compare_endpoints(app, client):
    resp = client.post(
        "/settings/media-server/p115-compare", follow_redirects=False)
    assert resp.status_code == 303
    resp = client.get("/settings/media-server/p115-compare/status")
    assert resp.status_code == 200
    resp = client.post(
        "/settings/archive-trigger/p115-compare", follow_redirects=False)
    assert resp.status_code == 303
    resp = client.get("/settings/archive-trigger/p115-compare/status")
    assert resp.status_code == 200
