"""媒体第 3 批第二部分回归：局部扫描、暂停/恢复/重试、
按库计划、本地根 inotify 监听。

覆盖：子树扫描不误删子树外条目（本地+云盘列举限定）、
单条目扫描、协作暂停（进度保留/取消仍可用）、retry 按
last_params 重跑、scan_schedule 格式与到期（含重启补跑
口径）、watch 开关与事件触发局部扫描、面板端点。
"""

from __future__ import annotations

import asyncio
import socket
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.mediaserver import runtime as runtime_mod  # noqa: E402
from app.mediaserver.guangya_scan import list_guangya_library  # noqa: E402
from app.mediaserver.p115_scan import list_p115_library  # noqa: E402
from app.mediaserver.runtime import parse_scan_schedule  # noqa: E402
from app.mediaserver.watcher import (  # noqa: E402
    LibraryWatcher,
    _poll_diff_subtrees,
    merge_subtrees,
)
from tests.test_guangya_api import FakeGuangyaClient  # noqa: E402
from tests.test_mediaserver_helpers import (  # noqa: E402,F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)
from tests.test_p115_api import FakeP115Client  # noqa: E402


class NullMetaClient:
    async def movie_meta(self, tmdb_id):
        return None

    async def tv_meta(self, tmdb_id):
        return None

    async def season_meta(self, tmdb_id, season_no):
        return None

    async def search_movie_meta(self, title, year=None, parsed=None):
        return None

    async def search_tv_meta(self, title, year=None, parsed=None):
        return None


def _use_null_meta(runtime):
    runtime._tmdb_client_injected = NullMetaClient()


async def _wait_for(predicate, timeout=5.0):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return True
        await asyncio.sleep(0.02)
    return predicate()


def _movie(root: Path, dirname: str, filename: str) -> Path:
    folder = root / dirname
    folder.mkdir(parents=True, exist_ok=True)
    path = folder / filename
    path.write_text("https://example.com/x.mkv", encoding="utf-8")
    return path


# -- 1. 局部子树扫描 ---------------------------------------------------------

async def test_subtree_scan_local_no_delete_outside(ms_runtime, tmp_path):
    _use_null_meta(ms_runtime)
    root = tmp_path / "movies"
    a_file = _movie(root, "甲片 (2024)", "甲片 (2024).strm")
    b_file = _movie(root, "乙片 (2024)", "乙片 (2024).strm")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    report = ms_runtime.scan_library(lib)
    assert report["status"] == "done"
    assert ms_runtime.db.ms_count_items(library_id=lib) == 2

    # 子树外文件消失 + 子树内新增：局部扫甲目录
    b_file.unlink()
    a2_file = _movie(root, "甲片 (2024)", "甲片续集 (2025).strm")
    result = await ms_runtime.scan_library_async(
        lib, subtree=str(root / "甲片 (2024)"))
    assert result["status"] == "started"
    report = await ms_runtime._scan_tasks[lib]
    assert report["status"] == "done"
    assert report["subtree"] == str(root / "甲片 (2024)")
    assert report["scanned_files"] == 2
    # 乙片条目在子树外：不误删；甲片续集已入库
    assert ms_runtime.db.ms_find_item_by_path(lib, str(b_file))
    assert ms_runtime.db.ms_find_item_by_path(lib, str(a2_file))

    # 子树内文件消失：局部扫删除该条目，子树外仍保留
    a_file.unlink()
    result = await ms_runtime.scan_library_async(
        lib, subtree=str(root / "甲片 (2024)"))
    report = await ms_runtime._scan_tasks[lib]
    assert report["deleted"] >= 1
    assert ms_runtime.db.ms_find_item_by_path(lib, str(a_file)) is None
    assert ms_runtime.db.ms_find_item_by_path(lib, str(b_file))

    # 子树不在库根下：不启动、如实报错
    bad = await ms_runtime.scan_library_async(
        lib, subtree=str(tmp_path / "elsewhere"))
    assert bad["status"] == "error"
    assert "不在媒体库根目录下" in bad["error"]


async def test_scan_item_episode_and_series(ms_runtime, tmp_path):
    _use_null_meta(ms_runtime)
    root = tmp_path / "tv"
    season = root / "测试剧 (2024)" / "Season 1"
    season.mkdir(parents=True)
    ep_paths = {}
    for ep in (1, 2, 3):
        path = season / f"测试剧 S01E{ep:02d}.strm"
        path.write_text("https://example.com/x.mkv", encoding="utf-8")
        ep_paths[ep] = path
    lib = ms_runtime.db.ms_create_library({
        "name": "剧集", "path": str(root), "lib_type": "tvshows"})
    assert ms_runtime.scan_library(lib)["status"] == "done"
    ep2 = ms_runtime.db.ms_find_item_by_path(lib, str(ep_paths[2]))
    series_rows, _ = ms_runtime.db.ms_query_items(
        library_id=lib, types=["series"])
    assert ep2 and series_rows

    # 单集文件消失后 scan_item：该集删除，兄弟集与剧保留
    ep_paths[2].unlink()
    result = await ms_runtime.scan_item(int(ep2["id"]))
    assert result["status"] == "started"
    assert result["subtree"] == str(season)
    await ms_runtime._scan_tasks[lib]
    assert ms_runtime.db.ms_get_item(int(ep2["id"])) is None
    assert ms_runtime.db.ms_find_item_by_path(lib, str(ep_paths[1]))
    assert ms_runtime.db.ms_find_item_by_path(lib, str(ep_paths[3]))

    # 新增一集后 scan_item(剧)：子树为剧目录，新集入库
    ep4 = season / "测试剧 S01E04.strm"
    ep4.write_text("https://example.com/x.mkv", encoding="utf-8")
    result = await ms_runtime.scan_item(int(series_rows[0]["id"]))
    assert result["subtree"] == str(root / "测试剧 (2024)")
    await ms_runtime._scan_tasks[lib]
    assert ms_runtime.db.ms_find_item_by_path(lib, str(ep4))

    missing = await ms_runtime.scan_item(999999)
    assert missing["status"] == "error"


async def test_cloud_subtree_listing_limited(tmp_path):
    # 光鸭：子树目录只列该子树；子树消失返回空清单不抛错
    prefix = str(tmp_path / "media" / "光鸭云盘")
    library = {"id": 1, "name": "光鸭电影", "path": f"{prefix}/电影"}
    client = FakeGuangyaClient({"电影": {
        "甲片": {"甲片.strm": ("f1", 20, "/src/a.mkv")},
        "乙片": {"乙片.strm": ("f2", 20, "/src/b.mkv")},
    }})
    listing = await list_guangya_library(
        client, library, prefix, subtree=f"{prefix}/电影/甲片")
    assert listing.media_files == [f"{prefix}/电影/甲片/甲片.strm"]
    gone = await list_guangya_library(
        client, library, prefix, subtree=f"{prefix}/电影/丙片")
    assert gone.media_files == []

    # 115：单文件子树只列父目录一层并过滤到该文件
    spec = {"媒体": {"电影": {
        "片A": {"片A.mkv": ("f-a", 1000, "pc-a")},
        "片B": {"片B.mkv": ("f-b", 1000, "pc-b")},
    }}}
    p115_client = FakeP115Client(spec)
    p115_library = {"id": 1, "name": "电影",
                    "path": "/media/115open/电影"}
    listing = await list_p115_library(
        p115_client, p115_library, "/media/115open",
        subtree="/media/115open/电影/片A/片A.strm")
    assert listing.media_files == ["/media/115open/电影/片A/片A.strm"]
    assert listing.file_meta[listing.media_files[0]]["source"] == \
        "/CloudNAS/115open/媒体/电影/片A/片A.mkv"
    gone = await list_p115_library(
        p115_client, p115_library, "/media/115open",
        subtree="/media/115open/电影/片C")
    assert gone.media_files == []


# -- 2. 暂停 / 恢复 / 重试 -----------------------------------------------------

class _BlockingMetaClient(NullMetaClient):
    def __init__(self):
        self.entered = asyncio.Event()
        self.release = asyncio.Event()
        self.block = True

    async def search_movie_meta(self, title, year=None, parsed=None):
        if self.block:
            self.entered.set()
            await self.release.wait()
        return None


async def test_pause_resume_scan(ms_runtime, tmp_path):
    root = tmp_path / "movies"
    _movie(root, "慢片 (2024)", "慢片 (2024).strm")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    client = _BlockingMetaClient()
    ms_runtime._tmdb_client_injected = client
    # 未在扫描时暂停如实返回
    assert ms_runtime.pause_scan(lib)["status"] == "not_running"
    assert ms_runtime.resume_scan(lib)["status"] == "not_paused"

    await ms_runtime.scan_library_async(lib)
    await asyncio.wait_for(client.entered.wait(), timeout=5)
    paused = ms_runtime.pause_scan(lib)
    assert paused["status"] == "paused" and paused["paused"] is True
    state = ms_runtime.scan_status()["libraries"][str(lib)]
    assert state["status"] == "paused"
    assert state["paused"] is True and state["pause_requested"] is True
    assert state["last_params"]["force_full"] is False
    progress_before = dict(state["progress"])

    client.release.set()
    await asyncio.sleep(0.4)
    # 暂停检查点停住：未完成、进度保留、条目未入库
    state = ms_runtime.scan_status()["libraries"][str(lib)]
    assert state["status"] == "paused"
    assert state["progress"] == progress_before
    assert ms_runtime.db.ms_count_items(library_id=lib) == 0

    resumed = ms_runtime.resume_scan(lib)
    assert resumed["status"] == "resumed"
    report = await asyncio.wait_for(
        ms_runtime._scan_tasks[lib], timeout=5)
    assert report["status"] == "done"
    assert ms_runtime.db.ms_count_items(library_id=lib) == 1
    # 已完成不可重试
    assert (await ms_runtime.retry_scan(lib))["status"] == \
        "not_retryable"


async def test_pause_then_cancel_and_retry(ms_runtime, tmp_path):
    root = tmp_path / "movies"
    folder = root / "慢片 (2024)"
    _movie(root, "慢片 (2024)", "慢片 (2024).strm")
    _movie(root, "另一片 (2024)", "另一片 (2024).strm")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    client = _BlockingMetaClient()
    ms_runtime._tmdb_client_injected = client

    await ms_runtime.scan_library_async(lib, subtree=str(folder))
    await asyncio.wait_for(client.entered.wait(), timeout=5)
    assert ms_runtime.pause_scan(lib)["status"] == "paused"
    cancel = ms_runtime.cancel_scan(lib)
    assert cancel["status"] == "cancelling"
    assert cancel["was_paused"] is True
    task = ms_runtime._scan_tasks.get(lib)
    if task is not None:
        with pytest.raises(asyncio.CancelledError):
            await task
    state = ms_runtime.scan_status()["libraries"][str(lib)]
    assert state["status"] == "cancelled"
    assert state["last_params"]["subtree"] == str(folder)

    # retry 按 last_params（子树）重跑
    client.block = False
    client.release.set()
    retried = await ms_runtime.retry_scan(lib)
    assert retried["status"] == "started" and retried["retried"] is True
    assert retried["subtree"] == str(folder)
    report = await asyncio.wait_for(
        ms_runtime._scan_tasks[lib], timeout=5)
    assert report["status"] == "done"
    assert report["scanned_files"] == 1  # 只扫子树
    assert ms_runtime.db.ms_count_items(library_id=lib) == 1


async def test_retry_after_error(ms_runtime, tmp_path):
    _use_null_meta(ms_runtime)
    root = tmp_path / "movies"  # 先不存在：扫描报错
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    report = ms_runtime.scan_library(lib)
    assert report["status"] == "error"
    _movie(root, "新片 (2024)", "新片 (2024).strm")
    retried = await ms_runtime.retry_scan(lib)
    assert retried["status"] == "started"
    report = await asyncio.wait_for(
        ms_runtime._scan_tasks[lib], timeout=5)
    assert report["status"] == "done"
    assert ms_runtime.db.ms_count_items(library_id=lib) == 1


# -- 3. 按库计划 ---------------------------------------------------------------

def test_parse_scan_schedule_formats():
    assert parse_scan_schedule("")["kind"] == "global"
    assert parse_scan_schedule("off")["normalized"] == "off"
    assert parse_scan_schedule("6h")["interval_sec"] == 6 * 3600
    assert parse_scan_schedule("24H")["normalized"] == "24h"
    assert parse_scan_schedule("30m")["interval_sec"] == 1800
    daily = parse_scan_schedule("daily 3:30")
    assert daily["kind"] == "daily" and daily["normalized"] == "03:30"
    for bad in ("abc", "0h", "25:00", "03:60", "10000h", "6d"):
        with pytest.raises(ValueError):
            parse_scan_schedule(bad)


def test_set_library_scan_schedule_next_at(ms_runtime, tmp_path):
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(tmp_path), "lib_type": "movies"})
    before = time.time()
    result = ms_runtime.set_library_scan_schedule(lib, "6h")
    assert result["scan_schedule"] == "6h"
    next_ts = ms_runtime._parse_auto_scan_ts(result["next_at"])
    assert before + 6 * 3600 - 5 <= next_ts <= time.time() + 6 * 3600 + 5
    row = ms_runtime.db.ms_get_library(lib)
    assert row["scan_schedule"] == "6h" and row["scan_next_at"]

    result = ms_runtime.set_library_scan_schedule(lib, "03:30")
    next_ts = ms_runtime._parse_auto_scan_ts(result["next_at"])
    assert time.time() < next_ts <= time.time() + 24 * 3600
    local = datetime.fromtimestamp(next_ts).astimezone()
    assert (local.hour, local.minute) == (3, 30)

    result = ms_runtime.set_library_scan_schedule(lib, "off")
    assert result["next_at"] == ""
    result = ms_runtime.set_library_scan_schedule(lib, "")
    assert result["kind"] == "global" and result["next_at"] == ""
    with pytest.raises(ValueError):
        ms_runtime.set_library_scan_schedule(lib, "nonsense")
    with pytest.raises(LookupError):
        ms_runtime.set_library_scan_schedule(999999, "6h")


