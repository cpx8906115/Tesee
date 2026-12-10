"""媒体服务端自动扫描测试：刷新通知接口/API Key/防抖与 pending/
定时增量扫描/负载保护/扫描互斥。

扫描器以假件替换（记录调用、可阻塞、可造新条目），只验证触发与
协调语义，不重复扫描器自身的入库逻辑（test_mediaserver_scan 覆盖）。
"""

from __future__ import annotations

import asyncio
import hashlib
import socket
import time

import pytest
from fastapi.testclient import TestClient

from app.mediaserver import build_runtime
from app.mediaserver import runtime as runtime_mod
from app.mediaserver.emby_api import make_emby_app
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)

PASSWORD = "secret123"


class FakeScanner:
    """假扫描器：记录调用与并发峰值，可用事件阻塞，可造新条目。"""

    def __init__(self, db=None, add_item_for: dict[int, str] | None = None):
        self.calls: list[int] = []
        self.active = 0
        self.max_active = 0
        self.active_by_lib: dict[int, int] = {}
        self.max_active_by_lib: dict[int, int] = {}
        self.gate: asyncio.Event | None = None
        self.db = db
        self.add_item_for = add_item_for or {}

    async def __call__(self, db, library, data_dir, root=None,
                       listing=None, **kwargs):
        # 逐根流水线接缝：scan_root_async(db, library, data_dir, root, ...)
        library_id = int(library["id"])
        self.calls.append(library_id)
        self.active += 1
        self.max_active = max(self.max_active, self.active)
        self.active_by_lib[library_id] = \
            self.active_by_lib.get(library_id, 0) + 1
        self.max_active_by_lib[library_id] = max(
            self.max_active_by_lib.get(library_id, 0),
            self.active_by_lib[library_id])
        try:
            if self.gate is not None:
                await self.gate.wait()
            seen_paths: list[str] = []
            playable_ids: list[int] = []
            name = self.add_item_for.pop(library_id, None)
            if name and self.db is not None:
                item_id = self.db.ms_upsert_item({
                    "library_id": library_id, "type": "movie",
                    "name": name,
                    "path": f"{library['path']}/{name}.strm",
                })
                seen_paths.append(f"{library['path']}/{name}.strm")
                playable_ids.append(int(item_id))
            return {
                "status": "done", "root": root,
                "seen_paths": seen_paths,
                "playable_ids": playable_ids,
                "subtitle_mapping": {},
                "scanned_files": 1, "movies": 1, "series": 0,
                "seasons": 0, "episodes": 0, "subtitles": 0,
                "images": 0, "series_ids": [], "season_ids": [],
            }
        finally:
            self.active -= 1
            self.active_by_lib[library_id] -= 1

    def finalize(self, db, library_id, seen_paths, mount_roots,
                 api_roots, subtitle_mapping, playable_ids):
        return 0, 0


@pytest.fixture()
def fake_scanner(ms_runtime, monkeypatch):
    scanner = FakeScanner(db=ms_runtime.db)
    monkeypatch.setattr(
        "app.mediaserver.scanner.scan_root_async", scanner)
    monkeypatch.setattr(
        "app.mediaserver.scanner.finalize_scan_deletions",
        scanner.finalize)
    ms_runtime.media_updated_debounce_sec = 0.05
    return scanner


@pytest.fixture()
def emby_auto(ms_runtime, fake_scanner, tmp_path):
    movies_root = tmp_path / "movies"
    tv_root = tmp_path / "tv"
    movies_root.mkdir()
    tv_root.mkdir()
    movie_lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(movies_root), "lib_type": "movies"})
    tv_lib = ms_runtime.db.ms_create_library({
        "name": "剧集", "path": str(tv_root), "lib_type": "tvshows"})
    admin = ms_runtime.db.ms_create_user({
        "name": "davide", "password": PASSWORD, "is_admin": 1})
    with TestClient(make_emby_app(ms_runtime)) as client:
        yield client, ms_runtime, fake_scanner, movie_lib, tv_lib, admin


