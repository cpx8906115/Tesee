"""下载暂存上云测试（CD2 替代三期）：稳定门、秒传/真实上传核实
删本地、核实失败保留重试、同名同大小跳过、同名不同大小改名、
空间守卫暂停/恢复/单文件超限、临时后缀跳过、失败超限 TG 一次、
手动重试重置、设置页保存与状态展示。
"""

from __future__ import annotations

import asyncio
import os
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from app.config import SettingsStore
from app.db import Database
from app.main import create_app
from app.staging_uploader import (
    is_temp_name,
    list_uploads,
    reset_failed,
    run_staging_once,
)
from app.tesee.clients.common import FileEntry

BASE = 1_700_000_000.0
GB = 1024 ** 3


# ---------------------------------------------------------------------------
# 假 115 客户端 / 通知 / 环境
# ---------------------------------------------------------------------------

class FakeStagingClient:
    """内存目标目录：upload_file 按 land 开关决定是否落盘。"""

    def __init__(self):
        self.entries: list[FileEntry] = []
        self.upload_calls: list[dict] = []
        self.list_calls = 0
        self.land = True
        self.fail_upload = False
        self.mode = "rapid"
        self._counter = 0
        self.dir_names: list[str] = []

    def add_cloud(self, name: str, size: int, sha1: str = ""):
        self._counter += 1
        self.entries.append(FileEntry(
            id=f"f{self._counter}", name=name, size=size, is_dir=False,
            parent_id="cid-target",
            raw={"sha1": sha1} if sha1 else {}))

    async def get_dir_id(self, name: str) -> str:
        self.dir_names.append(name)
        return "cid-target"

    async def list_dir(self, cid: str = "0") -> list[FileEntry]:
        self.list_calls += 1
        return list(self.entries)

    async def upload_file(self, path: str, pid: str,
                          filename: str | None = None) -> dict:
        if self.fail_upload:
            raise RuntimeError("115 上传接口失败（模拟）")
        size = os.path.getsize(path)
        name = filename or os.path.basename(path)
        self.upload_calls.append(
            {"path": path, "pid": pid, "filename": filename, "name": name})
        if self.land:
            self.add_cloud(name, size, sha1="AB" * 20)
        return {"mode": self.mode, "pickcode": "pc-test",
                "sha1": "AB" * 20, "preid": "CD" * 20, "size": size}


class FakeNotifier:
    def __init__(self):
        self.texts: list[str] = []

    async def __call__(self, text: str) -> bool:
        self.texts.append(text)
        return True


@pytest.fixture()
def env(tmp_path):
    db = Database(str(tmp_path / "test.db"))
    settings = SettingsStore(db)
    staging = tmp_path / "staging"
    staging.mkdir()
    settings.set("staging_dir", str(staging))
    settings.set("staging_stable_sec", "120")
    settings.set("staging_min_free_gb", "5")
    settings.set("staging_max_attempts", "3")
    return SimpleNamespace(
        db=db, settings=settings, staging=staging,
        client=FakeStagingClient(), notifier=FakeNotifier(),
        free=[100 * GB])


def write_file(env, name: str, content: bytes = b"x" * 2048,
               mtime: float | None = None) -> Path:
    path = env.staging / name
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(content)
    stamp = BASE if mtime is None else mtime
    os.utime(path, (stamp, stamp))
    return path


def run(env, now: float):
    return asyncio.run(run_staging_once(
        env.db, env.settings, client=env.client,
        notifier=env.notifier, now=now,
        disk_usage_fn=lambda _p: SimpleNamespace(free=env.free[0]),
        verify_delay_sec=0))


def rows(env):
    return list_uploads(env.db)


# ---------------------------------------------------------------------------
# 稳定门
# ---------------------------------------------------------------------------

def test_stability_gate_mtime_and_two_rounds(env):
    # 新文件（mtime 距今 10s < 120s）：首轮不上传
    path = write_file(env, "Movie.2025.mkv", mtime=BASE)
    summary = run(env, BASE + 10)
    assert summary["unstable"] == 1 and summary["uploaded"] == 0
    assert path.exists() and env.client.upload_calls == []
    # 第二轮大小+mtime 不变 → 稳定 → 上传
    summary = run(env, BASE + 30)
    assert summary["uploaded"] == 1
    assert not path.exists()