def test_library_schedule_due_and_cap(ms_runtime, tmp_path):
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(tmp_path), "lib_type": "movies"})
    ms_runtime.set_library_scan_schedule(lib, "1h")
    now = time.time()
    # 持久 next_at 已过期：立即到期（重启补跑）
    past = datetime.fromtimestamp(
        now - 600, tz=timezone.utc).isoformat()
    ms_runtime.db.ms_update_library(lib, {"scan_next_at": past})
    library = ms_runtime.db.ms_get_library(lib)
    assert ms_runtime._library_schedule_due_ts(library, now) <= now
    # next_at 被推到远未来但 last 已超间隔：封顶 last+间隔
    last = datetime.fromtimestamp(
        now - 2 * 3600, tz=timezone.utc).isoformat()
    far = datetime.fromtimestamp(
        now + 7 * 24 * 3600, tz=timezone.utc).isoformat()
    ms_runtime.db.ms_update_library(
        lib, {"scan_next_at": far, "scan_last_at": last})
    library = ms_runtime.db.ms_get_library(lib)
    due = ms_runtime._library_schedule_due_ts(library, now)
    assert due <= now  # last+1h 已过期，不被远未来饿死
    # 未到期按原计划
    future = datetime.fromtimestamp(
        now + 1800, tz=timezone.utc).isoformat()
    ms_runtime.db.ms_update_library(
        lib, {"scan_next_at": future, "scan_last_at": ""})
    library = ms_runtime.db.ms_get_library(lib)
    assert ms_runtime._library_schedule_due_ts(library, now) > now


