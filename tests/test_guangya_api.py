"""CD2 替代一期（光鸭 API 原生化）测试：API 列表递归/分页、增量 diff
与挂载模式一致、API 失败不误删、两轮缺失删除、GY 归档 API
move/rename/dry-run 计划一致、对照报告、播放 file_id 优先。"""

from __future__ import annotations

import json
from pathlib import Path

import httpx
import pytest
from fastapi.testclient import TestClient

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.guangya_archive import (
    archive_file_api,
    compare_archive_plans,
    list_watch_files,
    scan_candidates_api,
)
from app.main import create_app
from app.mediaserver.guangya_scan import (
    GuangyaScanError,
    _resolve_dir_id,
    compare_guangya_library,
    compare_listings,
    detect_guangya_prefix,
    guangya_api_base,
    guangya_api_bases,
    list_guangya_library,
)
from app.mediaserver.scanner import scan_library_async
from app.recognize import Recognition
from app.playback.resolve import DirectUrlCache, resolve_source_direct_url
from app.tesee.clients.common import FileEntry
from app.tesee.clients.guangya import GuangyaClient
from app.tmdb import TMDBMatch

PASSWORD = "password123"


def test_guangya_client_locks_across_event_loops():
    """同一客户端在两个事件循环里先后用锁不抛 bound-to-different-loop。

    回归：主应用循环（播放/归档）与 Tesee 线程循环（转存）共用
    GuangyaClient，锁在 __init__ 创建会在跨循环竞争时报错。
    """
    import asyncio

    client = GuangyaClient({})

    async def use_locks():
        async with client._serial_lock:
            pass
        async with client._refresh_lock:
            pass
        # 制造竞争等待者，复现跨循环绑定路径
        async def contender():
            async with client._serial_lock:
                pass

        await asyncio.gather(*(contender() for _ in range(3)))

    asyncio.run(use_locks())
    asyncio.run(use_locks())  # 第二个循环再用同一客户端的锁


# ---------------------------------------------------------------------------
# 假光鸭客户端（内存目录树）
# ---------------------------------------------------------------------------

class FakeGuangyaClient:
    """spec: 嵌套 dict，目录为 dict，文件为 (file_id, size, content)。"""

    def __init__(self, spec: dict, fail_dirs: set[str] | None = None):
        self.dirs: dict[str, list[FileEntry]] = {"": []}
        self.contents: dict[str, str] = {}
        self.calls: list[tuple] = []
        self.fail_dirs = fail_dirs or set()
        self._counter = 0
        self._build(spec, "")

    def _new_id(self, prefix: str) -> str:
        self._counter += 1
        return f"{prefix}{self._counter}"

    def _build(self, spec: dict, parent_id: str) -> None:
        for name, value in spec.items():
            if isinstance(value, dict):
                dir_id = self._new_id("d")
                self.dirs[parent_id].append(FileEntry(
                    id=dir_id, name=name, is_dir=True,
                    parent_id=parent_id))
                self.dirs[dir_id] = []
                self._build(value, dir_id)
            else:
                file_id, size, content = value
                self.dirs[parent_id].append(FileEntry(
                    id=file_id, name=name, size=size, is_dir=False,
                    parent_id=parent_id, modified=1000.0))
                self.contents[file_id] = content

    async def list_dir(self, parent_id: str = "") -> list[FileEntry]:
        parent_id = parent_id or ""
        if parent_id in self.fail_dirs:
            raise RuntimeError("throttle 429")
        return list(self.dirs.get(parent_id, []))

    async def download_text(self, file_id: str, max_bytes: int = 65536) -> str:
        self.calls.append(("download_text", file_id))
        return self.contents[file_id]

    async def ensure_dir(self, name: str, parent_id: str = "") -> FileEntry:
        segments = [s for s in str(name or "").split("/") if s]
        current = parent_id or ""
        entry = FileEntry(id=current, name="", is_dir=True)
        for segment in segments:
            found = next(
                (e for e in self.dirs.get(current, [])
                 if e.is_dir and e.name == segment), None)
            if found is None:
                found = FileEntry(id=self._new_id("d"), name=segment,
                                  is_dir=True, parent_id=current)
                self.dirs.setdefault(current, []).append(found)
                self.dirs[found.id] = []
            entry = found
            current = found.id
        return entry

    def _find(self, file_id: str) -> tuple[str, FileEntry]:
        for parent_id, entries in self.dirs.items():
            for entry in entries:
                if entry.id == file_id:
                    return parent_id, entry
        raise KeyError(file_id)

    async def move_file(self, file_id: str, target_parent_id: str) -> None:
        self.calls.append(("move", file_id, target_parent_id))
        parent_id, entry = self._find(file_id)
        self.dirs[parent_id].remove(entry)
        entry.parent_id = target_parent_id
        self.dirs.setdefault(target_parent_id, []).append(entry)

    async def rename_file(self, file_id: str, new_name: str) -> None:
        self.calls.append(("rename", file_id, new_name))
        _parent, entry = self._find(file_id)
        entry.name = new_name

    async def delete_file(self, file_id: str) -> None:
        self.calls.append(("delete", file_id))
        parent_id, entry = self._find(file_id)
        self.dirs[parent_id].remove(entry)
        self.dirs.pop(file_id, None)


