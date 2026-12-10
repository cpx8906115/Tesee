"""归档触发协调测试：CD2 webhook 解析/路径映射/命中触发/防抖与
pending/转发/token 校验/轮询间隔/归档完成触发媒体扫描/端点集成。"""

from __future__ import annotations

import asyncio
import json
import time

import pytest
from fastapi.testclient import TestClient

from app.archive_trigger import (
    ArchiveTriggerCoordinator,
    load_prefix_map,
    map_cd2_path,
    match_tasks,
    parse_cd2_paths,
)
from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.main import create_app

PASSWORD = "password123"


class FakeRunner:
    """假归档运行器：记录调用，可门控阻塞，可产出成功结果。"""

    def __init__(self, results=None):
        self.calls: list[int] = []
        self.active_by_task: dict[int, int] = {}
        self.max_active_by_task: dict[int, int] = {}
        self.gate: asyncio.Event | None = None
        self.results = results if results is not None else []

    async def __call__(self, task):
        task_id = int(task["id"])
        self.calls.append(task_id)
        self.active_by_task[task_id] = self.active_by_task.get(task_id, 0) + 1
        self.max_active_by_task[task_id] = max(
            self.max_active_by_task.get(task_id, 0),
            self.active_by_task[task_id])
        try:
            if self.gate is not None:
                await self.gate.wait()
            return list(self.results)
        finally:
            self.active_by_task[task_id] -= 1


class FakeMediaRuntime:
    def __init__(self):
        self.notified: list[list[str]] = []

    def notify_media_updated(self, paths):
        self.notified.append(list(paths))
        return [1]


@pytest.fixture()
def at_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def at_settings(at_db, tmp_path):
    store = SettingsStore(at_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


def make_task(db, name="GY", watch_dir="/CloudNAS/光鸭云盘/来自：分享",
              enabled=1, dry_run=0, interval=5, **extra):
    data = {
        "name": name, "watch_dir": watch_dir,
        "target_root": "/CloudNAS/光鸭云盘/电影",
        "strm_root": "/media/光鸭云盘/电影",
        "enabled": enabled, "dry_run": dry_run,
        "interval_minutes": interval,
    }
    data.update(extra)
    return int(db.create_task(data))


def cd2_body(*paths, action="create"):
    return json.dumps({
        "device_name": "fnas", "user_name": "davide", "version": "1.0",
        "event_category": "file", "event_name": "file_notify",
        "event_time": "2026-12-10 09:00:00",
        "send_time": "2026-12-10 09:00:01",
        "data": [{
            "action": action, "is_dir": "false",
            "source_file": p, "destination_file": "",
        } for p in paths],
    }, ensure_ascii=False).encode("utf-8")


# ---------------------------------------------------------------------------
# 解析与路径映射
# ---------------------------------------------------------------------------

def test_parse_cd2_paths():
    body = json.loads(cd2_body("/115open/a.mkv", "/光鸭云盘/电影/b.mkv"))
    assert parse_cd2_paths(body) == ["/115open/a.mkv", "/光鸭云盘/电影/b.mkv"]
    body["data"][0]["destination_file"] = "/115open/c.mkv"
    assert parse_cd2_paths(body) == [
        "/115open/a.mkv", "/115open/c.mkv", "/光鸭云盘/电影/b.mkv"]
    assert parse_cd2_paths({}) == []
    assert parse_cd2_paths({"data": "x"}) == []
    assert parse_cd2_paths(None) == []


def test_prefix_map_and_chinese_paths(at_settings):
    prefix_map = load_prefix_map(at_settings)
    assert map_cd2_path("/光鸭云盘/来自：分享/片.mkv", prefix_map) == \
        "/CloudNAS/光鸭云盘/来自：分享/片.mkv"
    assert map_cd2_path("/115open/incoming/x.mkv", prefix_map) == \
        "/CloudNAS/115open/incoming/x.mkv"
    assert map_cd2_path("/other/x.mkv", prefix_map) == "/other/x.mkv"
    # 自定义映射覆盖默认
    at_settings.set("cd2_path_prefix_map",
                    '{"/gy": "/CloudNAS/光鸭云盘"}')
    custom = load_prefix_map(at_settings)
    assert map_cd2_path("/gy/来自：分享/x.mkv", custom) == \
        "/CloudNAS/光鸭云盘/来自：分享/x.mkv"
    # 坏 JSON 回落默认
    at_settings.set("cd2_path_prefix_map", "not-json")
    assert load_prefix_map(at_settings)["/115open"] == "/CloudNAS/115open"


def test_match_tasks_enabled_and_prefix(at_db, at_settings):
    gy = make_task(at_db)
    make_task(at_db, name="115open", watch_dir="/CloudNAS/115open/incoming")
    make_task(at_db, name="停用", watch_dir="/CloudNAS/光鸭云盘/来自：分享",
              enabled=0)
    tasks = at_db.list_tasks()
    prefix_map = load_prefix_map(at_settings)
    matched = match_tasks(
        ["/光鸭云盘/来自：分享/新片.mkv"], tasks, prefix_map)
    assert [int(t["id"]) for t in matched] == [gy]
    assert match_tasks(["/未知/x.mkv"], tasks, prefix_map) == []


# ---------------------------------------------------------------------------
# webhook 处理：触发/防抖/转发/token
# ---------------------------------------------------------------------------

async def test_webhook_triggers_matched_task(at_db, at_settings):
    gy = make_task(at_db)
    other = make_task(at_db, name="115open",
                      watch_dir="/CloudNAS/115open/incoming")
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner, debounce_sec=0.05)
    outcome = await coord.handle_cd2_webhook(
        cd2_body("/光鸭云盘/来自：分享/新片.mkv"))
    assert outcome["status_code"] == 200
    assert outcome["matched"] == [gy]
    assert outcome["forwarded"] is False
    await asyncio.sleep(0.2)
    assert runner.calls == [gy]
    task = at_db.get_task(gy)
    assert task["last_trigger_source"] == "webhook"
    assert task["last_trigger_at"]
    assert at_settings.get("cd2_webhook_last_at")
    assert json.loads(at_settings.get("cd2_webhook_last_tasks")) == ["GY"]
    await coord.stop()