async def test_run_auto_scan_once_respects_off(
        ms_runtime, tmp_path, monkeypatch):
    _use_null_meta(ms_runtime)
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 0.1)
    root_a = tmp_path / "a"
    root_b = tmp_path / "b"
    _movie(root_a, "甲片 (2024)", "甲片 (2024).strm")
    _movie(root_b, "乙片 (2024)", "乙片 (2024).strm")
    lib_a = ms_runtime.db.ms_create_library({
        "name": "甲库", "path": str(root_a), "lib_type": "movies"})
    lib_b = ms_runtime.db.ms_create_library({
        "name": "乙库", "path": str(root_b), "lib_type": "movies"})
    ms_runtime.set_library_scan_schedule(lib_a, "off")
    result = await ms_runtime.run_auto_scan_once()
    assert result["library_ids"] == [lib_b]
    assert ms_runtime.db.ms_count_items(library_id=lib_a) == 0
    assert ms_runtime.db.ms_count_items(library_id=lib_b) == 1
    status = ms_runtime.auto_scan_status()
    assert status["libraries"][str(lib_a)]["schedule"] == "off"
    assert status["libraries"][str(lib_b)]["last_at"]


def _free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


async def test_scheduler_custom_schedule_due(
        ms_runtime, tmp_path, monkeypatch):
    _use_null_meta(ms_runtime)
    monkeypatch.setenv("TESEE_MEDIA_PORT", str(_free_port()))
    monkeypatch.setattr(runtime_mod, "_loadavg1", lambda: 0.1)
    ms_runtime.settings.set("media_auto_scan_hours", "0")  # 全局关
    root_a = tmp_path / "a"
    root_b = tmp_path / "b"
    _movie(root_a, "甲片 (2024)", "甲片 (2024).strm")
    _movie(root_b, "乙片 (2024)", "乙片 (2024).strm")
    lib_a = ms_runtime.db.ms_create_library({
        "name": "甲库", "path": str(root_a), "lib_type": "movies"})
    lib_b = ms_runtime.db.ms_create_library({
        "name": "乙库", "path": str(root_b), "lib_type": "movies"})
    ms_runtime.set_library_scan_schedule(lib_a, "1h")
    past = (datetime.now(timezone.utc) - timedelta(minutes=5)).isoformat()
    ms_runtime.db.ms_update_library(lib_a, {"scan_next_at": past})
    # 乙库跟随全局（全局关）不应被扫
    assert await ms_runtime.start() is True
    try:
        assert await _wait_for(
            lambda: ms_runtime.db.ms_count_items(library_id=lib_a) == 1)
        await asyncio.sleep(0.3)
        assert ms_runtime.db.ms_count_items(library_id=lib_b) == 0
        row = ms_runtime.db.ms_get_library(lib_a)
        next_ts = ms_runtime._parse_auto_scan_ts(row["scan_next_at"])
        assert next_ts > time.time()  # 自动轮后推进 next_at
        assert row["scan_last_at"]
    finally:
        await ms_runtime.stop()


