"""签到简报每天只发一次（2026-12-12 容器多次重建，启动补跑重复发
「今日已签到」简报 6 次）。

覆盖：
- 定时/补跑（force=False）当日第二次运行不再发简报，标记持久化
  在 settings 键 checkin_brief_sent_date；
- 发送失败不标记，下次运行可重试发送；
- 手动触发（force=True）照常发送。
"""
from __future__ import annotations

import asyncio
import os
import tempfile


class _Settings:
    def __init__(self, extra=None):
        self.values = {"re0_username": "u", "re0_password": "p"}
        if extra:
            self.values.update(extra)

    def get(self, key, default=""):
        return self.values.get(key, default)

    def get_secret(self, key, default=""):
        return self.get(key, default)

    def set(self, key, value):
        self.values[key] = value


class _OkClient:
    async def checkin(self):
        return {"ok": True, "points": 5, "total": 100, "message": "签到成功"}


def _engine(settings, notify):
    from app.db import Database
    from app.tesee.engine.checkin import CheckinEngine

    tmp = tempfile.mkdtemp()
    db = Database(os.path.join(tmp, "checkin.db"))
    db.init()
    clients = {site: _OkClient() for site in ("jying", "hdhaven", "re0", "p115")}
    return CheckinEngine(db, settings, clients, notify=notify)


def test_brief_sent_once_per_day_on_scheduled_runs():
    settings = _Settings()
    notes = []
    engine = _engine(settings, notes.append)

    async def main():
        first = await engine.run_once(force=False)
        second = await engine.run_once(force=False)  # 模拟重启补跑
        third = await engine.run_once(force=False)
        return first, second, third

    first, second, third = asyncio.run(main())
    assert first["brief_sent"] is True
    assert second["brief_sent"] is False
    assert third["brief_sent"] is False
    assert len(notes) == 1
    from app.db import local_today_str

    assert settings.values["checkin_brief_sent_date"] == local_today_str()


def test_brief_send_failure_not_marked_and_retries():
    settings = _Settings()
    calls = []

    def flaky(text):
        calls.append(text)
        if len(calls) == 1:
            raise RuntimeError("tg down")

    engine = _engine(settings, flaky)

    async def main():
        first = await engine.run_once(force=False)
        assert "checkin_brief_sent_date" not in settings.values
        second = await engine.run_once(force=False)
        return first, second

    first, second = asyncio.run(main())
    assert first["brief_sent"] is False
    assert second["brief_sent"] is True
    assert len(calls) == 2


def test_manual_force_still_sends_brief():
    settings = _Settings()
    notes = []
    engine = _engine(settings, notes.append)

    async def main():
        await engine.run_once(force=False)
        return await engine.run_once(force=True)

    outcome = asyncio.run(main())
    assert outcome["brief_sent"] is True
    assert len(notes) == 2