async def test_trigger_two_pass_stability_gate(at_db, at_settings):
    """稳定性门：首遍登记未稳定文件时，触发自动补跑第二遍取候选。"""
    from app.db import upsert_file_state

    gy = make_task(at_db)  # watch /CloudNAS/光鸭云盘/来自：分享
    calls = []

    registered = {"done": False}

    async def runner(task):
        calls.append(int(task["id"]))
        if not registered["done"]:
            registered["done"] = True
            # 模拟首遍扫描登记新文件（stable_count=0，未达候选门槛）
            upsert_file_state(
                at_db, "/CloudNAS/光鸭云盘/来自：分享/新片.mkv",
                100, 1.0, stable_count=0, processed=0)
            return []
        return [{"status": "success", "source_path": "新片.mkv"}]

    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner, debounce_sec=0.05,
        stability_retry_sec=0.01)
    outcome = await coord.trigger(gy, source="webhook", wait=True)
    assert calls == [gy, gy]  # 两遍
    assert outcome["results"] and outcome["results"][0]["status"] == "success"
    # 无未稳定文件时只跑一遍
    calls.clear()
    upsert_file_state(
        at_db, "/CloudNAS/光鸭云盘/来自：分享/新片.mkv",
        100, 1.0, stable_count=1, processed=1)
    await coord.trigger(gy, source="manual", wait=True)
    assert calls == [gy]
    await coord.stop()


async def test_webhook_unmatched_triggers_all_enabled(at_db, at_settings):
    gy = make_task(at_db)
    other = make_task(at_db, name="115open",
                      watch_dir="/CloudNAS/115open/incoming")
    make_task(at_db, name="停用", watch_dir="/x", enabled=0)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner, debounce_sec=0.05)
    outcome = await coord.handle_cd2_webhook(cd2_body("/未知目录/x.mkv"))
    assert sorted(outcome["matched"]) == sorted([gy, other])
    await asyncio.sleep(0.2)
    assert sorted(runner.calls) == sorted([gy, other])
    await coord.stop()


async def test_webhook_debounce_and_pending(at_db, at_settings):
    gy = make_task(at_db)
    runner = FakeRunner()
    runner.gate = asyncio.Event()
    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner, debounce_sec=0.1)
    # 防抖窗口内三次通知合并为一次触发
    for i in range(3):
        await coord.handle_cd2_webhook(
            cd2_body(f"/光鸭云盘/来自：分享/片{i}.mkv"))
    await asyncio.sleep(0.25)
    assert runner.calls == [gy]
    # 运行中再通知：防抖后标记 pending，结束后补跑一次
    await coord.handle_cd2_webhook(
        cd2_body("/光鸭云盘/来自：分享/片9.mkv"))
    await asyncio.sleep(0.25)
    assert runner.calls == [gy]  # 仍在首轮运行（门控未放行）
    runner.gate.set()
    await asyncio.sleep(0.2)
    assert runner.calls == [gy, gy]
    assert runner.max_active_by_task[gy] == 1
    await coord.stop()


