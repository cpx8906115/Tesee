"""光鸭扫描流水线与目录快照增量测试：快照复用请求数、子树 utime
变化只重列该链、挂载根先入库（光鸭列举挂起时条目已写入）、
光鸭根失败隔离、两轮缺失删除语义、扫描进度状态。"""

from __future__ import annotations

import asyncio
from pathlib import Path

import pytest

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.mediaserver.guangya_scan import (
    GuangyaSnapshotStore,
    list_guangya_library,
)
from app.mediaserver.runtime import MediaServerRuntime
from app.mediaserver.scanner import scan_library_async
from app.tesee.clients.common import FileEntry

PASSWORD = "password123"


class UtimeFakeGuangyaClient:
    """带目录 utime 的内存光鸭客户端：增删文件时沿祖先链 bump utime
    （模拟真实文件系统目录 utime 随内容变化），list_dir 计数。"""

    def __init__(self, spec: dict):
        self.dirs: dict[str, list[FileEntry]] = {"": []}
        self.parent: dict[str, str] = {}
        self.contents: dict[str, str] = {}
        self.list_calls: list[str] = []
        self.fail_dirs: set[str] = set()
        self.block_event: asyncio.Event | None = None
        self._counter = 0
        self._clock = 1000.0
        self._build(spec, "")

    def _tick(self) -> float:
        self._clock += 10.0
        return self._clock

    def _new_id(self, prefix: str) -> str:
        self._counter += 1
        return f"{prefix}{self._counter}"

    def _build(self, spec: dict, parent_id: str) -> None:
        for name, value in spec.items():
            if isinstance(value, dict):
                dir_id = self._new_id("d")
                self.dirs[parent_id].append(FileEntry(
                    id=dir_id, name=name, is_dir=True,
                    parent_id=parent_id, modified=self._tick()))
                self.dirs[dir_id] = []
                self.parent[dir_id] = parent_id
                self._build(value, dir_id)
            else:
                file_id, size, content = value
                self.dirs[parent_id].append(FileEntry(
                    id=file_id, name=name, size=size, is_dir=False,
                    parent_id=parent_id, modified=self._tick()))
                self.contents[file_id] = content

    def dir_id_by_path(self, path: str) -> str:
        current = ""
        for segment in [s for s in path.split("/") if s]:
            found = next(
                e for e in self.dirs[current]
                if e.is_dir and e.name == segment)
            current = found.id
        return current

    def _bump_chain(self, dir_id: str) -> None:
        current = dir_id
        while current:
            parent_id = self.parent.get(current, "")
            for entry in self.dirs.get(parent_id, []):
                if entry.id == current:
                    entry.modified = self._tick()
            current = parent_id

    def add_file(self, dir_path: str, name: str, file_id: str,
                 size: int = 30, content: str = "/src/x.mkv") -> None:
        dir_id = self.dir_id_by_path(dir_path)
        self.dirs[dir_id].append(FileEntry(
            id=file_id, name=name, size=size, is_dir=False,
            parent_id=dir_id, modified=self._tick()))
        self.contents[file_id] = content
        self._bump_chain(dir_id)

    def remove_file(self, dir_path: str, name: str) -> None:
        dir_id = self.dir_id_by_path(dir_path)
        self.dirs[dir_id] = [
            e for e in self.dirs[dir_id] if e.name != name]
        self._bump_chain(dir_id)

    async def list_dir(self, parent_id: str = "") -> list[FileEntry]:
        parent_id = parent_id or ""
        self.list_calls.append(parent_id)
        if self.block_event is not None:
            await self.block_event.wait()
        if parent_id in self.fail_dirs:
            raise RuntimeError("throttle 429")
        return list(self.dirs.get(parent_id, []))

    async def download_text(self, file_id: str,
                            max_bytes: int = 65536) -> str:
        return self.contents[file_id]


def gy_spec() -> dict:
    return {"media": {"电影": {
        "片A {tmdb-101}": {"片A {tmdb-101}.strm": ("f-a", 30, "/src/a.mkv")},
        "片B {tmdb-102}": {"片B {tmdb-102}.strm": ("f-b", 30, "/src/b.mkv")},
        "片C {tmdb-103}": {"片C {tmdb-103}.strm": ("f-c", 30, "/src/c.mkv")},
    }}}


