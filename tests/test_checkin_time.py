"""每日签到时间可自定义（checkin_time，默认 06:13）测试。

口径：
- 设置键 checkin_time 为准，历史键 checkin_hour/minute 兼容回落；
- 保存校验 HH:MM（00:00–23:59），非法拒绝且不落库；
- 调度循环 30 秒内感知变更并重算下一次：改到近未来到点触发，
  改到今日已过时刻下一次为次日，跨午夜正确；
- 改时间不触发当日重复签到（引擎当日幂等闸门）。
"""
from __future__ import annotations

import asyncio
import sys
from datetime import datetime, timedelta
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.config import (DEFAULT_SETTINGS, effective_checkin_hhmm,  # noqa: E402
                        effective_pt_checkin_hhmm, format_checkin_hhmm,
                        format_pt_checkin_hhmm, parse_hhmm)
from app.main import create_app  # noqa: E402
from app.tesee import scheduler as scheduler_mod  # noqa: E402
from app.tesee.scheduler import Scheduler  # noqa: E402

PASSWORD = "test-pass-123"


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303, resp.text
        yield c


# ---------------------------------------------------------------------------
# 解析与有效值口径
# ---------------------------------------------------------------------------

def test_parse_hhmm_range():
    assert parse_hhmm("06:13") == (6, 13)
    assert parse_hhmm("0:00") == (0, 0)
    assert parse_hhmm("23:59") == (23, 59)
    assert parse_hhmm("24:00") is None
    assert parse_hhmm("12:60") is None
    assert parse_hhmm("25:70") is None
    assert parse_hhmm("abc") is None
    assert parse_hhmm("") is None
    assert parse_hhmm(None) is None


def test_effective_checkin_default_and_precedence():
    assert DEFAULT_SETTINGS["checkin_time"] == "06:13"
    assert effective_checkin_hhmm(None) == (6, 13)
    assert effective_checkin_hhmm({}) == (6, 13)
    # checkin_time 为准
    assert effective_checkin_hhmm({"checkin_time": "07:30"}) == (7, 30)
    assert effective_checkin_hhmm(
        {"checkin_time": "07:30", "checkin_hour": "9", "checkin_minute": "9"}
    ) == (7, 30)
    # 历史键回落
    assert effective_checkin_hhmm(
        {"checkin_hour": "7", "checkin_minute": "5"}) == (7, 5)
    # 非法落库值逐级回落，不抛错
    assert effective_checkin_hhmm({"checkin_time": "25:70"}) == (6, 13)
    assert effective_checkin_hhmm(
        {"checkin_time": "25:70", "checkin_hour": "8", "checkin_minute": "1"}
    ) == (8, 1)
    assert effective_checkin_hhmm(
        {"checkin_hour": "99", "checkin_minute": "99"}) == (6, 13)
    assert format_checkin_hhmm({"checkin_time": "7:05"}) == "07:05"


def test_effective_checkin_with_real_store(app):
    settings = app.state.settings
    assert effective_checkin_hhmm(settings) == (6, 13)  # 未落库走默认
    settings.set("checkin_hour", "7")
    settings.set("checkin_minute", "5")
    assert effective_checkin_hhmm(settings) == (7, 5)  # 历史键
    settings.set("checkin_time", "08:45")
    assert effective_checkin_hhmm(settings) == (8, 45)  # 新键优先


# ---------------------------------------------------------------------------
# 设置保存：读写往返 + 格式校验
# ---------------------------------------------------------------------------

