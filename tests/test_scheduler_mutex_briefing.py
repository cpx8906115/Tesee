"""调度互斥/超时取消/每日追更简报去重回归（第一批调度组）。

覆盖：
- per-job 互斥：同 job 并发（手动双击、手动 vs 定时补跑）只跑一次，
  后到者返回 skipped=already_running 不排队；不同 job 互不阻塞；
  运行结束后可再次触发。
- run_coro 超时真正取消协程并等待清理完成才抛 TimeoutError
  （调度线程路径与无循环兜底路径）；取消后调度任务状态如实标记。
- 每日追更简报仿签到简报：daily_briefing_sent_date 成功才标记、
  当日已发跳过、手动 force 重发、发送失败抛错不标记可重试、
  开关关不标记；调度启动补跑（今日时刻已过）当日未发补发一次、
  已发不重发、失败记 ok=False 不报成功。
"""
from __future__ import annotations

import asyncio
import os
import tempfile
import threading
from types import SimpleNamespace

import pytest


class _Settings:
    def __init__(self, extra=None):
        self.values = {"tg_notify_enabled": "1"}
        if extra:
            self.values.update(extra)

    def get(self, key, default=""):
        return self.values.get(key, default)

    def get_secret(self, key, default=""):
        return self.get(key, default)

    def set(self, key, value):
        self.values[key] = value


def _sched(subs_engine, checkin_engine=None, settings=None):
    from app.tesee.scheduler import Scheduler

    return Scheduler(None, settings or _Settings(), subs_engine,
                     checkin_engine or SimpleNamespace())


# ---------------------------------------------------------------------------
# per-job 互斥
# ---------------------------------------------------------------------------

def test_same_job_concurrent_runs_once_and_reports_already_running():
    entered = []
    release = None

    class FakeSubs:
        async def run_once(self, force=False):
            entered.append(force)
            await release.wait()
            return {"errors": []}

        async def run_radar_once(self):
            return {"errors": [], "radar": True}

    async def main():
        nonlocal release
        release = asyncio.Event()
        sched = _sched(FakeSubs())
        first = asyncio.create_task(sched.run_job_now("tesee_subs"))
        await asyncio.sleep(0.05)
        assert entered == [True]
        # 双击/手动重叠：直接跳过，不排队、不重复执行
        second = await sched.run_job_now("tesee_subs")
        assert second["skipped"] == "already_running"
        assert second["running"] is True
        assert entered == [True]
        assert sched.status()["running_jobs"] == ["tesee_subs"]
        # 不同 job 不受影响
        radar = await sched.run_job_now("radar")
        assert radar["radar"] is True
        release.set()
        assert (await first) == {"errors": []}
        assert sched.status()["running_jobs"] == []
        # 结束后可再次触发
        again = await sched.run_job_now("tesee_subs")
        assert again == {"errors": []}
        assert entered == [True, True]

    asyncio.run(main())


def test_manual_and_scheduled_checkin_do_not_overlap():
    calls = []
    release = None

    class FakeCheckin:
        async def run_once(self, force=False):
            calls.append(force)
            await release.wait()
            return {"brief_sent": True}

    async def main():
        nonlocal release
        release = asyncio.Event()
        sched = _sched(SimpleNamespace(), checkin_engine=FakeCheckin())
        manual = asyncio.create_task(sched.run_job_now("checkin"))
        await asyncio.sleep(0.05)
        # 定时/补跑撞上手动：跳过，引擎只被调一次（手动 force=True）
        scheduled = await sched._run_checkin_once()
        assert scheduled["skipped"] == "already_running"
        assert calls == [True]
        release.set()
        await manual
        # 定时路径 force=False（当日幂等/简报每天一次不回退）
        await sched._run_checkin_once()
        assert calls == [True, False]

    asyncio.run(main())