@pytest.fixture()
def pipe_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def pipe_settings(pipe_db, tmp_path):
    store = SettingsStore(pipe_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


def make_store(tmp_path) -> GuangyaSnapshotStore:
    return GuangyaSnapshotStore(tmp_path / "data" / "gy_snapshots.json")


async def test_snapshot_second_listing_root_only(tmp_path):
    """首次全量列举后，二次列举仅库根 1 次请求（子树全快照命中）。"""
    client = UtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    first = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store)
    assert len(first.media_files) == 3
    first_requests = first.request_count
    # 定位（根+media）2 + 电影根 1 + 3 个片目录 = 6
    assert first_requests == 6
    assert first.cache_hits == 0
    client.list_calls.clear()
    second = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store)
    assert second.media_files == first.media_files
    assert second.request_count == 1  # 仅库根新鲜列举
    assert second.cache_hits == 3  # 三个片目录子树复用
    assert len(client.list_calls) == 1
    # 快照已落盘：新 store 实例仍命中
    store2 = make_store(tmp_path)
    third = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store2)
    assert third.request_count == 1
    assert third.cache_hits == 3


async def test_snapshot_subtree_utime_change_relists_chain(tmp_path):
    """子目录新增文件：只重列变化链（根+该子目录），其余子树复用。"""
    client = UtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store)
    client.add_file("media/电影/片B {tmdb-102}", "片B2 {tmdb-104}.strm",
                    "f-b2", content="/src/b2.mkv")
    client.list_calls.clear()
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store)
    assert len(listing.media_files) == 4
    assert any("片B2" in p for p in listing.media_files)
    # 根 1 + 片B 目录 1 = 2；片A/片C 子树快照复用
    assert listing.request_count == 2
    assert listing.cache_hits == 2
    # 删除文件同理被感知
    client.remove_file("media/电影/片B {tmdb-102}", "片B2 {tmdb-104}.strm")
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store)
    assert len(listing.media_files) == 3
    assert listing.request_count == 2


async def test_snapshot_expiry_forces_relist(tmp_path):
    """快照满 30 天：到期目录强制重列一层。"""
    client = UtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    t0 = 1_700_000_000.0
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store, now=t0)
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store,
        now=t0 + 31 * 24 * 3600)
    # resolve 缓存与全部目录快照过期：逐段定位 2 + 根 1 + 3 子目录
    assert listing.request_count == 6
    assert listing.cache_hits == 0


async def test_snapshot_failure_invalidates(tmp_path):
    """列举失败清快照：失败目录下轮重列而非复用旧快照。"""
    client = UtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store)
    dir_b = client.dir_id_by_path("media/电影/片B {tmdb-102}")
    client.add_file("media/电影/片B {tmdb-102}", "片B2 {tmdb-104}.strm",
                    "f-b2", content="/src/b2.mkv")
    client.fail_dirs = {dir_b}
    with pytest.raises(Exception):
        await list_guangya_library(
            client, library, "/media/光鸭云盘", snapshot_store=store)
    client.fail_dirs = set()
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store)
    assert any("片B2" in p for p in listing.media_files)


class ZeroUtimeFakeGuangyaClient(UtimeFakeGuangyaClient):
    """模拟光鸭实测行为：所有目录/文件 modified 恒为 0（无版本信号）。"""

    def _tick(self) -> float:
        return 0.0

    def _bump_chain(self, dir_id: str) -> None:
        return None

    def add_dir(self, dir_path: str, name: str,
                files: dict[str, tuple] | None = None) -> None:
        parent_id = self.dir_id_by_path(dir_path)
        dir_id = self._new_id("d")
        self.dirs[parent_id].append(FileEntry(
            id=dir_id, name=name, is_dir=True,
            parent_id=parent_id, modified=0.0))
        self.dirs[dir_id] = []
        self.parent[dir_id] = parent_id
        for fname, (fid, size, content) in (files or {}).items():
            self.dirs[dir_id].append(FileEntry(
                id=fid, name=fname, size=size, is_dir=False,
                parent_id=dir_id, modified=0.0))
            self.contents[fid] = content

    def remove_dir(self, dir_path: str, name: str) -> None:
        parent_id = self.dir_id_by_path(dir_path)
        self.dirs[parent_id] = [
            e for e in self.dirs[parent_id] if e.name != name]

    def rename_dir(self, dir_path: str, name: str, new_name: str) -> None:
        parent_id = self.dir_id_by_path(dir_path)
        for entry in self.dirs[parent_id]:
            if entry.is_dir and entry.name == name:
                entry.name = new_name


def write_strm(path: Path, source: str) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(source, encoding="utf-8")


