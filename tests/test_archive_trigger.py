"""归档触发协调测试：轮询间隔/签名门/手动触发与 pending 合并/
归档完成触发媒体扫描/端点集成。"""

from __future__ import annotations

import asyncio

import pytest
from fastapi.testclient import TestClient

from app.archive_trigger import ArchiveTriggerCoordinator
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
        at_db, at_settings, runner=runner,
        stability_retry_sec=0.01)
    outcome = await coord.trigger(gy, source="poll", wait=True)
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
    """CD2 撤除后 115 任务轮询签名走 API 列举 Tesee（挂载目录不存在）。"""
    from app.tesee.clients import p115 as p115_mod
    from app.tesee.clients.common import FileEntry

    entries: list = []

    class FakeP115:
        def __init__(self, settings):
            pass

        async def get_dir_id(self, name):
            assert name == "Tesee"
            return "42"

        async def list_dir(self, cid):
            assert cid == "42"
            return list(entries)

    monkeypatch.setattr(p115_mod, "P115Client", FakeP115)
    task_id = make_task(
        at_db, name="115open",
        watch_dir="/CloudNAS/115open/Tesee", interval=5)
    runner = FakeRunner()
    coord = ArchiveTriggerCoordinator(at_db, at_settings, runner=runner)
    # Tesee 为空：只记基线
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
    await coord.trigger(task_id, source="poll", wait=True)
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


def test_settings_archive_trigger_section(app, client):
    task_id = make_task(app.state.db)
    html = client.get("/settings").text
    assert 'id="archive-trigger"' in html
    assert "归档触发" in html
    assert 'action="/settings/archive-trigger/save"' in html
    assert f'action="/settings/archive-trigger/tasks/{task_id}/interval"' in html
    assert "尚未触发" in html
    assert "CloudDrive2" not in html
    assert "cd2_" not in html
    # 保存 API 归档开关
    resp = client.post(
        "/settings/archive-trigger/save",
        data={"archive_api_guangya_present": "1", "archive_api_guangya": "1",
              "archive_api_115_present": "1"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert app.state.settings.get("archive_api_guangya") == "1"
    assert app.state.settings.get("archive_api_115") == "0"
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