async def test_webhook_token_check(at_db, at_settings):
    gy = make_task(at_db)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner, debounce_sec=0.01)
    at_settings.set_secret("cd2_webhook_token", "s3cret-token")
    outcome = await coord.handle_cd2_webhook(
        cd2_body("/光鸭云盘/来自：分享/x.mkv"), authorization="wrong")
    assert outcome["status_code"] == 401
    await asyncio.sleep(0.1)
    assert runner.calls == []
    outcome = await coord.handle_cd2_webhook(
        cd2_body("/光鸭云盘/来自：分享/x.mkv"),
        authorization="s3cret-token")
    assert outcome["status_code"] == 200
    await asyncio.sleep(0.1)
    assert runner.calls == [gy]
    await coord.stop()


class FakeForwardClient:
    def __init__(self, status=200, fail=False):
        self.requests: list[dict] = []
        self.status = status
        self.fail = fail

    async def post(self, url, content=None, headers=None, timeout=None):
        self.requests.append({
            "url": url, "content": content, "headers": headers or {}})
        if self.fail:
            raise RuntimeError("connection refused")

        class Resp:
            status_code = self.status

        return Resp()


async def test_webhook_forwarding(at_db, at_settings):
    gy = make_task(at_db)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner, debounce_sec=0.01)
    at_settings.set(
        "cd2_webhook_forward_url",
        "http://127.0.0.1:8095/api/v1/webhook/clouddrive2/file_notify")
    client = FakeForwardClient()
    coord.forward_client = client
    body = cd2_body("/光鸭云盘/来自：分享/x.mkv")
    outcome = await coord.handle_cd2_webhook(body, authorization="tok-1")
    assert outcome["forwarded"] is True
    assert len(client.requests) == 1
    assert client.requests[0]["content"] == body
    assert client.requests[0]["headers"]["authorization"] == "tok-1"
    await asyncio.sleep(0.1)
    assert runner.calls == [gy]
    # 转发失败不影响本地触发
    coord.forward_client = FakeForwardClient(fail=True)
    outcome = await coord.handle_cd2_webhook(body, authorization="tok-1")
    assert outcome["forwarded"] is False
    assert outcome["status_code"] == 200
    await asyncio.sleep(0.1)
    assert runner.calls == [gy, gy]
    await coord.stop()


# ---------------------------------------------------------------------------
# 轮询与手动触发
# ---------------------------------------------------------------------------

async def test_poll_interval_and_signature_gate(at_db, at_settings, tmp_path):
    watch = tmp_path / "watch"
    watch.mkdir()
    task_id = make_task(at_db, watch_dir=str(watch), interval=5)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(at_db, at_settings, runner=runner)
    # 空目录：首次检查只记基线，不触发
    assert await coord.poll_tick() == []
    # 新文件出现：触发
    (watch / "新片.mkv").write_bytes(b"x")
    coord._next_due[task_id] = 0  # 模拟到期
    assert await coord.poll_tick() == [task_id]
    await asyncio.sleep(0.05)
    assert runner.calls == [task_id]
    assert at_db.get_task(task_id)["last_trigger_source"] == "poll"
    # 未到期：不触发
    (watch / "另一部.mkv").write_bytes(b"y")
    assert await coord.poll_tick() == []
    # 到期但签名无变化且无未处理文件：不触发
    coord._next_due[task_id] = 0
    assert await coord.poll_tick() == [task_id]  # 另一部.mkv 是新变化
    await asyncio.sleep(0.05)
    coord._next_due[task_id] = 0
    assert await coord.poll_tick() == []
    # interval=0：永不轮询
    at_db.update_task(task_id, {"interval_minutes": 0})
    (watch / "第三部.mkv").write_bytes(b"z")
    coord._next_due[task_id] = 0
    assert await coord.poll_tick() == []
    await coord.stop()


async def test_poll_unprocessed_states_trigger(at_db, at_settings, tmp_path):
    watch = tmp_path / "watch"
    watch.mkdir()
    (watch / "片.mkv").write_bytes(b"x")
    task_id = make_task(at_db, watch_dir=str(watch), interval=5)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(at_db, at_settings, runner=runner)
    assert await coord.poll_tick() == [task_id]
    await asyncio.sleep(0.05)
    # 模拟首轮扫描已登记 file_states（未处理）：签名顶层不变也要再跑
    from app.db import upsert_file_state

    upsert_file_state(at_db, str(watch / "片.mkv"), 1, 1.0,
                      stable_count=0, processed=0)
    coord._next_due[task_id] = 0
    assert await coord.poll_tick() == [task_id]
    await coord.stop()