def test_stability_gate_old_mtime_uploads_first_round(env):
    path = write_file(env, "Old.2024.mkv", mtime=BASE - 3600)
    summary = run(env, BASE)
    assert summary["uploaded"] == 1
    assert not path.exists()


def test_growing_file_resets_stability(env):
    path = write_file(env, "Growing.mkv", b"a" * 100, mtime=BASE)
    run(env, BASE + 10)
    # 文件还在写：大小变化 → 稳定判定重置
    path.write_bytes(b"a" * 300)
    os.utime(path, (BASE + 20, BASE + 20))
    summary = run(env, BASE + 25)
    assert summary["unstable"] == 1 and summary["uploaded"] == 0
    assert path.exists()


# ---------------------------------------------------------------------------
# 上传与核实
# ---------------------------------------------------------------------------

def test_rapid_hit_deletes_local_and_marks_done(env):
    path = write_file(env, "Rapid.mkv", mtime=BASE - 3600)
    env.client.mode = "rapid"
    summary = run(env, BASE)
    assert summary["uploaded"] == 1
    assert not path.exists()
    row = rows(env)[0]
    assert row["status"] == "done" and row["pickcode"] == "pc-test"


def test_real_upload_verified_deletes_local(env):
    path = write_file(env, "Real.mkv", mtime=BASE - 3600)
    env.client.mode = "uploaded"
    summary = run(env, BASE)
    assert summary["uploaded"] == 1
    assert not path.exists()
    assert env.client.entries[0].name == "Real.mkv"


def test_verify_failure_keeps_local_and_retries(env):
    path = write_file(env, "Flaky.mkv", mtime=BASE - 3600)
    env.client.land = False  # 上传后列表核实不到
    summary = run(env, BASE)
    assert summary["failed"] == 1 and summary["uploaded"] == 0
    assert path.exists()
    row = rows(env)[0]
    assert row["status"] == "pending" and row["attempts"] == 1
    assert row["next_retry_at"] > BASE
    # 退避未到期：跳过
    summary = run(env, BASE + 10)
    assert summary["skipped_retry_wait"] == 1
    assert len(env.client.upload_calls) == 1
    # 到期后重试且落盘 → 成功删本地
    env.client.land = True
    summary = run(env, BASE + 120)
    assert summary["uploaded"] == 1
    assert not path.exists()
    assert rows(env)[0]["status"] == "done"


def test_same_name_same_size_skips_upload(env):
    env.client.add_cloud("Dup.mkv", 2048)
    path = write_file(env, "Dup.mkv", b"x" * 2048, mtime=BASE - 3600)
    summary = run(env, BASE)
    assert summary["already"] == 1 and summary["uploaded"] == 0
    assert env.client.upload_calls == []
    assert not path.exists()


def test_same_name_different_size_renames(env):
    env.client.add_cloud("Clash.mkv", 999)
    path = write_file(env, "Clash.mkv", b"x" * 2048, mtime=BASE - 3600)
    summary = run(env, BASE)
    assert summary["uploaded"] == 1
    assert not path.exists()
    names = sorted(e.name for e in env.client.entries)
    assert "Clash.mkv" in names  # 云端原文件未被覆盖
    renamed = [n for n in names if n != "Clash.mkv"]
    assert len(renamed) == 1 and "(staging-" in renamed[0]
    assert renamed[0].endswith(".mkv")
    call = env.client.upload_calls[0]
    assert call["filename"] == renamed[0]


def test_nested_dir_flattened_and_cleaned(env):
    path = write_file(env, "Some Movie (2025)/Some.Movie.2025.mkv",
                      mtime=BASE - 3600)
    summary = run(env, BASE)
    assert summary["uploaded"] == 1
    assert not path.exists()
    assert not (env.staging / "Some Movie (2025)").exists()
    assert env.client.entries[0].name == "Some.Movie.2025.mkv"


# ---------------------------------------------------------------------------
# 临时文件 / 空间守卫 / 失败超限
# ---------------------------------------------------------------------------

def test_temp_suffixes_skipped(env):
    for name in ("a.mkv.part", "b.mkv.!qB", "c.tmp", ".hidden.mkv",
                 "d.crdownload", "e.mkv.aria2"):
        write_file(env, name, mtime=BASE - 3600)
    good = write_file(env, "good.mkv", mtime=BASE - 3600)
    summary = run(env, BASE)
    assert summary["scanned"] == 1 and summary["uploaded"] == 1
    assert not good.exists()
    assert (env.staging / "a.mkv.part").exists()
    assert is_temp_name("x.mkv.part") and is_temp_name(".x")
    assert not is_temp_name("x.mkv")