async def test_snapshot_zero_utime_signature_reuse(tmp_path):
    """utime 恒 0（光鸭实测）：签名复用使二次列举仅库根 1 次请求。"""
    client = ZeroUtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    t0 = 1_700_000_000.0
    first = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store, now=t0)
    assert len(first.media_files) == 3
    assert first.request_count == 6  # 定位 2 + 根 1 + 3 片目录
    assert first.cache_hits == 0
    client.list_calls.clear()
    second = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store,
        now=t0 + 60)
    assert second.media_files == first.media_files
    assert second.request_count == 1  # 仅库根新鲜列举
    assert second.cache_hits == 3  # 三个片目录签名复用
    # 落盘快照含 sig：新 store 实例仍命中
    store2 = make_store(tmp_path)
    third = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store2,
        now=t0 + 120)
    assert third.request_count == 1
    assert third.cache_hits == 3


async def test_snapshot_zero_utime_new_dir_discovered(tmp_path):
    """utime=0：根列举发现新增子目录并列举之，其余子树签名复用。"""
    client = ZeroUtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    t0 = 1_700_000_000.0
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store, now=t0)
    client.add_dir("media/电影", "片D {tmdb-105}",
                   {"片D {tmdb-105}.strm": ("f-d", 30, "/src/d.mkv")})
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store,
        now=t0 + 60)
    assert len(listing.media_files) == 4
    assert any("片D" in p for p in listing.media_files)
    # 根 1 + 新目录片D 1 = 2；片A/B/C 签名复用
    assert listing.request_count == 2
    assert listing.cache_hits == 3


async def test_snapshot_zero_utime_ttl_relist(tmp_path):
    """utime=0：快照超 24 小时 TTL 后全部重列；TTL 内签名复用。"""
    client = ZeroUtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    t0 = 1_700_000_000.0
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store, now=t0)
    within = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store,
        now=t0 + 1800)
    assert within.request_count == 1
    assert within.cache_hits == 3
    expired = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store,
        now=t0 + 24 * 3600 + 1)
    # resolve 缓存仍在（30 天）：根 1 + 3 片目录重列
    assert expired.request_count == 4
    assert expired.cache_hits == 0
    assert len(expired.media_files) == 3


async def test_snapshot_zero_utime_sig_change_relists(tmp_path):
    """utime=0：子目录改名使签名变化，只重列该目录。"""
    client = ZeroUtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    t0 = 1_700_000_000.0
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store, now=t0)
    client.rename_dir("media/电影", "片B {tmdb-102}", "片B改名 {tmdb-102}")
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store,
        now=t0 + 60)
    assert any("片B改名" in p for p in listing.media_files)
    # 根 1 + 改名目录 1 = 2；片A/C 复用
    assert listing.request_count == 2
    assert listing.cache_hits == 2


async def test_snapshot_legacy_no_sig_compat(tmp_path):
    """旧快照（无 sig 字段、utime=0）：重列一次补写签名后复用。"""
    import json

    client = ZeroUtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    t0 = 1_700_000_000.0
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store, now=t0)
    # 模拟旧格式：剥掉全部 sig 字段
    snap_path = tmp_path / "data" / "gy_snapshots.json"
    payload = json.loads(snap_path.read_text(encoding="utf-8"))
    for record in payload["dirs"].values():
        record.pop("sig", None)
    for record in payload["resolve"].values():
        record.pop("root_sig", None)
    snap_path.write_text(json.dumps(payload), encoding="utf-8")
    store2 = make_store(tmp_path)
    relisted = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store2,
        now=t0 + 60)
    # 无签名判未命中：重定位根补 sig（2 次）+ 根 1 + 3 片目录重列补写
    assert relisted.request_count == 6
    assert len(relisted.media_files) == 3
    payload2 = json.loads(snap_path.read_text(encoding="utf-8"))
    # 三个片目录记录已补写签名（库根恒新鲜列举，sig 可为空）
    sub_sigs = [
        r.get("sig") for r in payload2["dirs"].values()
        if any(str(e.get("name") or "").endswith(".strm")
               for e in r.get("entries") or [])]
    assert len(sub_sigs) == 3
    assert all(sub_sigs)
    store3 = make_store(tmp_path)
    reused = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store3,
        now=t0 + 120)
    assert reused.request_count == 1
    assert reused.cache_hits == 3


