"""A1 可靠性 + A4 TG 降噪专项测试。

A1：①自动扫描启动读持久化 next_at、过期补跑（重启不推后）；
②内部心跳键免审计；③备份启动超 26h 补跑 + 失败 TG 告警（按日去重）。
A4：①一集更新合并一条通知（转存/订阅两引擎不重复发）；
②预算/积分不足/解锁失败通知持久去重（跨轮次/重启，按日/按候选）；
③pt_checkin TG 开关进设置 UI；④暂存空间告警开关归位 tg_notify_staging。

全部 mock，不联网、不用真实凭据。
"""

from __future__ import annotations

import asyncio
import json
from datetime import datetime, timedelta, timezone
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from app.backup import auto_backup_overdue
from app.config import AUDIT_EXEMPT_KEYS, SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.main import _backup_scheduler_loop, _run_auto_backup_once, create_app
from app.notify import TG_EVENT_KEYS, tg_event_enabled
from app.settings_center import TG_EVENT_LABELS
from app.staging_uploader import _default_notifier
from app.tesee import models
from app.tesee.clients.common import ResourceCandidate, TransferResult, UnlockResult
from app.tesee.engine.subs import SubsEngine
from app.tesee.engine.transfer import TransferEngine
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_image_downloader,
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)


def _iso(dt: datetime) -> str:
    return dt.astimezone(timezone.utc).isoformat(timespec="seconds")


# ---------------------------------------------------------------------------
# A1① 自动扫描：启动读持久化 next_at / 过期补跑 / 重启不推后
# ---------------------------------------------------------------------------

async def _run_loop_briefly(runtime, seconds: float = 0.35) -> list[int]:
    calls: list[int] = []

    async def fake_once(*args, **kwargs):
        calls.append(1)
        return {"libraries": 0, "added": 0, "skipped": ""}

    runtime.run_auto_scan_once = fake_once
    runtime.auto_scan_interval_sec = 24 * 3600.0  # 24h 间隔不变
    task = asyncio.create_task(runtime._auto_scan_loop())
    try:
        await asyncio.sleep(seconds)
    finally:
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
    return calls


async def test_auto_scan_startup_catches_up_overdue(ms_runtime):
    now = datetime.now(timezone.utc)
    ms_runtime.settings.set("media_auto_scan_last_at", _iso(now - timedelta(hours=25)))
    ms_runtime.settings.set("media_auto_scan_next_at", _iso(now - timedelta(hours=1)))
    calls = await _run_loop_briefly(ms_runtime)
    assert calls == [1]  # 过期立即补跑一轮
    # 跑完后 next_at 推到约 24h 后并持久化
    next_at = datetime.fromisoformat(
        ms_runtime.settings.get("media_auto_scan_next_at"))
    assert next_at > now + timedelta(hours=23)


async def test_auto_scan_startup_does_not_postpone_future_plan(ms_runtime):
    """重启不推后：持久化 next_at 在 2h 后，启动后仍按原计划等。"""
    now = datetime.now(timezone.utc)
    planned = now + timedelta(hours=2)
    ms_runtime.settings.set("media_auto_scan_last_at", _iso(now - timedelta(hours=22)))
    ms_runtime.settings.set("media_auto_scan_next_at", _iso(planned))
    calls = await _run_loop_briefly(ms_runtime)
    assert calls == []  # 未到期不跑
    persisted = datetime.fromisoformat(
        ms_runtime.settings.get("media_auto_scan_next_at"))
    # 旧逻辑会无条件推到 now+24h；新逻辑保持原计划（±60s）
    assert abs((persisted - planned).total_seconds()) < 60


async def test_auto_scan_startup_recovers_from_pushed_next_at(ms_runtime):
    """旧版本反复重启把 next_at 推到 +23h，但 last_at 已是 3 天前：补跑。"""
    now = datetime.now(timezone.utc)
    ms_runtime.settings.set("media_auto_scan_last_at", _iso(now - timedelta(days=3)))
    ms_runtime.settings.set("media_auto_scan_next_at", _iso(now + timedelta(hours=23)))
    calls = await _run_loop_briefly(ms_runtime)
    assert calls == [1]


async def test_auto_scan_first_ever_waits_one_interval(ms_runtime):
    ms_runtime.settings.set("media_auto_scan_last_at", "")
    ms_runtime.settings.set("media_auto_scan_next_at", "")
    calls = await _run_loop_briefly(ms_runtime)
    assert calls == []
    next_at = datetime.fromisoformat(
        ms_runtime.settings.get("media_auto_scan_next_at"))
    assert next_at > datetime.now(timezone.utc) + timedelta(hours=23)


# ---------------------------------------------------------------------------
# A1② 内部心跳键免审计
# ---------------------------------------------------------------------------