# -- 4. 本地监听 ---------------------------------------------------------------

def test_merge_subtrees_and_poll_diff():
    assert merge_subtrees(
        ["/a/b/c", "/a/b", "/a/x", "/a/b"]) == ["/a/b", "/a/x"]
    old = {"/r/甲/甲.strm": (1.0, 10), "/r/乙/乙.strm": (1.0, 10)}
    new = {"/r/甲/甲.strm": (2.0, 10), "/r/丙/丙.strm": (1.0, 10)}
    assert _poll_diff_subtrees(old, new) == ["/r/丙", "/r/乙", "/r/甲"] \
        or set(_poll_diff_subtrees(old, new)) == {"/r/甲", "/r/乙", "/r/丙"}


async def test_watcher_event_triggers_subtree(tmp_path):
    root = tmp_path / "movies"
    sub = root / "甲片 (2024)"
    sub.mkdir(parents=True)
    events: list[tuple[int, str]] = []
    watcher = LibraryWatcher(
        lambda lid, path: events.append((lid, path)),
        debounce_sec=0.2, poll_sec=0.2)
    watcher.set_libraries({7: [str(root)]})
    assert watcher.start() is True
    try:
        assert await _wait_for(
            lambda: watcher.status()[7]["watching"])
        (sub / "甲片 (2024).strm").write_text(
            "https://example.com/x.mkv", encoding="utf-8")
        assert await _wait_for(lambda: bool(events))
        assert events[0] == (7, str(sub))
        # 非媒体文件不触发
        events.clear()
        (sub / "notes.txt").write_text("x", encoding="utf-8")
        await asyncio.sleep(0.7)
        assert events == []
    finally:
        watcher.stop()