def test_cancelled_manual_job_marks_task_not_ok():
    release = None

    class FakeSubs:
        async def run_once(self, force=False):
            await release.wait()
            return {"errors": []}

    async def main():
        nonlocal release
        release = asyncio.Event()
        sched = _sched(FakeSubs())
        records = []
        sched._set_task = lambda name, **kw: records.append((name, kw))
        task = asyncio.create_task(sched.run_job_now("tesee_subs"))
        await asyncio.sleep(0.05)
        task.cancel()
        with pytest.raises(asyncio.CancelledError):
            await task
        # 如实标记未完成，不报成功；互斥已释放可重试
        assert records[-1][1]["ok"] is False
        assert "已取消" in records[-1][1]["message"]
        assert sched.status()["running_jobs"] == []
        release.set()
        assert await sched.run_job_now("tesee_subs") == {"errors": []}

    asyncio.run(main())


# ---------------------------------------------------------------------------
# run_coro 超时取消
# ---------------------------------------------------------------------------

def _bare_runtime():
    from app.tesee.runtime import TeseeRuntime

    rt = object.__new__(TeseeRuntime)
    rt._loop = None
    rt._thread = None
    return rt


def test_run_coro_timeout_cancels_and_waits_cleanup_on_loop_thread():
    rt = _bare_runtime()
    loop = asyncio.new_event_loop()
    thread = threading.Thread(target=loop.run_forever, daemon=True)
    thread.start()
    rt._loop = loop
    cleaned = []

    async def hang():
        try:
            await asyncio.sleep(60)
        finally:
            cleaned.append(True)

    try:
        with pytest.raises(TimeoutError):
            rt.run_coro(hang(), timeout=0.2)
        # 抛超时前取消清理已完成，原任务不在后台继续跑
        assert cleaned == [True]

        async def quick():
            return 42

        assert rt.run_coro(quick(), timeout=5) == 42
    finally:
        loop.call_soon_threadsafe(loop.stop)
        thread.join(timeout=5)
        loop.close()


def test_run_coro_timeout_cancels_without_running_loop():
    rt = _bare_runtime()
    cleaned = []

    async def hang():
        try:
            await asyncio.sleep(60)
        finally:
            cleaned.append(True)

    with pytest.raises(TimeoutError):
        rt.run_coro(hang(), timeout=0.2)
    assert cleaned == [True]


# ---------------------------------------------------------------------------
# 每日追更简报去重/失败/force
# ---------------------------------------------------------------------------

def _briefing_engine(settings, notify):
    from app.db import Database
    from app.tesee.engine.subs import SubsEngine

    tmp = tempfile.mkdtemp()
    db = Database(os.path.join(tmp, "briefing.db"))
    db.init()
    return SubsEngine(db, settings, clients={}, notify=notify)


def test_daily_briefing_dedup_force_and_mark_after_success():
    from app.db import local_today_str

    settings = _Settings()
    notes = []
    engine = _briefing_engine(settings, notes.append)

    async def main():
        first = await engine.send_daily_briefing()
        second = await engine.send_daily_briefing()  # 重启补跑/定时重叠
        forced = await engine.send_daily_briefing(force=True)  # 手动重发
        return first, second, forced

    first, second, forced = asyncio.run(main())
    assert first["sent"] is True
    assert second["sent"] is False
    assert second["skipped"] == "already_sent"
    assert forced["sent"] is True
    assert len(notes) == 2
    assert settings.values["daily_briefing_sent_date"] == local_today_str()


def test_daily_briefing_failure_raises_and_not_marked():
    settings = _Settings()
    calls = []

    def flaky(text):
        calls.append(text)
        if len(calls) == 1:
            raise RuntimeError("tg down")

    engine = _briefing_engine(settings, flaky)

    async def main():
        with pytest.raises(RuntimeError, match="发送失败"):
            await engine.send_daily_briefing()
        assert "daily_briefing_sent_date" not in settings.values
        retry = await engine.send_daily_briefing()  # 失败后可重试补发
        assert retry["sent"] is True

    asyncio.run(main())
    assert len(calls) == 2
    assert "daily_briefing_sent_date" in settings.values