def movie_spec() -> dict:
    return {"电影": {
        "片A {tmdb-101}.strm": ("f-a", 30, "/CloudNAS/光鸭云盘/电影/片A.mkv"),
        "片B {tmdb-102}.strm": ("f-b", 30, "/CloudNAS/光鸭云盘/电影/片B.mkv"),
        "片A {tmdb-101}.chs.srt": ("f-s", 10, "subtitle"),
        ".hidden.strm": ("f-h", 5, "x"),
    }}


@pytest.fixture()
def gy_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def gy_settings(gy_db, tmp_path):
    store = SettingsStore(gy_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


def make_library(db, path: str, lib_type: str = "movies") -> dict:
    lib_id = db.ms_create_library({
        "name": "光鸭电影", "path": path, "lib_type": lib_type})
    return db.ms_get_library(lib_id)


# ---------------------------------------------------------------------------
# API 列表
# ---------------------------------------------------------------------------

async def test_list_guangya_library_recursive(tmp_path):
    prefix = str(tmp_path / "media" / "光鸭云盘")
    library = {"id": 1, "name": "光鸭电影", "path": f"{prefix}/电影"}
    client = FakeGuangyaClient({"电影": {
        "剧集X": {"Season 1": {
            "剧集X S01E01.strm": ("f1", 20, "/src/1.mkv"),
            "剧集X S01E02.strm": ("f2", 20, "/src/2.mkv"),
        }},
        "片A.strm": ("f3", 20, "/src/a.mkv"),
        "片A.chs.srt": ("f4", 10, "sub"),
        ".hidden.strm": ("f5", 5, "x"),
    }})
    listing = await list_guangya_library(client, library, prefix)
    assert listing.media_files == [
        f"{prefix}/电影/剧集X/Season 1/剧集X S01E01.strm",
        f"{prefix}/电影/剧集X/Season 1/剧集X S01E02.strm",
        f"{prefix}/电影/片A.strm",
    ]
    assert listing.subtitles == {
        f"{prefix}/电影": [f"{prefix}/电影/片A.chs.srt"]}
    meta = listing.file_meta[f"{prefix}/电影/片A.strm"]
    assert meta == {"file_id": "f3", "size": 20, "mtime": 1000.0}
    assert listing.dir_count == 3
    assert await listing.fetch_source(
        f"{prefix}/电影/片A.strm") == "/src/a.mkv"


async def test_list_guangya_library_failure_aborts(tmp_path):
    prefix = str(tmp_path / "media" / "光鸭云盘")
    library = {"id": 1, "name": "光鸭电影", "path": f"{prefix}/电影"}
    client = FakeGuangyaClient(movie_spec())
    movie_dir_id = client.dirs[""][0].id
    client.fail_dirs = {movie_dir_id}
    with pytest.raises(GuangyaScanError):
        await list_guangya_library(client, library, prefix)
    # 根目录不存在同样中止
    client2 = FakeGuangyaClient({"别的": {}})
    with pytest.raises(GuangyaScanError):
        await list_guangya_library(client2, library, prefix)


def test_detect_guangya_prefix(gy_settings):
    assert detect_guangya_prefix(
        "/media/光鸭云盘/电影", gy_settings) == "/media/光鸭云盘"
    assert detect_guangya_prefix(
        "/CloudNAS/光鸭云盘/电影", gy_settings) == "/CloudNAS/光鸭云盘"
    assert detect_guangya_prefix("/media/115open/电影", gy_settings) is None
    gy_settings.set("media_guangya_mount_prefix", "/mnt/gy")
    assert detect_guangya_prefix("/mnt/gy/电影", gy_settings) == "/mnt/gy"


# ---------------------------------------------------------------------------
# API 基底映射（/media/光鸭云盘 -> media，/CloudNAS/光鸭云盘 -> 根）
# ---------------------------------------------------------------------------

def test_guangya_api_base_mapping(gy_settings):
    # 默认映射（config 默认 JSON 已种子）
    assert guangya_api_base("/media/光鸭云盘", gy_settings) == "media"
    assert guangya_api_base("/CloudNAS/光鸭云盘", gy_settings) == ""
    assert guangya_api_base("/media/光鸭云盘") == "media"
    assert guangya_api_base("/mnt/unknown", gy_settings) == ""
    # 自定义 JSON 覆盖/扩展
    gy_settings.set("media_guangya_api_bases", json.dumps(
        {"/mnt/gy": "cloud/media", "/media/光鸭云盘": ""}))
    assert guangya_api_base("/mnt/gy", gy_settings) == "cloud/media"
    assert guangya_api_base("/media/光鸭云盘", gy_settings) == ""
    assert guangya_api_base("/CloudNAS/光鸭云盘", gy_settings) == ""
    # 非法 JSON 回退默认映射
    gy_settings.set("media_guangya_api_bases", "not-json")
    assert guangya_api_bases(gy_settings)["/media/光鸭云盘"] == "media"


async def test_list_guangya_library_media_base(gy_settings):
    # API 根含 media/ 与 来自：分享，另在根放同名诱饵目录
    client = FakeGuangyaClient({
        "media": {"纪录片": {
            "地球脉动.strm": ("f-doc", 30, "/src/doc.mkv")}},
        "纪录片": {"诱饵.strm": ("f-decoy", 30, "/src/decoy.mkv")},
        "来自：分享": {},
    })
    library = {"id": 4, "name": "纪录片",
               "path": "/media/光鸭云盘/纪录片"}
    listing = await list_guangya_library(
        client, library, "/media/光鸭云盘", settings=gy_settings)
    assert listing.media_files == ["/media/光鸭云盘/纪录片/地球脉动.strm"]
    assert listing.file_meta[
        "/media/光鸭云盘/纪录片/地球脉动.strm"]["file_id"] == "f-doc"


async def test_list_watch_files_cloudnas_root_base(gy_settings, tmp_path):
    task = gy_task(tmp_path)
    client = FakeGuangyaClient({
        "media": {"来自：分享": {"诱饵.mkv": ("f-decoy", 1, "")}},
        "来自：分享": {"新片.2024.mkv": ("f-new", 100, "")},
    })
    files, dir_index = await list_watch_files(
        client, task, "/CloudNAS/光鸭云盘", settings=gy_settings)
    assert [f["file_id"] for f in files] == ["f-new"]
    assert files[0]["path"] == "/CloudNAS/光鸭云盘/来自：分享/新片.2024.mkv"
    assert "/CloudNAS/光鸭云盘/来自：分享" in dir_index


async def test_resolve_missing_base_raises(gy_settings):
    client = FakeGuangyaClient({"来自：分享": {}})
    with pytest.raises(GuangyaScanError) as excinfo:
        await _resolve_dir_id(client, "纪录片", api_base="media")
    message = str(excinfo.value)
    assert "基底" in message and "media" in message and "纪录片" in message
    library = {"id": 4, "name": "纪录片",
               "path": "/media/光鸭云盘/纪录片"}
    with pytest.raises(GuangyaScanError) as excinfo2:
        await list_guangya_library(
            client, library, "/media/光鸭云盘", settings=gy_settings)
    assert "基底" in str(excinfo2.value)


async def test_compare_guangya_library_media_base(tmp_path, gy_settings):
    prefix_path = tmp_path / "media" / "光鸭云盘"
    lib_path = prefix_path / "电影"
    lib_path.mkdir(parents=True)
    (lib_path / "片A {tmdb-101}.strm").write_text("x" * 30, encoding="utf-8")
    (lib_path / "片B {tmdb-102}.strm").write_text("x" * 30, encoding="utf-8")
    gy_settings.set("media_guangya_api_bases", json.dumps(
        {str(prefix_path): "media"}))
    library = {"id": 7, "name": "光鸭电影", "path": str(lib_path)}
    client = FakeGuangyaClient({"media": {"电影": {
        "片A {tmdb-101}.strm": ("f-a", 30, "/src/a.mkv"),
        "片B {tmdb-102}.strm": ("f-b", 30, "/src/b.mkv"),
    }}})
    report = await compare_guangya_library(
        client, library, str(prefix_path), settings=gy_settings)
    assert report["api_base"] == "media"
    assert report["consistent"] is True
    assert report["api_count"] == report["mount_count"] == 2


def _fake_tree_paths(client) -> dict[str, str]:
    """假客户端目录树 path -> id（path 以 / 连接，根为 ""）。"""
    paths = {"": ""}
    queue = [""]
    while queue:
        parent = queue.pop(0)
        for entry in client.dirs.get(paths[parent], []):
            if entry.is_dir:
                path = f"{parent}/{entry.name}" if parent else entry.name
                paths[path] = entry.id
                queue.append(path)
    return paths


async def test_archive_api_media_base_no_duplicate(tmp_path, gy_settings):
    task = {
        "id": 1, "name": "GY",
        "watch_dir": "/media/光鸭云盘/来自：分享",
        "target_root": "/media/光鸭云盘/电影",
        "strm_root": str(tmp_path / "strm" / "电影"),
        "dry_run": 0, "enabled": 1, "delete_empty_dir": 1,
    }
    client = FakeGuangyaClient({"media": {
        "来自：分享": {"新片.2024.mkv": ("f-new", 100, "")},
        "电影": {},
    }})
    result = await archive_file_api(
        task, "/media/光鸭云盘/来自：分享/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/media/光鸭云盘",
        settings=gy_settings)
    assert result["status"] == "success", result
    paths = _fake_tree_paths(client)
    assert "media/电影" in paths
    assert not any(p.startswith("media/media") for p in paths)
    # 根目录未新建 电影/来自：分享（目标在基底 media 之下）
    assert {e.name for e in client.dirs[""]} == {"media"}
    target_name = Path(result["target_path"]).name
    rel_parent = "/".join(Path(result["target_path"]).parent.parts[3:])
    landed_dir = f"media/{rel_parent}"
    assert landed_dir in paths
    landed = client.dirs[paths[landed_dir]]
    assert [e.name for e in landed] == [target_name]


async def test_archive_api_missing_base_fails(tmp_path, gy_settings):
    task = {
        "id": 1, "name": "GY",
        "watch_dir": "/media/光鸭云盘/来自：分享",
        "target_root": "/media/光鸭云盘/电影",
        "strm_root": str(tmp_path / "strm" / "电影"),
        "dry_run": 0, "enabled": 1, "delete_empty_dir": 1,
    }
    client = FakeGuangyaClient({"来自：分享": {
        "新片.2024.mkv": ("f-new", 100, "")}})
    result = await archive_file_api(
        task, "/media/光鸭云盘/来自：分享/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/media/光鸭云盘",
        settings=gy_settings)
    assert result["status"] == "failed"
    assert "基底" in result["error"]
    assert not Path(result["strm_path"]).exists()
    # 基底未被创建
    assert {e.name for e in client.dirs[""]} == {"来自：分享"}


# ---------------------------------------------------------------------------
# 扫描双模式一致 + 增量/防误删
# ---------------------------------------------------------------------------

async def test_api_scan_matches_mount_scan(gy_db, tmp_path):
    prefix_path = tmp_path / "media" / "光鸭云盘"
    lib_path = prefix_path / "电影"
    lib_path.mkdir(parents=True)
    for name, content in (
            ("片A {tmdb-101}.strm", "/CloudNAS/光鸭云盘/电影/片A.mkv"),
            ("片B {tmdb-102}.strm", "/CloudNAS/光鸭云盘/电影/片B.mkv")):
        (lib_path / name).write_text(content, encoding="utf-8")
    (lib_path / "片A {tmdb-101}.chs.srt").write_text("sub", encoding="utf-8")

    library = make_library(gy_db, str(lib_path))
    mount_report = await scan_library_async(
        gy_db, library, tmp_path / "data", download_images=False)
    mount_paths = {
        r["path"] for r in gy_db.query_all(
            "SELECT path FROM ms_items WHERE library_id=?",
            (library["id"],))}
    assert mount_report["movies"] == 2

    # API 模式在新库上跑同一夹具，条目集合应一致
    db2 = Database(tmp_path / "test2.db")
    try:
        library2 = make_library(db2, str(lib_path))
        client = FakeGuangyaClient(movie_spec())
        listing = await list_guangya_library(
            client, library2, str(prefix_path))
        api_report = await scan_library_async(
            db2, library2, tmp_path / "data2", download_images=False,
            api_listing=listing)
        api_paths = {
            r["path"] for r in db2.query_all(
                "SELECT path FROM ms_items WHERE library_id=?",
                (library2["id"],))}
        assert api_paths == mount_paths
        assert api_report["mode"] == "api"
        assert api_report["movies"] == 2
        assert api_report["subtitles"] == 1
        item = db2.ms_find_item_by_path(
            library2["id"], str(lib_path / "片A {tmdb-101}.strm"))
        assert item["cloud_file_id"] == "f-a"
        assert item["file_size"] == 30
        assert item["source_path"] == "/CloudNAS/光鸭云盘/电影/片A.mkv"
        # 增量第二轮：未变化的 STRM 不再下载
        downloads_before = len(
            [c for c in client.calls if c[0] == "download_text"])
        listing2 = await list_guangya_library(
            client, library2, str(prefix_path))
        await scan_library_async(
            db2, library2, tmp_path / "data2", download_images=False,
            api_listing=listing2)
        downloads_after = len(
            [c for c in client.calls if c[0] == "download_text"])
        assert downloads_after == downloads_before
        # 大小变化后重新下载源
        client._find("f-a")[1].size = 99
        client.contents["f-a"] = "/CloudNAS/光鸭云盘/电影/片A新.mkv"
        listing3 = await list_guangya_library(
            client, library2, str(prefix_path))
        await scan_library_async(
            db2, library2, tmp_path / "data2", download_images=False,
            api_listing=listing3)
        item = db2.ms_find_item_by_path(
            library2["id"], str(lib_path / "片A {tmdb-101}.strm"))
        assert item["source_path"] == "/CloudNAS/光鸭云盘/电影/片A新.mkv"
        assert item["file_size"] == 99
    finally:
        db2.close()


async def test_api_scan_two_round_missing_delete(gy_db, tmp_path):
    prefix_path = tmp_path / "media" / "光鸭云盘"
    lib_path = prefix_path / "电影"
    library = make_library(gy_db, str(lib_path))
    client = FakeGuangyaClient(movie_spec())
    listing = await list_guangya_library(client, library, str(prefix_path))
    await scan_library_async(
        gy_db, library, tmp_path / "data", download_images=False,
        api_listing=listing)
    assert gy_db.ms_count_items(library["id"]) == 2
    # 文件消失：第一轮只标记不删，第二轮才删
    await client.delete_file("f-b")
    listing = await list_guangya_library(client, library, str(prefix_path))
    report = await scan_library_async(
        gy_db, library, tmp_path / "data", download_images=False,
        api_listing=listing)
    assert report["deleted"] == 0
    assert report["missing_pending"] == 1
    assert gy_db.ms_count_items(library["id"]) == 2
    listing = await list_guangya_library(client, library, str(prefix_path))
    report = await scan_library_async(
        gy_db, library, tmp_path / "data", download_images=False,
        api_listing=listing)
    assert report["deleted"] == 1
    assert gy_db.ms_count_items(library["id"]) == 1


async def test_runtime_api_failure_keeps_items(
        gy_db, gy_settings, tmp_path):
    from app.mediaserver.runtime import MediaServerRuntime

    prefix_path = tmp_path / "media" / "光鸭云盘"
    lib_path = prefix_path / "电影"
    gy_settings.set("media_guangya_mount_prefix", str(prefix_path))
    library = make_library(gy_db, str(lib_path))
    gy_db.ms_upsert_item({
        "library_id": library["id"], "type": "movie", "name": "存量",
        "path": str(lib_path / "存量.strm"), "source_path": "/src/x.mkv"})
    runtime = MediaServerRuntime(gy_db, gy_settings, tmp_path / "data")

    class FailingClient:
        async def list_dir(self, parent_id=""):
            raise RuntimeError("throttle 429")

    runtime._guangya_client = lambda: FailingClient()
    report = await runtime._scan_and_wait(library["id"])
    assert report["status"] == "error"
    assert report["deleted"] == 0
    assert gy_db.ms_count_items(library["id"]) == 1
    # 关掉 API 扫描后回退挂载（路径不存在 -> 挂载模式报错，仍不删）
    gy_settings.set("media_scan_api_guangya", "0")
    report = await runtime._scan_and_wait(library["id"])
    assert report["mode"] == "mount"
    assert gy_db.ms_count_items(library["id"]) == 1


# ---------------------------------------------------------------------------
# GuangyaClient 文件操作接口
# ---------------------------------------------------------------------------

def _guangya_client_with_transport(handler, gy_settings):
    transport = httpx.MockTransport(handler)
    return GuangyaClient(gy_settings, transport=transport)


async def test_client_move_rename_delete_endpoints(gy_settings):
    gy_settings.set_secret("guangya_access_token", "tok")
    gy_settings.set("guangya_token_expires_at", "9999999999")
    seen: list[tuple[str, dict]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content or b"{}")
        seen.append((request.url.path, body))
        if request.url.path.endswith("get_task_status"):
            return httpx.Response(200, json={
                "code": 0, "data": {"status": 2}})
        if request.url.path.endswith("delete_file"):
            return httpx.Response(200, json={
                "code": 0, "data": {"taskId": "t-1"}})
        return httpx.Response(200, json={"code": 0, "data": {}})

    client = _guangya_client_with_transport(handler, gy_settings)
    await client.move_file("f1", "d9")
    await client.rename_file("f1", "新名.mkv")
    await client.delete_file("f1")
    paths = [p for p, _b in seen]
    assert "/nd.bizuserres.s/v1/file/move_file" in paths
    assert "/nd.bizuserres.s/v1/file/rename" in paths
    assert "/nd.bizuserres.s/v1/file/delete_file" in paths
    assert "/nd.bizuserres.s/v1/get_task_status" in paths  # 删除任务轮询
    move_body = dict(seen)["/nd.bizuserres.s/v1/file/move_file"]
    assert move_body == {"fileIds": ["f1"], "parentId": "d9"}
    rename_body = dict(seen)["/nd.bizuserres.s/v1/file/rename"]
    assert rename_body == {"fileId": "f1", "newName": "新名.mkv"}
    with pytest.raises(Exception):
        await client.rename_file("f1", "  ")
    await client.aclose()


async def test_client_list_dir_pagination(gy_settings):
    gy_settings.set_secret("guangya_access_token", "tok")
    gy_settings.set("guangya_token_expires_at", "9999999999")
    pages = {0: 100, 1: 100, 2: 5}

    def handler(request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content or b"{}")
        page = int(body.get("page") or 0)
        count = pages.get(page, 0)
        items = [{
            "fileId": f"f{page}-{i}", "fileName": f"文件{page}-{i}.mkv",
            "resType": 1, "fileSize": 10, "updateTime": 1700000000000,
        } for i in range(count)]
        return httpx.Response(200, json={
            "code": 0, "data": {"list": items, "total": 205}})

    client = _guangya_client_with_transport(handler, gy_settings)
    entries = await client.list_dir("d1")
    assert len(entries) == 205
    assert entries[0].modified == 1700000000.0  # 毫秒折算
    await client.aclose()


# ---------------------------------------------------------------------------
# GY 归档 API 模式
# ---------------------------------------------------------------------------

def gy_task(tmp_path, dry_run=0):
    return {
        "id": 1, "name": "GY",
        "watch_dir": "/CloudNAS/光鸭云盘/来自：分享",
        "target_root": "/CloudNAS/光鸭云盘/电影",
        "strm_root": str(tmp_path / "strm" / "电影"),
        "dry_run": dry_run, "enabled": 1, "delete_empty_dir": 1,
    }


def movie_recognition() -> Recognition:
    from app.parser import ParsedMedia

    return Recognition(
        parsed=ParsedMedia(title="新片", year=2024, media_type_hint="movie"),
        match=TMDBMatch(id=555, title="新片", year=2024,
                        media_type="movie"),
        confidence=0.99, used_ai=False, season=None, episode=None, note="")


async def test_archive_api_dry_run_no_mutation(tmp_path):
    task = gy_task(tmp_path, dry_run=1)
    client = FakeGuangyaClient({"来自：分享": {
        "新片.2024.mkv": ("f-new", 100, "")}})
    result = await archive_file_api(
        task, "/CloudNAS/光鸭云盘/来自：分享/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/CloudNAS/光鸭云盘")
    assert result["status"] == "dry_run"
    assert result["target_path"].startswith("/CloudNAS/光鸭云盘/电影/")
    assert result["target_path"].endswith(".mkv")
    assert client.calls == []
    assert not Path(result["strm_path"]).exists()


async def test_archive_api_move_rename_and_strm(tmp_path):
    task = gy_task(tmp_path, dry_run=0)
    client = FakeGuangyaClient({"来自：分享": {
        "新片.2024.mkv": ("f-new", 100, "")}, "电影": {}})
    result = await archive_file_api(
        task, "/CloudNAS/光鸭云盘/来自：分享/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/CloudNAS/光鸭云盘")
    assert result["status"] == "success", result
    target_name = Path(result["target_path"]).name
    assert target_name != "新片.2024.mkv"  # 归档命名生效 -> 触发重命名
    ops = [c[0] for c in client.calls]
    assert ops == ["move", "rename"]
    strm = Path(result["strm_path"])
    assert strm.is_file()
    assert strm.read_text(encoding="utf-8") == result["target_path"]
    # 文件已落到目标目录且改名（目标目录按计划路径逐段定位）
    rel_parent = Path(result["target_path"]).parent.parts[3:]
    current = ""
    for segment in rel_parent:
        current = next(
            e.id for e in client.dirs[current]
            if e.is_dir and e.name == segment)
    landed = client.dirs[current]
    assert [e.name for e in landed] == [target_name]
    # 重复归档同一目标：冲突跳过
    client.dirs[""].append(FileEntry(
        id="d-share2", name="来自：分享2", is_dir=True))
    client.dirs["d-share2"] = [FileEntry(
        id="f-dup", name="新片.2024.mkv", size=100, parent_id="d-share2")]
    result2 = await archive_file_api(
        task, "/CloudNAS/光鸭云盘/来自：分享/新片.2024.mkv", "f-dup",
        movie_recognition(), client, "/CloudNAS/光鸭云盘")
    assert result2["status"] == "skipped_conflict"


async def test_archive_api_move_failure_removes_strm(tmp_path):
    task = gy_task(tmp_path, dry_run=0)
    client = FakeGuangyaClient({"来自：分享": {
        "新片.2024.mkv": ("f-new", 100, "")}, "电影": {}})

    async def failing_move(file_id, target_parent_id):
        raise RuntimeError("光鸭移动失败")

    client.move_file = failing_move
    result = await archive_file_api(
        task, "/CloudNAS/光鸭云盘/来自：分享/新片.2024.mkv", "f-new",
        movie_recognition(), client, "/CloudNAS/光鸭云盘")
    assert result["status"] == "failed"
    assert not Path(result["strm_path"]).exists()


async def test_scan_candidates_api_stability(gy_db, tmp_path):
    task = gy_task(tmp_path)
    client = FakeGuangyaClient({"来自：分享": {
        "新片.2024.mkv": ("f-new", 100, ""),
        "说明.txt": ("f-txt", 5, ""),
    }})
    candidates, _dirs = await scan_candidates_api(
        task, gy_db, client, "/CloudNAS/光鸭云盘")
    assert candidates == []  # 首轮只登记
    candidates, _dirs = await scan_candidates_api(
        task, gy_db, client, "/CloudNAS/光鸭云盘")
    assert [c["file_id"] for c in candidates] == ["f-new"]


async def test_compare_archive_plans_consistent(tmp_path, gy_settings):
    watch = tmp_path / "CloudNAS" / "光鸭云盘" / "来自：分享"
    watch.mkdir(parents=True)
    (watch / "新片.2024.mkv").write_bytes(b"x")
    (watch / "另一部.2023.mkv").write_bytes(b"y")
    task = gy_task(tmp_path)
    task["watch_dir"] = str(watch)
    gy_settings.set("media_guangya_mount_prefix",
                    str(tmp_path / "CloudNAS" / "光鸭云盘"))
    client = FakeGuangyaClient({"来自：分享": {
        "新片.2024.mkv": ("f1", 1, ""),
        "另一部.2023.mkv": ("f2", 1, ""),
    }})

    async def recognizer(name, path):
        return movie_recognition()

    report = await compare_archive_plans(task, gy_settings, client,
                                         recognizer)
    assert report["ok"] is True
    assert report["consistent"] is True
    assert report["mount_count"] == report["api_count"] == 2
    # API 侧多一个文件 -> 不一致
    share_id = client.dirs[""][0].id
    client.dirs[share_id].append(FileEntry(
        id="f3", name="多出来的.2022.mkv", size=1, parent_id=share_id))
    report = await compare_archive_plans(task, gy_settings, client,
                                         recognizer)
    assert report["consistent"] is False
    assert report["only_api_count"] == 1


# ---------------------------------------------------------------------------
# 对照报告（媒体库）
# ---------------------------------------------------------------------------

def test_compare_listings_pure():
    api = {"/a.mkv": {"size": 10}, "/b.mkv": {"size": 20},
           "/c.mkv": {"size": 30}}
    mount = {"/a.mkv": {"size": 10}, "/b.mkv": {"size": 21},
             "/d.mkv": {"size": 40}}
    report = compare_listings(api, mount)
    assert report["only_api"] == ["/c.mkv"]
    assert report["only_mount"] == ["/d.mkv"]
    assert report["size_mismatch_count"] == 1
    assert report["consistent"] is False
    assert compare_listings(api, api)["consistent"] is True


async def test_compare_guangya_library(tmp_path):
    prefix_path = tmp_path / "media" / "光鸭云盘"
    lib_path = prefix_path / "电影"
    lib_path.mkdir(parents=True)
    (lib_path / "片A {tmdb-101}.strm").write_text("x" * 30, encoding="utf-8")
    (lib_path / "片B {tmdb-102}.strm").write_text("x" * 31, encoding="utf-8")
    library = {"id": 7, "name": "光鸭电影", "path": str(lib_path)}
    client = FakeGuangyaClient(movie_spec())
    report = await compare_guangya_library(
        client, library, str(prefix_path))
    assert report["api_count"] == 3  # 含字幕
    assert report["mount_count"] == 2
    assert report["only_api_count"] == 1  # 字幕仅 API 侧有（挂载未建）
    assert report["size_mismatch_count"] == 1  # 片B 31 vs 30
    assert report["library_id"] == 7


# ---------------------------------------------------------------------------
# 播放 file_id 优先
# ---------------------------------------------------------------------------

class FakeGuangyaDrive:
    name = "guangya"

    def __init__(self, fail_id=False):
        self.fail_id = fail_id
        self.resolve_calls: list[str] = []

    async def resolve(self, cloud_path):
        self.resolve_calls.append(cloud_path)
        from app.playback.drives.base import FileRef

        return FileRef(drive="guangya", cloud_path=cloud_path,
                       file_id="resolved-id")

    async def direct_url(self, ref, ua=""):
        from app.playback.drives.base import DirectUrl, DriveError

        if ref.file_id != "resolved-id" and self.fail_id:
            raise DriveError("file_id 取链失败", kind="not_found")
        return DirectUrl(url=f"https://cdn.example/{ref.file_id}",
                         ttl_seconds=3600)


async def test_playback_prefers_cloud_file_id(gy_db):
    drive = FakeGuangyaDrive()
    decision = await resolve_source_direct_url(
        "/CloudNAS/光鸭云盘/电影/片A.mkv", "[]", "UA",
        cache=DirectUrlCache(gy_db), drives={"guangya": drive},
        cloud_file_id="f-a")
    assert decision.action == "redirect"
    assert decision.url == "https://cdn.example/f-a"
    assert drive.resolve_calls == []  # 未走路径解析


async def test_playback_file_id_failure_falls_back_to_mapping(gy_db):
    drive = FakeGuangyaDrive(fail_id=True)
    mappings = json.dumps([{
        "from": "/CloudNAS/光鸭云盘/", "to": "", "drive": "guangya"}])
    decision = await resolve_source_direct_url(
        "/CloudNAS/光鸭云盘/电影/片A.mkv", mappings, "UA",
        cache=DirectUrlCache(gy_db), drives={"guangya": drive},
        cloud_file_id="f-a")
    assert decision.action == "redirect"
    assert decision.url == "https://cdn.example/resolved-id"
    assert drive.resolve_calls  # 回落路径解析


# ---------------------------------------------------------------------------
# 设置中心开关与对照入口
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


def test_settings_guangya_toggles(app, client):
    html = client.get("/settings").text
    assert 'name="media_scan_api_guangya"' in html
    panel = client.get("/media-server").text
    assert 'action="/settings/media-server/guangya-compare"' in panel
    assert 'name="archive_api_guangya"' in html
    assert 'action="/settings/archive-trigger/gy-compare"' in html
    # 关闭 API 扫描并改前缀
    resp = client.post(
        "/settings/media-server/save",
        data={
            "media_server_enabled": "1", "media_server_port": "8140",
            "media_server_name": "Tesee", "media_auto_scan_hours": "6",
            "media_guangya_mount_prefix": "/mnt/gy",
            "media_scan_api_guangya_present": "1",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert app.state.settings.get("media_scan_api_guangya") == "0"
    assert app.state.settings.get("media_guangya_mount_prefix") == "/mnt/gy"
    # 坏前缀被拒绝
    resp = client.post(
        "/settings/media-server/save",
        data={
            "media_server_enabled": "1", "media_server_port": "8140",
            "media_guangya_mount_prefix": "relative/path",
            "media_scan_api_guangya_present": "1",
            "media_scan_api_guangya": "1",
        }, follow_redirects=False)
    assert "err=" in resp.headers["location"]
    # 归档 API 开关
    resp = client.post(
        "/settings/archive-trigger/save",
        data={
            "cd2_webhook_forward_url": "",
            "cd2_path_prefix_map": '{"/115open": "/CloudNAS/115open"}',
            "archive_api_guangya_present": "1",
            "archive_api_guangya": "1",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get("archive_api_guangya") == "1"


def test_settings_compare_endpoints(app, client):
    resp = client.post(
        "/settings/media-server/guangya-compare", follow_redirects=False)
    assert resp.status_code == 303
    status = client.get(
        "/settings/media-server/guangya-compare/status").json()
    assert "running" in status
    resp = client.post(
        "/settings/archive-trigger/gy-compare", follow_redirects=False)
    assert resp.status_code == 303
    status = client.get(
        "/settings/archive-trigger/gy-compare/status").json()
    assert "running" in status


def test_guangya_entry_is_dir_uses_restype_only():
    """真实条目回归：mkv resType=1/fileType=2 是文件不是目录。"""
    from app.tesee.clients.guangya import _entry_from_own, _entry_from_share

    mkv = {"fileId": "1", "fileName": "a.mkv", "fileSize": 1120229268,
           "dirType": 1, "resType": 1, "fileType": 2}
    folder = {"fileId": "2", "fileName": "media", "dirType": 1, "resType": 2}
    assert _entry_from_own(mkv).is_dir is False
    assert _entry_from_own(folder).is_dir is True
    assert _entry_from_share(mkv).is_dir is False
    assert _entry_from_share(folder).is_dir is True
    assert _entry_from_share({**mkv, "isDir": True}).is_dir is True