async def test_poll_api_signature_115(at_db, at_settings, tmp_path, monkeypatch):
    """CD2 撤除后 115 任务轮询签名走 API 列举 incoming（挂载目录不存在）。"""
    from app.tesee.clients import p115 as p115_mod
    from app.tesee.clients.common import FileEntry

    entries: list = []

    class FakeP115:
        def __init__(self, settings):
            pass

        async def get_dir_id(self, name):
            assert name == "incoming"
            return "42"

        async def list_dir(self, cid):
            assert cid == "42"
            return list(entries)

    monkeypatch.setattr(p115_mod, "P115Client", FakeP115)
    task_id = make_task(
        at_db, name="115open",
        watch_dir="/CloudNAS/115open/incoming", interval=5)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(at_db, at_settings, runner=runner)
    # incoming 为空：只记基线
    assert await coord.poll_tick() == []
    # API 列举出现新文件：触发
    entries.append(FileEntry(
        id="1", name="新片.mkv", size=10, is_dir=False, modified=100.0))
    coord._next_due[task_id] = 0
    assert await coord.poll_tick() == [task_id]
    await asyncio.sleep(0.05)
    assert runner.calls == [task_id]
    # 签名无变化：不触发
    coord._next_due[task_id] = 0
    assert await coord.poll_tick() == []
    await coord.stop()


async def test_manual_trigger_wait_and_pending(at_db, at_settings):
    task_id = make_task(at_db, enabled=0)  # 手动运行不受 enabled 限制
    runner = FakeRunner(results=[{"status": "success"}])
    coord = ArchiveTriggerCoordinator(at_db, at_settings, runner=runner)
    outcome = await coord.trigger(task_id, source="manual", wait=True)
    assert outcome["status"] == "done"
    assert outcome["results"] == [{"status": "success"}]
    assert at_db.get_task(task_id)["last_trigger_source"] == "manual"
    # 运行中手动触发：pending 补跑，wait 等到补跑完成
    runner.gate = asyncio.Event()
    first = asyncio.create_task(
        coord.trigger(task_id, source="manual", wait=True))
    await asyncio.sleep(0.05)
    second = await coord.trigger(task_id, source="manual")
    assert second["status"] == "pending"
    runner.gate.set()
    await first
    await asyncio.sleep(0.05)
    assert runner.calls == [task_id, task_id, task_id]
    assert runner.max_active_by_task[task_id] == 1
    await coord.stop()


async def test_archive_success_triggers_media_scan(at_db, at_settings):
    media = FakeMediaRuntime()
    task_id = make_task(at_db, dry_run=0)
    runner = FakeRunner(results=[{
        "status": "success", "strm_path": "/media/光鸭云盘/电影/新片.strm",
        "target_path": "/CloudNAS/光鸭云盘/电影/新片.mkv",
    }])
    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner,
        media_runtime_getter=lambda: media)
    await coord.trigger(task_id, source="webhook", wait=True)
    assert media.notified == [["/media/光鸭云盘/电影/新片.strm"]]
    # dry_run 不触发媒体扫描
    dry_id = make_task(at_db, name="演练", dry_run=1)
    await coord.trigger(dry_id, source="manual", wait=True)
    assert len(media.notified) == 1
    # 无成功结果不触发
    runner.results = [{"status": "unmatched"}]
    await coord.trigger(task_id, source="manual", wait=True)
    assert len(media.notified) == 1
    await coord.stop()


async def test_license_locked_skips_runs(at_db, at_settings):
    class DeniedLicense:
        def feature_allowed(self, feature):
            return False

    task_id = make_task(at_db)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(
        at_db, at_settings, runner=runner,
        license_manager=DeniedLicense())
    outcome = await coord.trigger(task_id, source="manual", wait=True)
    assert outcome["results"] == []
    assert runner.calls == []
    await coord.stop()


# ---------------------------------------------------------------------------
# 端点与设置中心集成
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