async def test_runtime_watch_switch_and_event(ms_runtime, tmp_path):
    _use_null_meta(ms_runtime)
    ms_runtime.watch_debounce_sec = 0.2
    root = tmp_path / "movies"
    sub = root / "甲片 (2024)"
    sub.mkdir(parents=True)
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    cloud_lib = ms_runtime.db.ms_create_library({
        "name": "云库", "path": "/media/115open/电影",
        "lib_type": "movies"})
    try:
        status = ms_runtime.set_library_watch(lib, True)
        assert status["enabled"] is True
        assert status["roots"] == [str(root)]
        assert await _wait_for(
            lambda: ms_runtime.watch_status()[str(lib)]["watching"])
        assert ms_runtime.scan_status()["watch"][str(lib)]["enabled"]

        (sub / "甲片 (2024).strm").write_text(
            "https://example.com/x.mkv", encoding="utf-8")
        assert await _wait_for(
            lambda: ms_runtime.db.ms_count_items(library_id=lib) == 1)

        # 云盘根不监听
        cloud_status = ms_runtime.set_library_watch(cloud_lib, True)
        assert cloud_status["roots"] == []
        assert cloud_status["watching"] is False

        # 关闭后新文件不再触发
        ms_runtime.set_library_watch(lib, False)
        assert ms_runtime.watch_status()[str(lib)]["watching"] is False
        (sub / "甲片续集 (2025).strm").write_text(
            "https://example.com/y.mkv", encoding="utf-8")
        await asyncio.sleep(0.9)
        assert ms_runtime.db.ms_count_items(library_id=lib) == 1
    finally:
        ms_runtime.stop_watchers()