def test_daily_briefing_disabled_not_sent_not_marked():
    settings = _Settings({"tg_notify_daily_briefing": "0"})
    notes = []
    engine = _briefing_engine(settings, notes.append)
    result = asyncio.run(engine.send_daily_briefing())
    assert result["sent"] is False
    assert result["skipped"] == "disabled"
    assert notes == []
    assert "daily_briefing_sent_date" not in settings.values


def test_daily_briefing_tg_not_configured_skips_without_mark():
    from app.tesee.errors import make_error

    settings = _Settings()

    def unconfigured(text):
        raise make_error("not_configured", "未配置 TG chat_id")

    engine = _briefing_engine(settings, unconfigured)
    result = asyncio.run(engine.send_daily_briefing())
    assert result["sent"] is False
    assert result["skipped"] == "disabled"
    assert "daily_briefing_sent_date" not in settings.values


# ---------------------------------------------------------------------------
# 调度补跑：启动时今日时刻已过
# ---------------------------------------------------------------------------

def _briefing_sched(settings, engine):
    sched = _sched(engine, settings=settings)
    records = []
    sched._set_task = lambda name, **kw: records.append((name, kw))
    return sched, records


def test_briefing_catchup_sends_once_when_today_not_sent():
    # 简报时刻设为 00:00：启动补跑时今日时刻必已过
    settings = _Settings({"daily_briefing_time": "00:00"})
    notes = []
    engine = _briefing_engine(settings, notes.append)
    sched, records = _briefing_sched(settings, engine)

    async def main():
        sched._stop_event = asyncio.Event()

        sleeps = []

        async def no_sleep(seconds):
            sleeps.append(seconds)
            if len(sleeps) > 1:  # 首个 sleep(45) 后补跑，之后等待即停
                sched._stop_event.set()

        sched._sleep = no_sleep
        await sched._briefing_loop()

    asyncio.run(main())
    assert len(notes) == 1
    assert "daily_briefing_sent_date" in settings.values
    assert any(kw.get("ok") is True for _, kw in records)


def test_briefing_catchup_skips_when_already_sent_today():
    from app.db import local_today_str

    settings = _Settings({
        "daily_briefing_time": "00:00",
        "daily_briefing_sent_date": local_today_str(),
    })
    notes = []
    engine = _briefing_engine(settings, notes.append)
    sched, records = _briefing_sched(settings, engine)

    async def main():
        sched._stop_event = asyncio.Event()

        sleeps = []

        async def no_sleep(seconds):
            sleeps.append(seconds)
            if len(sleeps) > 1:
                sched._stop_event.set()

        sched._sleep = no_sleep
        await sched._briefing_loop()

    asyncio.run(main())
    assert notes == []  # 重启不重复刷简报
    assert any("今日简报已发送" in str(kw.get("message") or "")
               for _, kw in records)


def test_briefing_failure_marks_task_not_ok():
    settings = _Settings({"daily_briefing_time": "00:00"})

    def boom(text):
        raise RuntimeError("tg down")

    engine = _briefing_engine(settings, boom)
    sched, records = _briefing_sched(settings, engine)

    async def main():
        return await sched._run_briefing_once()

    result = asyncio.run(main())
    assert result["failed"] is True
    assert result["sent"] is False
    assert records[-1][1]["ok"] is False  # 失败不报成功
    assert sched._failures["daily_briefing"] == 1
    assert "daily_briefing_sent_date" not in settings.values


def test_manual_briefing_force_resends_via_scheduler():
    settings = _Settings()
    notes = []
    engine = _briefing_engine(settings, notes.append)
    sched, _records = _briefing_sched(settings, engine)

    async def main():
        first = await sched.run_job_now("daily_briefing")
        # 手动触发 force=True：当日已发仍可重发
        second = await sched.run_job_now("daily_briefing")
        # 定时/补跑路径当日已发跳过
        third = await sched._run_briefing_once()
        return first, second, third

    first, second, third = asyncio.run(main())
    assert first["sent"] is True
    assert second["sent"] is True
    assert third["skipped"] == "already_sent"
    assert len(notes) == 2