def test_webhook_endpoint_public_and_triggers(app, client):
    task_id = make_task(app.state.db)
    runner = FakeRunner()
    app.state.archive_trigger._runner = runner
    app.state.archive_trigger.debounce_sec = 0.05
    # 清除会话 cookie 模拟 CD2 无会话调用（公开路径应放行）
    client.cookies.clear()
    resp = client.post(
        "/api/v1/webhook/clouddrive2/file_notify",
        content=cd2_body("/光鸭云盘/来自：分享/新片.mkv"),
        headers={"Content-Type": "application/json"})
    assert resp.status_code == 200, resp.text
    assert resp.json()["matched_tasks"] == [task_id]
    deadline = time.monotonic() + 3
    while time.monotonic() < deadline and not runner.calls:
        time.sleep(0.02)
    assert runner.calls == [task_id]


def test_webhook_endpoint_token_401(app, client):
    make_task(app.state.db)
    app.state.settings.set_secret("cd2_webhook_token", "tok-9")
    client.cookies.clear()
    resp = client.post(
        "/api/v1/webhook/clouddrive2/file_notify",
        content=cd2_body("/光鸭云盘/来自：分享/x.mkv"),
        headers={"Content-Type": "application/json"})
    assert resp.status_code == 401
    resp = client.post(
        "/api/v1/webhook/clouddrive2/file_notify",
        content=cd2_body("/光鸭云盘/来自：分享/x.mkv"),
        headers={"Content-Type": "application/json",
                 "authorization": "tok-9"})
    assert resp.status_code == 200


def test_settings_archive_trigger_section(app, client):
    task_id = make_task(app.state.db)
    html = client.get("/settings").text
    assert 'id="archive-trigger"' in html
    assert "归档触发" in html
    assert 'action="/settings/archive-trigger/save"' in html
    assert f'action="/settings/archive-trigger/tasks/{task_id}/interval"' in html
    assert "尚未触发" in html
    # 保存转发与映射
    resp = client.post(
        "/settings/archive-trigger/save",
        data={
            "cd2_webhook_forward_url":
                "http://127.0.0.1:8095/api/v1/webhook/clouddrive2/file_notify",
            "cd2_path_prefix_map": '{"/gy": "/CloudNAS/光鸭云盘"}',
            "cd2_webhook_token": "tok-abc",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert app.state.settings.get("cd2_webhook_forward_url").startswith(
        "http://127.0.0.1:8095")
    assert app.state.settings.get_secret("cd2_webhook_token") == "tok-abc"
    html = client.get("/settings").text
    assert "tok-abc" not in html  # token 不回显
    assert "已开启" in html
    # 坏 JSON 被拒绝
    resp = client.post(
        "/settings/archive-trigger/save",
        data={"cd2_path_prefix_map": "oops"}, follow_redirects=False)
    assert "err=" in resp.headers["location"]
    # 任务间隔可改
    resp = client.post(
        f"/settings/archive-trigger/tasks/{task_id}/interval",
        data={"interval_minutes": "15"}, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.db.get_task(task_id)["interval_minutes"] == 15
    resp = client.post(
        f"/settings/archive-trigger/tasks/{task_id}/interval",
        data={"interval_minutes": "9999"}, follow_redirects=False)
    assert "err=" in resp.headers["location"]


def test_task_form_interval_roundtrip(app, client):
    resp = client.post(
        "/tasks",
        data={
            "name": "GY", "watch_dir": "/CloudNAS/光鸭云盘/来自：分享",
            "target_root": "/CloudNAS/光鸭云盘/电影",
            "strm_root": "/media/光鸭云盘/电影",
            "category_rules": "", "flags_present": "1",
            "enabled": "1", "dry_run": "1", "interval_minutes": "10",
        }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    tasks = app.state.db.list_tasks()
    assert len(tasks) == 1
    assert tasks[0]["interval_minutes"] == 10
    html = client.get(f"/tasks/{tasks[0]['id']}/edit").text
    assert 'name="interval_minutes"' in html
    assert 'value="10"' in html
    # 非法间隔被拒绝
    resp = client.post(
        "/tasks",
        data={
            "name": "坏任务", "watch_dir": "/x", "target_root": "/y",
            "flags_present": "1", "interval_minutes": "-3",
        }, follow_redirects=False)
    assert "err=" in resp.headers["location"]


def test_manual_scan_endpoint_uses_coordinator(app, client):
    task_id = make_task(app.state.db, enabled=0)
    runner = FakeRunner(results=[{
        "status": "success", "strm_path": "/media/光鸭云盘/电影/x.strm",
        "target_path": "/CloudNAS/光鸭云盘/电影/x.mkv",
    }])
    app.state.archive_trigger._runner = runner
    resp = client.post(f"/tasks/{task_id}/scan", follow_redirects=False)
    assert resp.status_code == 303
    assert runner.calls == [task_id]
    assert app.state.db.get_task(task_id)["last_trigger_source"] == "manual"