def _auth(client):
    resp = client.post("/Users/AuthenticateByName",
                       json={"Username": "davide", "Pw": PASSWORD})
    assert resp.status_code == 200, resp.text
    return resp.json()["AccessToken"]


def _wait_for(predicate, timeout=5.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        time.sleep(0.02)
    return predicate()


def _wait_scan_done(runtime, library_id):
    return _wait_for(
        lambda: (runtime.scan_status()["libraries"]
                 .get(str(library_id), {}).get("status") == "done"))


# ---------------------------------------------------------------------------
# 刷新通知接口：鉴权与触发
# ---------------------------------------------------------------------------

def test_refresh_requires_auth(emby_auto):
    client, _rt, scanner, movie_lib, _tv, _admin = emby_auto
    assert client.post("/Library/Refresh").status_code == 401
    assert client.post(
        "/Library/Refresh",
        headers={"X-Emby-Token": "bogus"}).status_code == 401
    assert client.post(
        "/Library/Media/Updated", json={"Updates": []}).status_code == 401
    assert client.post(f"/Items/lib-{movie_lib}/Refresh").status_code == 401
    assert scanner.calls == []


def test_library_refresh_scans_all_with_user_token(emby_auto):
    client, runtime, scanner, movie_lib, tv_lib, _admin = emby_auto
    token = _auth(client)
    resp = client.post("/Library/Refresh", headers={"X-Emby-Token": token})
    assert resp.status_code == 204
    assert _wait_for(lambda: sorted(scanner.calls) == [movie_lib, tv_lib])
    assert _wait_scan_done(runtime, movie_lib)
    assert _wait_scan_done(runtime, tv_lib)
    # /emby 前缀双挂载同样可用
    scanner.calls.clear()
    resp = client.post(
        "/emby/Library/Refresh", headers={"X-Emby-Token": token})
    assert resp.status_code == 204
    assert _wait_for(lambda: sorted(scanner.calls) == [movie_lib, tv_lib])


def test_refresh_with_api_key_header_and_query(emby_auto):
    client, runtime, scanner, movie_lib, tv_lib, _admin = emby_auto
    _key_id, raw_key = runtime.db.ms_create_api_key("external-tool")
    resp = client.post(
        "/Library/Refresh", headers={"X-Emby-Token": raw_key})
    assert resp.status_code == 204
    assert _wait_for(lambda: sorted(scanner.calls) == [movie_lib, tv_lib])
    scanner.calls.clear()
    resp = client.post(f"/Library/Refresh?api_key={raw_key}")
    assert resp.status_code == 204
    assert _wait_for(lambda: sorted(scanner.calls) == [movie_lib, tv_lib])


def test_media_updated_maps_paths_to_libraries(emby_auto, tmp_path):
    client, runtime, scanner, movie_lib, tv_lib, _admin = emby_auto
    _key_id, raw_key = runtime.db.ms_create_api_key("external-tool")
    headers = {"X-Emby-Token": raw_key}
    resp = client.post("/Library/Media/Updated", headers=headers, json={
        "Updates": [{
            "Path": str(tmp_path / "tv" / "新剧" / "S01E01.strm"),
            "UpdateType": "Created",
        }],
    })
    assert resp.status_code == 204
    assert _wait_for(lambda: scanner.calls == [tv_lib])
    assert _wait_scan_done(runtime, tv_lib)
    time.sleep(0.15)  # 防抖窗口已过，确认电影库未被误扫
    assert scanner.calls == [tv_lib]

    # 未知路径：扫全部
    scanner.calls.clear()
    resp = client.post("/Library/Media/Updated", headers=headers, json={
        "Updates": [{"Path": "/elsewhere/x.strm", "UpdateType": "Created"}],
    })
    assert resp.status_code == 204
    assert _wait_for(lambda: sorted(scanner.calls) == [movie_lib, tv_lib])


def test_media_updated_debounce_coalesces(emby_auto, tmp_path):
    client, runtime, scanner, movie_lib, _tv, _admin = emby_auto
    runtime.media_updated_debounce_sec = 0.25
    _key_id, raw_key = runtime.db.ms_create_api_key("external-tool")
    headers = {"X-Emby-Token": raw_key}
    for i in range(3):
        resp = client.post("/Library/Media/Updated", headers=headers, json={
            "Updates": [{
                "Path": str(tmp_path / "movies" / f"片{i}.strm"),
                "UpdateType": "Created",
            }],
        })
        assert resp.status_code == 204
    # 窗口内三次通知只触发一次扫描
    assert _wait_for(lambda: scanner.calls == [movie_lib])
    assert _wait_scan_done(runtime, movie_lib)
    time.sleep(0.3)
    assert scanner.calls == [movie_lib]
    # 窗口结束后再通知：再触发一次
    client.post("/Library/Media/Updated", headers=headers, json={
        "Updates": [{
            "Path": str(tmp_path / "movies" / "片9.strm"),
            "UpdateType": "Created",
        }],
    })
    assert _wait_for(lambda: scanner.calls == [movie_lib, movie_lib])


def test_item_refresh_library_and_item(emby_auto):
    client, runtime, scanner, movie_lib, tv_lib, _admin = emby_auto
    token = _auth(client)
    headers = {"X-Emby-Token": token}
    resp = client.post(f"/Items/lib-{tv_lib}/Refresh", headers=headers)
    assert resp.status_code == 204
    assert _wait_for(lambda: scanner.calls == [tv_lib])

    item_id = runtime.db.ms_upsert_item({
        "library_id": movie_lib, "type": "movie", "name": "某片",
        "path": "/movies/某片.strm"})
    scanner.calls.clear()
    resp = client.post(f"/Items/{item_id}/Refresh", headers=headers)
    assert resp.status_code == 204
    assert _wait_for(lambda: scanner.calls == [movie_lib])

    resp = client.post("/Items/999999/Refresh", headers=headers)
    assert resp.status_code == 404
    resp = client.post("/Items/lib-999999/Refresh", headers=headers)
    assert resp.status_code == 404


def test_refresh_pending_rerun_once(emby_auto, monkeypatch):
    import threading

    client, runtime, scanner, movie_lib, _tv, _admin = emby_auto
    token = _auth(client)
    headers = {"X-Emby-Token": token}
    # TestClient 事件循环在独立线程：用 threading.Event 门控（轮询等待）
    release = threading.Event()

    async def gated(db, library, data_dir, root=None, listing=None,
                    **kwargs):
        library_id = int(library["id"])
        scanner.calls.append(library_id)
        scanner.active_by_lib[library_id] = \
            scanner.active_by_lib.get(library_id, 0) + 1
        scanner.max_active_by_lib[library_id] = max(
            scanner.max_active_by_lib.get(library_id, 0),
            scanner.active_by_lib[library_id])
        try:
            while not release.is_set():
                await asyncio.sleep(0.01)
            return {"status": "done", "root": root, "seen_paths": [],
                    "playable_ids": [], "subtitle_mapping": {},
                    "scanned_files": 0, "movies": 0, "series": 0,
                    "seasons": 0, "episodes": 0, "subtitles": 0,
                    "images": 0, "series_ids": [], "season_ids": []}
        finally:
            scanner.active_by_lib[library_id] -= 1

    monkeypatch.setattr(
        "app.mediaserver.scanner.scan_root_async", gated)
    assert client.post(
        "/Library/Refresh", headers=headers).status_code == 204
    assert _wait_for(lambda: scanner.calls.count(movie_lib) == 1)
    # 扫描中重复通知两次：只标记 pending，结束后补跑一次
    assert client.post(
        "/Library/Refresh", headers=headers).status_code == 204
    assert client.post(
        f"/Items/lib-{movie_lib}/Refresh",
        headers=headers).status_code == 204
    release.set()
    assert _wait_for(lambda: scanner.calls.count(movie_lib) == 2)
    assert _wait_scan_done(runtime, movie_lib)
    time.sleep(0.2)
    assert scanner.calls.count(movie_lib) == 2
    # 同一库从不并发（不同库并行允许）
    assert scanner.max_active_by_lib[movie_lib] == 1


def test_refresh_license_locked_403(ms_runtime, fake_scanner):
    class DeniedLicense:
        def feature_allowed(self, feature):
            return False

    ms_runtime.license_manager = DeniedLicense()
    _key_id, raw_key = ms_runtime.db.ms_create_api_key("MP")
    with TestClient(make_emby_app(ms_runtime)) as client:
        resp = client.post(
            "/Library/Refresh", headers={"X-Emby-Token": raw_key})
        assert resp.status_code == 403
        resp = client.post(
            "/Library/Media/Updated",
            headers={"X-Emby-Token": raw_key}, json={"Updates": []})
        assert resp.status_code == 403
    assert fake_scanner.calls == []


# ---------------------------------------------------------------------------
# API Key 生命周期
# ---------------------------------------------------------------------------

def test_api_key_lifecycle_and_secrecy(emby_auto, caplog):
    client, runtime, scanner, movie_lib, _tv, _admin = emby_auto
    key_id, raw_key = runtime.db.ms_create_api_key("external-tool")
    # 明文不落库：库中只有 sha256 哈希
    rows = runtime.db.query_all("SELECT * FROM ms_api_keys")
    assert len(rows) == 1
    assert raw_key not in str(rows[0].values())
    assert rows[0]["key_hash"] == hashlib.sha256(
        raw_key.encode("utf-8")).hexdigest()
    assert rows[0]["last_used_at"] in (None, "")

    with caplog.at_level("DEBUG"):
        resp = client.post(
            f"/Items/lib-{movie_lib}/Refresh",
            headers={"X-Emby-Token": raw_key})
        assert resp.status_code == 204
        assert _wait_for(lambda: scanner.calls == [movie_lib])
        listed = runtime.db.ms_list_api_keys()
        assert listed[0]["last_used_at"]
        assert "key_hash" not in listed[0]
        assert runtime.db.ms_revoke_api_key(key_id) is True
        resp = client.post(
            "/Library/Refresh", headers={"X-Emby-Token": raw_key})
        assert resp.status_code == 401
    assert raw_key not in caplog.text


def test_api_key_acts_as_admin_for_reads(emby_auto):
    client, runtime, _scanner, _ml, _tv, admin = emby_auto
    _key_id, raw_key = runtime.db.ms_create_api_key("external-tool")
    resp = client.get(f"/Users/{admin}/Views?api_key={raw_key}")
    assert resp.status_code == 200
    assert resp.json()["TotalRecordCount"] == 2


# ---------------------------------------------------------------------------
# 定时增量扫描
# ---------------------------------------------------------------------------

async def test_auto_scan_once_counts_added(ms_runtime, fake_scanner,
                                           monkeypatch):
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 0.5)
    lib1 = ms_runtime.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    lib2 = ms_runtime.db.ms_create_library({
        "name": "剧集", "path": "/tv", "lib_type": "tvshows"})
    fake_scanner.add_item_for = {lib1: "新片"}
    result = await ms_runtime.run_auto_scan_once()
    assert result["libraries"] == 2
    assert result["added"] == 1
    assert result["skipped"] == ""
    assert sorted(fake_scanner.calls) == [lib1, lib2]
    status = ms_runtime.auto_scan_status()
    assert status["last_at"]
    assert status["last_result"]["added"] == 1
    assert ms_runtime.scan_status()["auto_scan"]["last_result"]["added"] == 1