def test_checkin_time_save_roundtrip_and_validation(app, client):
    """入口在签到页：保存走 /tesee/checkins/checkin-time，保存后页面回显。"""
    settings = app.state.settings
    resp = client.post("/tesee/checkins/checkin-time",
                       data={"checkin_time": "07:30"}, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].split("?")[0] == "/tesee/checkins"
    assert settings.get("checkin_time") == "07:30"
    # 历史键不再双写
    assert settings.get("checkin_hour") == ""
    assert settings.get("checkin_minute") == ""
    assert effective_checkin_hhmm(settings) == (7, 30)

    page = client.get("/tesee/checkins")
    assert page.status_code == 200
    # 页内控件位于「自动签到」区块：time 输入 + 保存，回显每日时刻与下次运行
    assert 'id="checkin-time"' in page.text
    assert 'action="/tesee/checkins/checkin-time"' in page.text
    assert 'type="time" name="checkin_time" value="07:30"' in page.text
    assert "每日 07:30 自动签到" in page.text
    assert "下次运行" in page.text
    # 设置页不再有签到时间输入，只留指引
    subs_page = client.get("/tesee/subs/settings")
    assert 'name="checkin_time"' not in subs_page.text
    assert 'href="/tesee/checkins#checkin-time"' in subs_page.text

    # 非法值拒绝并提示，且不改动已存值
    for bad in ("24:00", "12:60", "abc", "7:5x", ""):
        resp = client.post("/tesee/checkins/checkin-time",
                           data={"checkin_time": bad},
                           follow_redirects=False)
        assert resp.status_code == 303
        assert "err=" in resp.headers["location"], bad
        assert settings.get("checkin_time") == "07:30", bad

    # 边界值可存
    for good, expect in (("00:00", "00:00"), ("23:59", "23:59"), ("7:05", "07:05")):
        resp = client.post("/tesee/checkins/checkin-time",
                           data={"checkin_time": good},
                           follow_redirects=False)
        assert resp.status_code == 303
        assert "err=" not in resp.headers["location"], good
        assert settings.get("checkin_time") == expect

    # 旧设置保存路径仍兼容 checkin_time（历史表单/导入不失效）
    resp = client.post("/settings/subs", data={
        "unlock_daily_max": "0", "unlock_max_per_run": "3",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "daily_briefing_time": "09:00",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert settings.get("checkin_time") == "06:13"


def test_checkin_time_import_legacy_keys(app):
    from app.settings_center import apply_import, build_export

    settings = app.state.settings
    # 只导入历史键 → 合并为 canonical checkin_time
    result = apply_import(settings, app.state.db,
                          {"checkin_hour": "9", "checkin_minute": "15"})
    assert result["counts"]["failed"] == 0
    assert settings.get("checkin_time") == "09:15"
    # 导入 checkin_time → 历史键不回写
    apply_import(settings, app.state.db, {"checkin_time": "05:40"})
    assert settings.get("checkin_time") == "05:40"
    # 导出只有 canonical 单键
    doc = build_export(settings)
    assert doc["settings"]["checkin_time"] == "05:40"
    assert "checkin_hour" not in doc["settings"]
    assert "checkin_minute" not in doc["settings"]


# ---------------------------------------------------------------------------
# 下一次运行计算
# ---------------------------------------------------------------------------

def _sched(settings):
    return Scheduler(None, settings, object(), object())


def test_next_checkin_before_after_and_midnight():
    sched = _sched({"checkin_time": "06:13"})
    # 改时间前
    assert sched._next_checkin(datetime(2026, 12, 11, 5, 0)) == \
        datetime(2026, 12, 11, 6, 13)
    assert sched._next_checkin(datetime(2026, 12, 11, 6, 13)) == \
        datetime(2026, 12, 12, 6, 13)  # 恰到点视为已过 → 次日
    # 改到已过时刻 → 次日
    sched2 = _sched({"checkin_time": "05:00"})
    assert sched2._next_checkin(datetime(2026, 12, 11, 20, 10)) == \
        datetime(2026, 12, 12, 5, 0)
    # 改到近未来 → 今日
    sched3 = _sched({"checkin_time": "20:15"})
    assert sched3._next_checkin(datetime(2026, 12, 11, 20, 10)) == \
        datetime(2026, 12, 11, 20, 15)
    # 跨午夜
    sched4 = _sched({"checkin_time": "00:05"})
    assert sched4._next_checkin(datetime(2026, 12, 11, 23, 59)) == \
        datetime(2026, 12, 12, 0, 5)
    assert sched4._next_checkin(datetime(2026, 12, 12, 0, 3)) == \
        datetime(2026, 12, 12, 0, 5)
    assert sched4._next_checkin(datetime(2026, 12, 12, 0, 5)) == \
        datetime(2026, 12, 13, 0, 5)


# ---------------------------------------------------------------------------
# 调度循环感知变更（假时钟）
# ---------------------------------------------------------------------------

class _FakeDateTime(datetime):
    _now = datetime(2026, 12, 11, 5, 0, 0)

    @classmethod
    def now(cls, tz=None):
        return cls._now


class _CountingEngine:
    def __init__(self):
        self.calls = 0
        self.fired_at: list[datetime] = []

    async def run_once(self, force=False):
        self.calls += 1
        self.fired_at.append(_FakeDateTime._now)
        return {"ok": True}


def _run_loop_scenario(monkeypatch, *, start, initial_time, actions,
                       step_sec=20, max_steps=400, kind="cloud"):
    """驱动签到循环（kind=cloud→_checkin_loop，pt→_pt_checkin_loop）：
    假时钟按 step_sec 推进，actions 为 [(推进秒数阈值, 回调)]，
    回调可改 settings。返回 (engine, next_runs)。"""
    monkeypatch.setattr(scheduler_mod, "datetime", _FakeDateTime)
    _FakeDateTime._now = start
    if kind == "pt":
        settings = {"pt_checkin_time": initial_time, "pt_checkin_enabled": "1"}
        engine = _CountingEngine()
        sched = Scheduler(None, settings, object(), object(),
                          pt_checkin_engine=engine)
        task_name = "pt_checkin"
    else:
        settings = {"checkin_time": initial_time, "checkin_enabled": "1"}
        engine = _CountingEngine()
        sched = Scheduler(None, settings, object(), engine)
        task_name = "checkin"
    sched._stop_event = asyncio.Event()
    next_runs: list[str] = []
    orig_set_task = sched._set_task

    def record_set_task(name, **kwargs):
        if name == task_name and kwargs.get("next_run"):
            next_runs.append(kwargs["next_run"])
        return orig_set_task(name, **kwargs)

    sched._set_task = record_set_task
    elapsed = {"sec": 0.0}
    pending = list(actions)

    async def fake_sleep(seconds):
        advance = min(float(seconds), float(step_sec)) if seconds > 0 else 0.0
        _FakeDateTime._now += timedelta(seconds=advance)
        elapsed["sec"] += advance
        while pending and elapsed["sec"] >= pending[0][0]:
            _, fn = pending.pop(0)
            fn(settings, sched)
        if elapsed["sec"] >= step_sec * max_steps:
            sched._stop_event.set()
        await asyncio.sleep(0)

    sched._sleep = fake_sleep

    async def _run():
        loop = sched._pt_checkin_loop if kind == "pt" else sched._checkin_loop
        task = asyncio.create_task(loop())
        try:
            await asyncio.wait_for(task, timeout=10)
        except asyncio.TimeoutError:
            sched._stop_event.set()
            task.cancel()
            await asyncio.gather(task, return_exceptions=True)

    asyncio.run(_run())
    return engine, next_runs


def test_loop_senses_change_to_near_future(monkeypatch):
    """20:10 场景等价：05:00 启动、原定 06:13，05:02 改到 05:10 → 今日 05:10 触发。"""
    def change(settings, sched):
        settings["checkin_time"] = "05:10"

    engine, next_runs = _run_loop_scenario(
        monkeypatch,
        start=datetime(2026, 12, 11, 5, 0, 0),
        initial_time="06:13",
        actions=[(120, change), (900, lambda s, sc: sc._stop_event.set())],
    )
    assert engine.calls == 1
    assert engine.fired_at[0] == datetime(2026, 12, 11, 5, 10)
    assert "2026-12-11 05:10:00" in next_runs  # tasks 下次运行已更新


def test_loop_change_to_past_time_waits_next_day(monkeypatch):
    """改到今日已过时刻：不补签，下一次为次日。"""
    def change(settings, sched):
        settings["checkin_time"] = "04:00"

    engine, next_runs = _run_loop_scenario(
        monkeypatch,
        start=datetime(2026, 12, 11, 5, 0, 0),
        initial_time="06:13",
        actions=[(120, change), (600, lambda s, sc: sc._stop_event.set())],
    )
    assert engine.calls == 0
    assert next_runs[-1] == "2026-12-12 04:00:00"


def test_loop_change_crossing_within_sense_window(monkeypatch):
    """感知 tick 恰好跨过新时刻（步长 90s）：窗口内到点仍触发一次。"""
    def change(settings, sched):
        settings["checkin_time"] = "05:10"

    engine, _ = _run_loop_scenario(
        monkeypatch,
        start=datetime(2026, 12, 11, 5, 8, 30),
        initial_time="06:13",
        actions=[(60, change), (600, lambda s, sc: sc._stop_event.set())],
        step_sec=90,
    )
    assert engine.calls == 1
    assert engine.fired_at[0] >= datetime(2026, 12, 11, 5, 10)


def test_loop_startup_catchup_only_when_time_passed(monkeypatch):
    """启动补跑：今日时刻已过 → 立即补跑一次；未到 → 等到点。"""
    engine, _ = _run_loop_scenario(
        monkeypatch,
        start=datetime(2026, 12, 11, 20, 0, 0),
        initial_time="06:13",
        actions=[(300, lambda s, sc: sc._stop_event.set())],
    )
    assert engine.calls == 1
    assert engine.fired_at[0] < datetime(2026, 12, 11, 20, 2)

    engine2, _ = _run_loop_scenario(
        monkeypatch,
        start=datetime(2026, 12, 11, 5, 0, 0),
        initial_time="06:13",
        actions=[(300, lambda s, sc: sc._stop_event.set())],
    )
    assert engine2.calls == 0


# ---------------------------------------------------------------------------
# 改时间后当日不重复签（引擎当日幂等闸门）
# ---------------------------------------------------------------------------

def test_no_repeat_checkin_same_day_after_time_change(app):
    from app.tesee.engine.checkin import CheckinEngine

    class FakeJying:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            return {"points": 5, "message": "签到成功", "total": 105}

    async def _run():
        settings = app.state.settings
        jying = FakeJying()
        engine = CheckinEngine(app.state.db, settings, {"jying": jying})
        settings.set("checkin_time", "06:13")
        first = await engine.run_once()
        assert first["jying"]["ok"] is True and jying.calls == 1
        # 改签到时间后调度再次触发：当日已成功 → 不再发请求
        settings.set("checkin_time", "20:15")
        second = await engine.run_once()
        assert second["jying"]["skipped"] is True
        assert second["jying"]["message"] == "今日已签到"
        assert jying.calls == 1

    asyncio.run(_run())


# ---------------------------------------------------------------------------
# PT 签到时间（pt_checkin_time，明确 HH:MM，默认 07:30）
# ---------------------------------------------------------------------------

def test_pt_checkin_time_effective_default():
    assert DEFAULT_SETTINGS["pt_checkin_time"] == "07:30"
    assert effective_pt_checkin_hhmm(None) == (7, 30)
    assert effective_pt_checkin_hhmm({}) == (7, 30)
    assert effective_pt_checkin_hhmm({"pt_checkin_time": ""}) == (7, 30)
    assert effective_pt_checkin_hhmm({"pt_checkin_time": "25:70"}) == (7, 30)
    assert effective_pt_checkin_hhmm({"pt_checkin_time": "09:15"}) == (9, 15)
    assert format_pt_checkin_hhmm({"pt_checkin_time": "9:05"}) == "09:05"


def test_next_pt_checkin_explicit():
    sched = _sched({"pt_checkin_time": "07:30"})
    assert sched._next_pt_checkin(datetime(2026, 12, 11, 6, 0)) == \
        datetime(2026, 12, 11, 7, 30)
    assert sched._next_pt_checkin(datetime(2026, 12, 11, 7, 30)) == \
        datetime(2026, 12, 12, 7, 30)
    # 跨午夜
    sched2 = _sched({"pt_checkin_time": "00:10"})
    assert sched2._next_pt_checkin(datetime(2026, 12, 11, 23, 59)) == \
        datetime(2026, 12, 12, 0, 10)
    # 未设置 → 默认 07:30（不再随机）
    sched3 = _sched({})
    assert sched3._next_pt_checkin(datetime(2026, 12, 11, 6, 0)) == \
        datetime(2026, 12, 11, 7, 30)


def test_pt_checkin_time_save_on_checkin_page_and_pt_settings(app, client):
    """签到页与 PT 设置读写同一 pt_checkin_time 键，两处回显一致。"""
    settings = app.state.settings
    page = client.get("/tesee/checkins")
    # PT 区块页内控件：time 输入 + 保存，回显每日时刻
    assert 'id="pt-checkin-time"' in page.text
    assert 'action="/tesee/checkins/pt-checkin-time"' in page.text
    assert 'type="time" name="pt_checkin_time" value="07:30"' in page.text
    assert "每日 07:30 自动签到" in page.text

    resp = client.post("/tesee/checkins/pt-checkin-time",
                       data={"pt_checkin_time": "08:20"}, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].split("?")[0] == "/tesee/checkins"
    assert settings.get("pt_checkin_time") == "08:20"
    page = client.get("/tesee/checkins")
    assert 'value="08:20"' in page.text
    pt_page = client.get("/pt/settings")
    assert 'value="08:20"' not in pt_page.text  # PT 设置不再只读回显
    assert 'href="/tesee/checkins#pt-checkin-time"' in pt_page.text

    # 非法拒绝不改值
    resp = client.post("/tesee/checkins/pt-checkin-time",
                       data={"pt_checkin_time": "24:00"}, follow_redirects=False)
    assert "err=" in resp.headers["location"]
    assert settings.get("pt_checkin_time") == "08:20"

    # PT 设置保存后签到页回显新值；两控件独立（云盘时间不受影响）
    resp = client.post("/settings/pt/save", data={
        "pt_enabled": "1", "pt_checkin_enabled": "1",
        "pt_checkin_time": "9:05", "pt_poll_interval_sec": "1800",
        "pt_min_seeders": "1", "pt_max_per_run": "3",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert settings.get("pt_checkin_time") == "09:05"
    page = client.get("/tesee/checkins")
    assert 'value="09:05"' in page.text
    assert settings.get("checkin_time") in ("", "06:13")
    # PT 设置非法值拒绝
    resp = client.post("/settings/pt/save", data={
        "pt_enabled": "1", "pt_checkin_enabled": "1",
        "pt_checkin_time": "99:99", "pt_poll_interval_sec": "1800",
        "pt_min_seeders": "1", "pt_max_per_run": "3",
    }, follow_redirects=False)
    assert "err=" in resp.headers["location"]
    assert settings.get("pt_checkin_time") == "09:05"


def test_pt_loop_senses_change(monkeypatch):
    """PT 循环感知变更：改到近未来触发，改到已过时刻等次日。"""
    def change(settings, sched):
        settings["pt_checkin_time"] = "05:10"

    engine, next_runs = _run_loop_scenario(
        monkeypatch, kind="pt",
        start=datetime(2026, 12, 11, 5, 0, 0),
        initial_time="07:30",
        actions=[(120, change), (900, lambda s, sc: sc._stop_event.set())],
    )
    assert engine.calls == 1
    assert engine.fired_at[0] == datetime(2026, 12, 11, 5, 10)
    assert "2026-12-11 05:10:00" in next_runs

    def change_past(settings, sched):
        settings["pt_checkin_time"] = "04:00"

    engine2, next_runs2 = _run_loop_scenario(
        monkeypatch, kind="pt",
        start=datetime(2026, 12, 11, 5, 0, 0),
        initial_time="07:30",
        actions=[(120, change_past), (600, lambda s, sc: sc._stop_event.set())],
    )
    assert engine2.calls == 0
    assert next_runs2[-1] == "2026-12-12 04:00:00"


def test_checkin_page_dedup_status_cards(app, client):
    """今日区每站只一张状态卡（合并最新结果）；多条记录只在签到记录区。"""
    from datetime import date

    from app.tesee import models

    today = date.today().isoformat()
    # 聚影当日两条（先失败后成功）、HDHaven 两条失败、115 一条成功
    models.add_checkin(app.state.db, site="jying", day=today, ok=False,
                       points=0, message="签到失败：超时", total=0)
    models.add_checkin(app.state.db, site="jying", day=today, ok=True,
                       points=5, message="签到成功", total=105)
    models.add_checkin(app.state.db, site="hdhaven", day=today, ok=False,
                       points=0, message="待接口映射", total=0)
    models.add_checkin(app.state.db, site="hdhaven", day=today, ok=False,
                       points=0, message="待接口映射", total=0)
    models.add_checkin(app.state.db, site="p115", day=today, ok=True,
                       points=1, message="签到成功，连续 3 天", total=42)

    page = client.get("/tesee/checkins")
    assert page.status_code == 200
    today_section = page.text.split("<h2>今日</h2>")[1].split("<h2>PT 站点签到</h2>")[0]
    for label in ("聚影", "HDHaven", "影巢", "115"):
        assert today_section.count(f'<span class="record-title">{label}</span>') == 1, label
    # 合并最新结果：聚影以成功为准（徽标+积分+总积分）
    assert "今日已签到" in today_section
    assert "+5 积分" in today_section and "总积分 105" in today_section
    assert "+1 枫叶" in today_section and "余额 42" in today_section
    # 页面不保留历史/记录栏：全页每站标题只出现一次（状态卡）
    assert "<h2>签到记录</h2>" not in page.text
    assert "<h2>历史</h2>" not in page.text
    for label in ("聚影", "HDHaven", "影巢", "115"):
        assert page.text.count(f'<span class="record-title">{label}</span>') == 1, label


def test_stored_0630_is_control_default(app, client):
    """现网语义：已存 06:30 时控件默认值与调度下一次均为 06:30，不回退 06:13。"""
    settings = app.state.settings
    settings.set("checkin_time", "06:30")
    settings.set("checkin_hour", "6")
    settings.set("checkin_minute", "30")
    page = client.get("/tesee/checkins")
    assert 'type="time" name="checkin_time" value="06:30"' in page.text
    assert "每日 06:30 自动签到" in page.text
    sched = _sched(settings)
    assert sched._checkin_time() == (6, 30)
    assert sched._next_checkin(datetime(2026, 12, 11, 20, 29)) == \
        datetime(2026, 12, 12, 6, 30)


def test_pt_no_repeat_same_day_after_time_change(app):
    from app.pt import models as pt_models
    from app.pt.engine import PtCheckinEngine

    class FakeClient:
        def __init__(self):
            self.calls = 0

        async def attendance(self):
            self.calls += 1
            return {"status": "ok", "bonus": "88", "bonus_value": 88.0,
                    "streak_days": 3, "message": "签到成功"}

    settings = app.state.settings
    pt_models.save_site(app.state.db, settings, name="测试站",
                        base_url="https://pt.example.com",
                        cookie="c_secure_uid=1", enabled=True, priority=1,
                        category="tesee")
    fake = FakeClient()
    engine = PtCheckinEngine(app.state.db, settings,
                             site_client_factory=lambda site: fake,
                             request_interval_sec=0, retry_delay_sec=0)
    settings.set("pt_checkin_time", "07:30")
    summary = asyncio.run(engine.run_once())
    assert summary["ok"] == 1 and fake.calls == 1
    # 改 PT 签到时间后调度再次触发：当日已成功 → 不重复请求站点
    settings.set("pt_checkin_time", "20:15")
    summary2 = asyncio.run(engine.run_once())
    assert fake.calls == 1
    assert summary2["details"][0]["skipped"] is True