def test_heartbeat_keys_exempt_from_settings_audit(tmp_path):
    db = Database(tmp_path / "audit.db")
    db.init()
    store = SettingsStore(db, CredentialCipher(tmp_path / "data"))
    heartbeat = [
        "tg_link_bot_last_poll_at", "tg_link_bot_last_message_at",
        "staging_last_run_at", "staging_last_result",
        "staging_space_alert_active", "media_auto_scan_next_at",
        "media_auto_scan_last_at", "media_auto_scan_last_result",
        "tg_notify_dedup_state", "backup_failure_alert_date",
        "maintenance_last_run", "last_backup_at",
    ]
    for key in heartbeat:
        assert key in AUDIT_EXEMPT_KEYS
    for i in range(3):
        for key in heartbeat:
            store.set(key, f"2026-12-12T00:0{i}:00+00:00")
    store.set("tg_notify_enabled", "0")  # 真正的配置变更照常审计
    rows = db.list_settings_audit(200)
    assert [r["key"] for r in rows] == ["tg_notify_enabled"]
    # 值照常落库（只免审计）
    assert store.get("tg_link_bot_last_poll_at").endswith("00:02:00+00:00")


# ---------------------------------------------------------------------------
# A1③ 备份：超 26h 判定 / 启动补跑 / 失败 TG 告警按日去重
# ---------------------------------------------------------------------------

def test_auto_backup_overdue_threshold():
    now = datetime.now(timezone.utc)
    assert auto_backup_overdue({}, now) is True  # 从未备份
    assert auto_backup_overdue({"last_backup_at": "不是时间"}, now) is True
    assert auto_backup_overdue(
        {"last_backup_at": _iso(now - timedelta(hours=25))}, now) is False
    assert auto_backup_overdue(
        {"last_backup_at": _iso(now - timedelta(hours=27))}, now) is True


def _fake_backup_app(tmp_path, settings: dict):
    return SimpleNamespace(state=SimpleNamespace(
        settings=settings,
        db=SimpleNamespace(path=str(tmp_path / "x.db")),
        data_dir=tmp_path))


async def test_backup_startup_catchup_only_when_overdue(tmp_path, monkeypatch):
    import app.backup as backup_mod
    import app.settings_center as sc_mod

    ran: list[int] = []
    monkeypatch.setattr(sc_mod, "build_export", lambda settings: {})
    monkeypatch.setattr(
        backup_mod, "run_auto_backup",
        lambda *a, **kw: ran.append(1) or {"path": "auto-x.tesee-backup"})

    # 超 26h：启动立即补跑
    old = _iso(datetime.now(timezone.utc) - timedelta(hours=30))
    task = asyncio.create_task(_backup_scheduler_loop(
        _fake_backup_app(tmp_path, {"last_backup_at": old})))
    try:
        await asyncio.sleep(0.3)
        assert ran == [1]
    finally:
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task

    # 25h 内刚备份过：启动不补跑
    ran.clear()
    recent = _iso(datetime.now(timezone.utc) - timedelta(hours=25))
    task = asyncio.create_task(_backup_scheduler_loop(
        _fake_backup_app(tmp_path, {"last_backup_at": recent})))
    try:
        await asyncio.sleep(0.3)
        assert ran == []
    finally:
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task


async def test_backup_failure_tg_alert_once_per_day(tmp_path, monkeypatch):
    import app.backup as backup_mod
    import app.notify as notify_mod
    import app.settings_center as sc_mod

    sent: list[str] = []

    async def fake_tg_send(token, chat_id, text, client=None):
        sent.append(text)
        return True

    def boom(*a, **kw):
        raise RuntimeError("磁盘满（模拟）")

    monkeypatch.setattr(sc_mod, "build_export", lambda settings: {})
    monkeypatch.setattr(backup_mod, "run_auto_backup", boom)
    monkeypatch.setattr(notify_mod, "tg_send", fake_tg_send)

    settings = {"tg_bot_token": "fake-token", "tg_chat_id": "123"}
    app = _fake_backup_app(tmp_path, settings)
    assert await _run_auto_backup_once(app, "启动补跑") is False
    assert await _run_auto_backup_once(app, "定时") is False
    assert len(sent) == 1  # 同日只告警一条
    assert "自动备份失败" in sent[0]
    assert settings["backup_failure_alert_date"] == \
        datetime.now().astimezone().date().isoformat()

    # 关掉备份告警开关：不再发送（且不记去重日期）
    settings2 = {"tg_bot_token": "fake-token", "tg_chat_id": "123",
                 "tg_notify_backup": "0"}
    app2 = _fake_backup_app(tmp_path, settings2)
    assert await _run_auto_backup_once(app2, "定时") is False
    assert len(sent) == 1
    assert "backup_failure_alert_date" not in settings2


# ---------------------------------------------------------------------------
# A4 订阅引擎假件
# ---------------------------------------------------------------------------