async def test_auto_scan_skips_on_high_load(ms_runtime, fake_scanner,
                                            monkeypatch):
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 9.9)
    ms_runtime.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    result = await ms_runtime.run_auto_scan_once()
    assert result["skipped"] == "load"
    assert fake_scanner.calls == []
    assert ms_runtime.auto_scan_status()["last_result"]["skipped"] == "load"


async def test_auto_scan_skips_when_disabled_or_locked(
        ms_runtime, fake_scanner, monkeypatch):
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 0.1)
    ms_runtime.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    ms_runtime.settings.set("media_server_enabled", "0")
    result = await ms_runtime.run_auto_scan_once()
    assert result["skipped"] == "disabled"
    ms_runtime.settings.set("media_server_enabled", "1")

    class DeniedLicense:
        def feature_allowed(self, feature):
            return False

    ms_runtime.license_manager = DeniedLicense()
    result = await ms_runtime.run_auto_scan_once()
    assert result["skipped"] == "license"
    assert fake_scanner.calls == []


def test_auto_scan_hours_setting(ms_runtime):
    assert ms_runtime.auto_scan_hours() == 6  # 默认
    ms_runtime.settings.set("media_auto_scan_hours", "0")
    assert ms_runtime.auto_scan_hours() == 0
    ms_runtime.settings.set("media_auto_scan_hours", "12")
    assert ms_runtime.auto_scan_hours() == 12
    ms_runtime.settings.set("media_auto_scan_hours", "7")  # 非可选值回落
    assert ms_runtime.auto_scan_hours() == 6