async def test_snapshot_vanished_subdir_pruned(tmp_path):
    """子目录消失：清单不再含其文件，且其快照被剔除。"""
    import json

    client = ZeroUtimeFakeGuangyaClient(gy_spec())
    store = make_store(tmp_path)
    library = {"id": 1, "name": "电影", "path": "/media/光鸭云盘/电影"}
    t0 = 1_700_000_000.0
    await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store, now=t0)
    dir_b = client.dir_id_by_path("media/电影/片B {tmdb-102}")
    client.remove_dir("media/电影", "片B {tmdb-102}")
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", snapshot_store=store,
        now=t0 + 60)
    assert len(listing.media_files) == 2
    assert not any("片B" in p for p in listing.media_files)
    payload = json.loads(
        (tmp_path / "data" / "gy_snapshots.json").read_text(
            encoding="utf-8"))
    assert dir_b not in payload["dirs"]


async def test_pipeline_mount_root_upserted_before_gy_listing(
        pipe_db, pipe_settings, tmp_path):
    """光鸭列举挂起时，115 挂载根条目已入库（updated_at 可见）。"""
    root115 = tmp_path / "media" / "115open" / "电影"
    write_strm(root115 / "片115 {tmdb-201}.strm", "/src/115.mkv")
    rootgy = "/media/光鸭云盘/电影"
    lib_id = pipe_db.ms_create_library({
        "name": "电影", "root_paths": [str(root115), rootgy],
        "lib_type": "movies"})
    runtime = MediaServerRuntime(
        pipe_db, pipe_settings, tmp_path / "data",
        download_images=False)
    client = UtimeFakeGuangyaClient(gy_spec())
    client.block_event = asyncio.Event()
    runtime._guangya_client = lambda: client  # noqa: SLF001

    scan_task = asyncio.create_task(runtime._scan_runner(lib_id)) \
        if runtime._begin_scan(lib_id) else None
    assert scan_task is not None
    # 等 115 条目入库（光鸭列举仍被 block_event 挂起）
    item = None
    for _ in range(100):
        await asyncio.sleep(0.05)
        rows = pipe_db.query_all(
            "SELECT id, name, updated_at FROM ms_items "
            "WHERE library_id=? AND path LIKE ?", (lib_id, f"{root115}%"))
        if rows:
            item = rows[0]
            break
    assert item is not None, "115 根条目应在光鸭列举完成前入库"
    assert item["updated_at"]
    assert not scan_task.done()
    status = runtime.scan_status()["libraries"][str(lib_id)]
    assert status["progress"]["phase"] == "listing"
    assert status["progress"]["root"] == rootgy
    client.block_event.set()
    report = await asyncio.wait_for(scan_task, timeout=30)
    assert report["status"] == "done"
    assert report["movies"] == 4
    assert pipe_db.ms_count_items(lib_id) == 4
    status = runtime.scan_status()["libraries"][str(lib_id)]
    assert status["status"] == "done"


async def test_pipeline_gy_video_files_map_to_strm_with_cloud_id(
        pipe_db, pipe_settings, tmp_path):
    """光鸭云端是视频文件：映射为同 stem .strm 逻辑路径入库，
    cloud_file_id 填视频 file_id、source 合成为 CloudNAS 路径。"""
    rootgy = "/media/光鸭云盘/电影"
    lib_id = pipe_db.ms_create_library({
        "name": "电影", "root_paths": [rootgy], "lib_type": "movies"})
    runtime = MediaServerRuntime(
        pipe_db, pipe_settings, tmp_path / "data",
        download_images=False)
    client = UtimeFakeGuangyaClient({"media": {"电影": {
        "片V {tmdb-301}": {"片V {tmdb-301}.mkv": ("f-v", 5000, "")},
    }}})
    runtime._guangya_client = lambda: client  # noqa: SLF001
    report = await runtime._scan_coro(lib_id)
    assert report["status"] == "done"
    rows = pipe_db.query_all(
        "SELECT path, source_path, cloud_file_id FROM ms_items "
        "WHERE library_id=?", (lib_id,))
    assert len(rows) == 1
    assert rows[0]["path"] == f"{rootgy}/片V {{tmdb-301}}/片V {{tmdb-301}}.strm"
    assert rows[0]["cloud_file_id"] == "f-v"
    assert rows[0]["source_path"] == \
        "/CloudNAS/光鸭云盘/media/电影/片V {tmdb-301}/片V {tmdb-301}.mkv"