class FakeHDHaven:
    def __init__(self, points: int = 100, unlock_error: Exception | None = None):
        self.unlocks = 0
        self.points = points
        self.unlock_error = unlock_error

    async def search(self, keyword, media_type=""):
        return [ResourceCandidate(
            source="hdhaven", slug="abc123", title="醉梦 第1-18集 1080p",
            media_type="tv", tmdb_id="279923", episode_range="第1-18集",
            res="1080p", size_bytes=int(20e9), size_text="20G",
            pan_type="guangya", points=5, needs_unlock=True,
        )]

    async def profile(self):
        return {"points": self.points, "nickname": "tester"}

    async def unlock(self, candidate):
        self.unlocks += 1
        if self.unlock_error is not None:
            raise self.unlock_error
        before = self.points
        self.points -= 5
        return UnlockResult(
            link="https://www.guangyapan.com/s/xyz?code=ab12",
            pan_type="guangya", points_before=before,
            points_after=self.points)


class FakeGuangya:
    def __init__(self, ok: bool = True):
        self.calls = 0
        self.ok = ok

    async def transfer_share(self, link, target_dir=""):
        self.calls += 1
        return TransferResult(
            ok=self.ok, status="ok" if self.ok else "failed",
            detail="转存成功" if self.ok else "网盘接口失败（模拟）",
            target_dir=target_dir)


@pytest.fixture()
def subs_env(tmp_path):
    db = Database(tmp_path / "subs.db")
    db.init()
    settings = SettingsStore(db, CredentialCipher(tmp_path / "data"))
    settings.set("search_interval_sec", "0")
    settings.set("auto_unlock", "1")
    settings.set("unlock_daily_max", "50")
    settings.set("unlock_max_per_run", "3")
    rule_id = models.create_rule(
        db, name="剧集规则", media_type="tv", pans="guangya",
        auto_unlock=True, auto_transfer=True, target_res="1080p")
    models.create_sub(
        db, title="醉梦", media_type="tv", tmdb_id="279923",
        rule_id=rule_id, pan_pref="guangya")
    return db, settings


def _make_engine(db, settings, hdhaven, guangya, notes):
    transfer = TransferEngine(
        db, settings, clients={"guangya": guangya}, notify=notes.append)
    return SubsEngine(
        db, settings, clients={"hdhaven": hdhaven, "guangya": guangya},
        transfer_engine=transfer, notify=notes.append)


# ---------------------------------------------------------------------------
# A4① 一集更新合并一条通知
# ---------------------------------------------------------------------------

async def test_episode_update_sends_single_merged_notification(subs_env):
    db, settings = subs_env
    notes: list[str] = []
    engine = _make_engine(db, settings, FakeHDHaven(), FakeGuangya(), notes)
    summary = await engine.run_once()
    assert summary["transferred"] == 1
    # 旧行为两条（转存引擎「✅ 已转存到光鸭：醉梦」+ 订阅引擎「✅《醉梦》更新…」）
    assert len(notes) == 1, notes
    assert "《醉梦》更新" in notes[0] and "已转存到光鸭" in notes[0]


async def test_merged_notification_respects_either_switch(subs_env):
    """unlock 关、transfer 开：合并通知仍发（旧行为靠转存引擎那条）。"""
    db, settings = subs_env
    settings.set("tg_notify_unlock", "0")
    settings.set("tg_notify_transfer", "1")
    notes: list[str] = []
    engine = _make_engine(db, settings, FakeHDHaven(), FakeGuangya(), notes)
    summary = await engine.run_once()
    assert summary["transferred"] == 1
    assert len(notes) == 1 and "已转存到光鸭" in notes[0]

    # 两者都关：静默
    settings.set("tg_notify_transfer", "0")
    notes.clear()
    engine2 = _make_engine(db, settings, FakeHDHaven(), FakeGuangya(), notes)
    await engine2.run_once()
    assert notes == []


async def test_transfer_failure_single_notification_across_rounds(subs_env):
    db, settings = subs_env
    notes: list[str] = []
    guangya = FakeGuangya(ok=False)
    engine = _make_engine(db, settings, FakeHDHaven(), guangya, notes)
    await engine.run_once()
    await engine.run_once()  # 下一轮重试转存仍失败
    failures = [n for n in notes if "转存失败" in n]
    assert guangya.calls >= 2  # 确实重试了
    assert len(failures) == 1, notes  # 同候选同日只通知一条


# ---------------------------------------------------------------------------
# A4② 预算/积分/解锁失败持久去重
# ---------------------------------------------------------------------------