# -- 5. 面板端点 ---------------------------------------------------------------

PANEL_PASSWORD = "test-password-123"


@pytest.fixture()
def panel_app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def panel_client(panel_app):
    with TestClient(panel_app) as client:
        resp = client.post(
            "/setup",
            data={"username": "admin", "password": PANEL_PASSWORD,
                  "confirm": PANEL_PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield client


def test_panel_scan_task_endpoints(panel_app, panel_client, tmp_path):
    root = tmp_path / "movies"
    folder = root / "甲片 (2024)"
    _movie(root, "甲片 (2024)", "甲片 (2024).strm")
    db = panel_app.state.db
    lib = db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})

    # 局部扫描端点（JSON）
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/scan/subtree",
        json={"path": str(folder)})
    assert resp.status_code == 200, resp.text
    assert resp.json()["status"] in ("started", "already_running")
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline \
            and db.ms_count_items(library_id=lib) < 1:
        time.sleep(0.05)
    assert db.ms_count_items(library_id=lib) == 1

    # 子树越界 / 缺 path
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/scan/subtree",
        json={"path": "/etc"})
    assert resp.status_code == 400
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/scan/subtree", json={})
    assert resp.status_code == 400

    # 暂停/恢复/重试：未运行如实 409
    for action in ("pause", "resume", "retry"):
        resp = panel_client.post(
            f"/media-server/libraries/{lib}/scan/{action}", json={})
        assert resp.status_code == 409, (action, resp.text)

    # 单条目扫描端点
    item = db.ms_find_item_by_path(
        lib, str(folder / "甲片 (2024).strm"))
    resp = panel_client.post(
        f"/media-server/items/{item['id']}/scan", json={})
    assert resp.status_code == 200, resp.text
    resp = panel_client.post("/media-server/items/999999/scan", json={})
    assert resp.status_code == 400

    # 计划端点：合法/非法/表单
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/scan-schedule",
        json={"schedule": "6h"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["scan_schedule"] == "6h"
    assert db.ms_get_library(lib)["scan_schedule"] == "6h"
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/scan-schedule",
        json={"schedule": "bogus"})
    assert resp.status_code == 400
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/scan-schedule",
        data={"schedule": "03:30"}, follow_redirects=False)
    assert resp.status_code == 303
    assert db.ms_get_library(lib)["scan_schedule"] == "03:30"

    # 监听开关端点
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/watch",
        json={"enabled": True})
    assert resp.status_code == 200, resp.text
    assert resp.json()["enabled"] is True
    assert resp.json()["roots"] == [str(root)]
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/watch",
        json={"enabled": False})
    assert resp.status_code == 200
    assert resp.json()["watching"] is False
    resp = panel_client.post(
        f"/media-server/libraries/{lib}/watch", json={})
    assert resp.status_code == 400

    # 状态接口含计划/监听/暂停字段
    resp = panel_client.get("/media-server/api/status")
    assert resp.status_code == 200
    payload = resp.json()
    entry = payload["libraries"][0]
    assert entry["scan_schedule"] == "03:30"
    assert "scan_paused" in entry and "scan_last_params" in entry
    assert entry["watch_enabled"] is False
    assert str(lib) in payload["watch"]