def _free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


async def test_scheduler_interval_zero_never_scans(
        ms_runtime, fake_scanner, monkeypatch):
    monkeypatch.setenv("TESEE_MEDIA_PORT", str(_free_port()))
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 0.1)
    ms_runtime.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    ms_runtime.settings.set("media_auto_scan_hours", "0")
    assert await ms_runtime.start() is True
    try:
        await asyncio.sleep(0.4)
        assert fake_scanner.calls == []
        assert ms_runtime.auto_scan_status()["next_at"] == ""
    finally:
        await ms_runtime.stop()


async def test_scheduler_fires_on_interval(ms_runtime, fake_scanner,
                                           monkeypatch):
    monkeypatch.setenv("TESEE_MEDIA_PORT", str(_free_port()))
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 0.1)
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    ms_runtime.settings.set("media_auto_scan_hours", "6")
    ms_runtime.auto_scan_interval_sec = 0.1  # 测试钩子：缩短间隔
    assert await ms_runtime.start() is True
    try:
        deadline = time.monotonic() + 5
        while time.monotonic() < deadline and not fake_scanner.calls:
            await asyncio.sleep(0.02)
        assert fake_scanner.calls == [lib]
        assert ms_runtime.auto_scan_status()["next_at"]
    finally:
        await ms_runtime.stop()