def test_dedup_claim_persistent_across_restart_and_day_rollover():
    settings: dict = {}
    notes: list[str] = []
    engine = SubsEngine(None, settings, notify=notes.append)
    assert engine._notify_dedup_claim("budget:1") is True
    assert engine._notify_dedup_claim("budget:1") is False
    # 新引擎实例（模拟重启/新轮次）读持久状态，仍去重
    engine2 = SubsEngine(None, settings, notify=notes.append)
    assert engine2._notify_dedup_claim("budget:1") is False
    assert engine2._notify_dedup_claim("budget:2") is True  # 不同订阅不互斥
    # 昨天的记录：今日可再发一条
    yesterday = (datetime.now().astimezone().date()
                 - timedelta(days=1)).isoformat()
    state = json.loads(settings["tg_notify_dedup_state"])
    state["reserve:1:abc"] = yesterday
    settings["tg_notify_dedup_state"] = json.dumps(state)
    assert engine2._notify_dedup_claim("reserve:1:abc") is True
    # 开关关闭时不认领：打开后仍能收到
    settings["tg_notify_unlock"] = "0"
    assert engine2._notify_dedup_claim("unlock_fail:1:abc:error") is False
    settings["tg_notify_unlock"] = "1"
    assert engine2._notify_dedup_claim("unlock_fail:1:abc:error") is True


async def test_insufficient_points_notified_once_across_rounds(subs_env):
    db, settings = subs_env
    notes: list[str] = []
    engine = _make_engine(
        db, settings, FakeHDHaven(points=3), FakeGuangya(), notes)
    await engine.run_once()
    first_round = list(notes)
    await engine.run_once()  # 30 分钟后下一轮：旧行为重复发
    assert len([n for n in notes if n.startswith("⚠️ 积分不足")]) == 1, notes
    assert notes == first_round  # 第二轮零新增通知


async def test_unlock_failure_notified_once_across_rounds(subs_env):
    db, settings = subs_env
    notes: list[str] = []
    hdhaven = FakeHDHaven(unlock_error=RuntimeError("接口超时（模拟）"))
    engine = _make_engine(db, settings, hdhaven, FakeGuangya(), notes)
    await engine.run_once()
    await engine.run_once()
    assert hdhaven.unlocks == 2  # 每轮仍尝试解锁
    assert len([n for n in notes if "解锁失败" in n]) == 1, notes


# ---------------------------------------------------------------------------
# A4③ pt_checkin 开关进 UI / A4④ 暂存告警开关归位
# ---------------------------------------------------------------------------

def test_pt_checkin_and_staging_switches_in_notify_ui(tmp_path):
    labels = dict(TG_EVENT_LABELS)
    assert labels["pt_checkin"] == "PT签到"
    assert labels["staging"] == "暂存上云（含空间告警）"
    assert labels["backup"] == "备份失败告警"
    assert TG_EVENT_KEYS["pt_checkin"] == "tg_notify_pt_checkin"
    assert TG_EVENT_KEYS["staging"] == "tg_notify_staging"

    app = create_app(tmp_path / "data", start_watcher=False)
    with TestClient(app) as client:
        resp = client.post("/setup", data={
            "username": "admin", "password": "secret123",
            "confirm": "secret123"}, follow_redirects=False)
        assert resp.status_code == 303, resp.text
        html = client.get("/settings").text
        # 分事件开关逐项渲染（含新三项）
        for key in ("tg_notify_pt_checkin", "tg_notify_staging",
                    "tg_notify_backup"):
            assert f'name="{key}"' in html
        # 保存通知设置：只勾 pt_checkin，其余分开关落 0
        resp = client.post("/settings/notify", data={
            "tg_notify_enabled": "1", "tg_notify_pt_checkin": "1",
        }, follow_redirects=False)
        assert resp.status_code == 303, resp.text
        settings = app.state.settings
        assert settings.get("tg_notify_pt_checkin") == "1"
        assert settings.get("tg_notify_staging") == "0"
        assert tg_event_enabled(settings, "pt_checkin") is True
        assert tg_event_enabled(settings, "staging") is False


async def test_staging_alert_uses_staging_switch_not_download(monkeypatch):
    import app.notify as notify_mod

    sent: list[str] = []

    async def fake_tg_send(token, chat_id, text, client=None):
        sent.append(text)
        return True

    monkeypatch.setattr(notify_mod, "tg_send", fake_tg_send)
    base = {"tg_bot_token": "fake-token", "tg_chat_id": "123"}

    # 下载归档关、暂存开：空间告警照发（旧行为被 download 开关误杀）
    settings = {**base, "tg_notify_download": "0", "tg_notify_staging": "1"}
    assert await _default_notifier(settings, "空间告警") is True
    assert sent == ["空间告警"]

    # 暂存关、下载归档开：不发（开关归位后以暂存开关为准）
    settings = {**base, "tg_notify_download": "1", "tg_notify_staging": "0"}
    assert await _default_notifier(settings, "空间告警2") is False
    assert sent == ["空间告警"]