async def test_pipeline_gy_failure_isolated(pipe_db, pipe_settings,
                                             tmp_path):
    """光鸭根列举失败：115 照常入库，光鸭条目不标记不删除。"""
    root115 = tmp_path / "media" / "115open" / "电影"
    write_strm(root115 / "片115 {tmdb-201}.strm", "/src/115.mkv")
    rootgy = "/media/光鸭云盘/电影"
    lib_id = pipe_db.ms_create_library({
        "name": "电影", "root_paths": [str(root115), rootgy],
        "lib_type": "movies"})
    runtime = MediaServerRuntime(
        pipe_db, pipe_settings, tmp_path / "data",
        download_images=False)
    client = UtimeFakeGuangyaClient(gy_spec())
    runtime._guangya_client = lambda: client  # noqa: SLF001
    report = await runtime._scan_coro(lib_id)
    assert report["status"] == "done"
    assert pipe_db.ms_count_items(lib_id) == 4
    # 光鸭根整体失败（根目录列举抛错）：115 新文件仍入库
    write_strm(root115 / "片115新 {tmdb-202}.strm", "/src/115b.mkv")
    gy_root_id = client.dir_id_by_path("media/电影")
    client.fail_dirs = {gy_root_id}
    report = await runtime._scan_coro(lib_id)
    assert report["status"] == "done"
    assert rootgy in report["roots_skipped"]
    assert report["deleted"] == 0
    assert report["missing_pending"] == 0
    assert pipe_db.ms_count_items(lib_id) == 5
    gy_items = pipe_db.query_all(
        "SELECT missing_rounds FROM ms_items WHERE library_id=? "
        "AND path LIKE ?", (lib_id, f"{rootgy}%"))
    assert len(gy_items) == 3
    assert all(int(r["missing_rounds"]) == 0 for r in gy_items)


async def test_pipeline_two_round_missing_with_snapshot(
        pipe_db, pipe_settings, tmp_path):
    """快照增量下两轮缺失删除语义不变：删文件首轮标记、次轮删除。"""
    rootgy = "/media/光鸭云盘/电影"
    lib_id = pipe_db.ms_create_library({
        "name": "电影", "root_paths": [rootgy], "lib_type": "movies"})
    runtime = MediaServerRuntime(
        pipe_db, pipe_settings, tmp_path / "data",
        download_images=False)
    client = UtimeFakeGuangyaClient(gy_spec())
    runtime._guangya_client = lambda: client  # noqa: SLF001
    report = await runtime._scan_coro(lib_id)
    assert report["movies"] == 3
    assert report["api_requests"] == 6
    # 稳态第二轮：仅根目录 1 次请求
    report = await runtime._scan_coro(lib_id)
    assert report["api_requests"] == 1
    assert report["api_cache_hits"] == 3
    assert report["deleted"] == 0
    # 删除一个文件：首轮仅标记 pending
    client.remove_file("media/电影/片A {tmdb-101}", "片A {tmdb-101}.strm")
    report = await runtime._scan_coro(lib_id)
    assert report["deleted"] == 0
    assert report["missing_pending"] == 1
    assert pipe_db.ms_count_items(lib_id) == 3
    # 次轮仍缺失：删除
    report = await runtime._scan_coro(lib_id)
    assert report["deleted"] == 1
    assert pipe_db.ms_count_items(lib_id) == 2


async def test_scan_library_async_mount_first_order(pipe_db, tmp_path):
    """scan_library_async 兼容入口同样挂载根先行且计数去重。"""
    root115 = tmp_path / "media" / "115open" / "电影"
    write_strm(root115 / "片115 {tmdb-201}.strm", "/src/115.mkv")
    rootgy = tmp_path / "media" / "光鸭云盘" / "电影"
    lib_id = pipe_db.ms_create_library({
        "name": "电影", "root_paths": [str(rootgy), str(root115)],
        "lib_type": "movies"})
    library = pipe_db.ms_get_library(lib_id)
    client = UtimeFakeGuangyaClient(gy_spec())
    root_library = dict(library)
    root_library["path"] = str(rootgy)
    listing = await list_guangya_library(
        client, root_library, str(tmp_path / "media" / "光鸭云盘"),
        api_base="media")
    progress: list[tuple] = []
    report = await scan_library_async(
        pipe_db, library, tmp_path / "data", download_images=False,
        root_listings={str(rootgy): listing},
        on_progress=lambda root, phase, count: progress.append(
            (root, phase)))
    assert report["status"] == "done"
    assert report["movies"] == 4
    assert report["roots_scanned"][0] == str(root115)
    upsert_roots = [r for r, phase in progress if phase == "upsert"]
    assert upsert_roots and upsert_roots[0] == str(root115)