def test_space_guard_pauses_and_alerts_once_then_recovers(env):
    path = write_file(env, "Big.mkv", mtime=BASE - 3600)
    env.free[0] = 1 * GB  # 低于 5GB 下限
    summary = run(env, BASE)
    assert summary["paused_space"] is True and summary["uploaded"] == 0
    assert path.exists() and len(env.notifier.texts) == 1
    # 再跑一轮仍暂停，告警不重复
    run(env, BASE + 60)
    assert len(env.notifier.texts) == 1
    # 空间恢复：自动继续上传，告警标记清除
    env.free[0] = 100 * GB
    summary = run(env, BASE + 120)
    assert summary["uploaded"] == 1
    assert not path.exists()
    assert env.settings.get("staging_space_alert_active") == "0"


def test_single_file_larger_than_free_skipped(env):
    env.settings.set("staging_min_free_gb", "0")
    env.free[0] = 1024  # 剩余 1KB，文件 2KB
    path = write_file(env, "Huge.mkv", b"x" * 2048, mtime=BASE - 3600)
    summary = run(env, BASE)
    assert summary["skipped_space"] == 1 and summary["uploaded"] == 0
    assert path.exists()
    assert len(env.notifier.texts) == 1
    assert "Huge.mkv" in env.notifier.texts[0]


def test_failure_exceeds_max_attempts_notifies_once_and_reset(env):
    env.client.fail_upload = True
    path = write_file(env, "Fail.mkv", mtime=BASE - 3600)
    # max_attempts=3：退避 60/120s，依次在到期后重试
    run(env, BASE)
    run(env, BASE + 61)
    summary = run(env, BASE + 61 + 121)
    assert summary["failed"] == 1
    row = rows(env)[0]
    assert row["status"] == "failed" and row["attempts"] == 3
    assert path.exists()
    assert len(env.notifier.texts) == 1
    assert "Fail.mkv" in env.notifier.texts[0]
    # failed 后不再自动重试、不再通知
    run(env, BASE + 10000)
    assert len(env.notifier.texts) == 1
    assert len(env.client.upload_calls) == 0  # fail 在记录前抛错
    # 手动重试重置
    assert reset_failed(env.db, row["id"]) == 1
    row = rows(env)[0]
    assert row["status"] == "pending" and row["attempts"] == 0
    env.client.fail_upload = False
    summary = run(env, BASE + 20000)
    assert summary["uploaded"] == 1
    assert not path.exists()


def test_disabled_switch_noop(env):
    env.settings.set("staging_enabled", "0")
    path = write_file(env, "Off.mkv", mtime=BASE - 3600)
    summary = run(env, BASE)
    assert summary.get("disabled") is True
    assert path.exists() and env.client.upload_calls == []


# ---------------------------------------------------------------------------
# 设置页
# ---------------------------------------------------------------------------

@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": "staging-test-pw",
                  "confirm": "staging-test-pw"},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


def test_settings_staging_section_and_save(app, client):
    html = client.get("/settings").text
    assert 'id="staging"' in html
    assert 'action="/settings/staging/save"' in html
    assert 'name="staging_dir"' in html
    resp = client.post(
        "/settings/staging/save",
        data={
            "staging_enabled": "1",
            "staging_dir": "/data/staging",
            "staging_target_dir": "incoming",
            "staging_interval_sec": "90",
            "staging_stable_sec": "180",
            "staging_min_free_gb": "8",
            "staging_max_attempts": "4",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert app.state.settings.get("staging_interval_sec") == "90"
    assert app.state.settings.get("staging_min_free_gb") == "8"
    # 坏路径被拒绝
    resp = client.post(
        "/settings/staging/save",
        data={
            "staging_dir": "relative/path",
            "staging_target_dir": "incoming",
            "staging_interval_sec": "60",
            "staging_stable_sec": "120",
            "staging_min_free_gb": "5",
            "staging_max_attempts": "5",
        }, follow_redirects=False)
    assert "err=" in resp.headers["location"]
    # 重试端点（无失败文件时不报错）
    resp = client.post("/settings/staging/retry", data={},
                       follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