async def test_manual_and_auto_scan_never_concurrent(
        ms_runtime, fake_scanner, monkeypatch):
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 0.1)
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    fake_scanner.gate = asyncio.Event()
    started = await ms_runtime.scan_library_async(lib)
    assert started["status"] == "started"
    auto_task = asyncio.create_task(ms_runtime.run_auto_scan_once())
    await asyncio.sleep(0.1)
    assert fake_scanner.calls == [lib]
    assert fake_scanner.max_active == 1
    fake_scanner.gate.set()
    result = await auto_task
    # 手动扫描 + 自动扫描标记的 pending 补跑 = 2 次，全程不并发
    assert fake_scanner.calls == [lib, lib]
    assert fake_scanner.max_active == 1
    assert result["libraries"] == 1


async def test_request_scan_pending_semantics(ms_runtime, fake_scanner):
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": "/movies", "lib_type": "movies"})
    fake_scanner.gate = asyncio.Event()
    first = await ms_runtime.request_scan(lib)
    assert first["status"] == "started"
    second = await ms_runtime.request_scan(lib)
    assert second["status"] == "already_running"
    assert second["pending"] is True
    third = await ms_runtime.request_scan(lib)
    assert third["pending"] is True
    fake_scanner.gate.set()
    task = ms_runtime._scan_tasks.get(lib)
    if task is not None:
        await task
    assert fake_scanner.calls == [lib, lib]  # 只补跑一次
