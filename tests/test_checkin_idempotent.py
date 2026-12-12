"""签到当日幂等回归测试（2026-12-11 影巢「已经签到」误判失败 26 次）。

覆盖：
- RE0 checkin 对「你已经签到过了，明天再来吧」判成功（异常路径与 dict 路径）；
- 引擎：已签到响应判成功、当日成功后（含手动 force）不再发请求；
- 引擎：真失败当日上限 3 次、间隔 ≥30 分钟；
- TG 简报文案：已签到站点显示「今日已签到」而非 ❌；
- 日界：签到「当日」按本地日期，昨日成功不挡今日（2026-12-12
  06:30 本地运行曾被昨日 UTC 成功误挡导致漏签）。
"""
from __future__ import annotations

import asyncio
import os
import tempfile
from datetime import datetime, timedelta, timezone


class _Settings:
    def __init__(self, extra=None):
        self.values = {"re0_username": "u", "re0_password": "p"}
        if extra:
            self.values.update(extra)

    def get(self, key, default=""):
        return self.values.get(key, default)

    def get_secret(self, key, default=""):
        return self.get(key, default)


def _make_db(tmp):
    from app.db import Database

    db = Database(os.path.join(tmp, "checkin.db"))
    db.init()
    return db


def _backdate(db, site, minutes=31):
    ts = (datetime.now(timezone.utc) - timedelta(minutes=minutes)).isoformat()
    db.execute("UPDATE tesee_checkin_log SET ts=? WHERE site=?", (ts, site))


# ---------------------------------------------------------------------------
# RE0 客户端
# ---------------------------------------------------------------------------

def _bare_re0(request_impl):
    from app.tesee.clients.re0 import Re0Client

    client = object.__new__(Re0Client)
    client._configured = lambda: True
    client._has_auth_cookie = lambda: True

    async def _profile(fresh=False):
        return {"points": 4032}

    client.profile = _profile
    client._request = request_impl
    return client


def test_re0_checkin_already_message_error_path():
    from app.tesee.errors import ClientError

    async def _request(method, path, json_body=None):
        raise ClientError("你已经签到过了，明天再来吧", kind="server", provider="re0")

    result = asyncio.run(_bare_re0(_request).checkin())
    assert result["ok"] is True
    assert result["already"] is True
    assert result["points"] == 0
    assert result["message"] == "今日已签到"
    assert result["total"] == 4032


def test_re0_checkin_already_message_dict_path():
    async def _request(method, path, json_body=None):
        return {"message": "你已经签到过了，明天再来吧", "points": 0}

    result = asyncio.run(_bare_re0(_request).checkin())
    assert result["ok"] is True
    assert result["already"] is True
    assert result["message"] == "今日已签到"


def test_re0_checkin_real_success_unaffected():
    async def _request(method, path, json_body=None):
        return {"message": "签到成功", "awarded": 8}

    result = asyncio.run(_bare_re0(_request).checkin())
    assert result["ok"] is True
    assert result["already"] is False
    assert result["points"] == 8
    assert result["message"] == "签到成功"


# ---------------------------------------------------------------------------
# 签到引擎
# ---------------------------------------------------------------------------

def test_engine_already_response_success_and_no_retry():
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine
    from app.tesee.errors import ClientError

    class FakeRe0:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            raise ClientError("你已经签到过了，明天再来吧", kind="server")

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            re0 = FakeRe0()
            engine = CheckinEngine(db, _Settings(), {"re0": re0}, notify=lambda t: None)
            summary = await engine.run_once()
            assert summary["re0"]["ok"] is True
            assert summary["re0"]["message"] == "今日已签到"
            assert "影巢：今日已签到" in summary["text"]
            assert "影巢：❌" not in summary["text"]
            assert re0.calls == 1
            rows = [r for r in models.list_checkins(db) if r.site == "re0"]
            assert len(rows) == 1 and rows[0].ok
            # 手动 force 触发同样受当日成功即停约束：不发请求、不新增记录
            outcome = await engine.checkin_site("re0", force=True)
            assert outcome["ok"] is True and outcome["skipped"] is True
            assert outcome["message"] == "今日已签到"
            assert re0.calls == 1
            assert len([r for r in models.list_checkins(db) if r.site == "re0"]) == 1

    asyncio.run(_run())


def test_engine_failure_cap_and_interval():
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine

    class FakeFail:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            raise RuntimeError("网络错误")

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            fake = FakeFail()
            engine = CheckinEngine(db, _Settings(), {"jying": fake}, notify=lambda t: None)
            first = await engine.checkin_site("jying")
            assert first["ok"] is False and fake.calls == 1
            # 间隔未到 30 分钟：跳过，不发请求
            second = await engine.checkin_site("jying", force=True)
            assert second["skipped"] is True and fake.calls == 1
            # 间隔已到：第 2、3 次尝试
            _backdate(db, "jying")
            third = await engine.checkin_site("jying")
            assert third["ok"] is False and fake.calls == 2
            _backdate(db, "jying")
            fourth = await engine.checkin_site("jying")
            assert fourth["ok"] is False and fake.calls == 3
            # 当日已达 3 次上限：即使间隔已到也不再尝试
            _backdate(db, "jying")
            fifth = await engine.checkin_site("jying", force=True)
            assert fifth["skipped"] is True and fake.calls == 3
            assert "明日再试" in fifth["message"]
            rows = [r for r in models.list_checkins(db) if r.site == "jying"]
            assert len(rows) == 3 and all(not r.ok for r in rows)

    asyncio.run(_run())


def test_engine_legacy_already_failure_self_heals():
    """旧版误记的「已经签到」失败记录：补记成功收口，不发请求、不受上限拦截。"""
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine

    class FakeRe0:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            return {"ok": True, "points": 8, "total": 4040, "message": "签到成功"}

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            # 模拟旧版当日 26 条误判失败（取 4 条即可越过上限）
            for _ in range(4):
                models.add_checkin(db, site="re0", ok=False, points=0,
                                   message="你已经签到过了，明天再来吧", total=0)
            re0 = FakeRe0()
            engine = CheckinEngine(db, _Settings(), {"re0": re0}, notify=lambda t: None)
            outcome = await engine.checkin_site("re0", force=True)
            assert outcome["ok"] is True and outcome["message"] == "今日已签到"
            assert re0.calls == 0
            rows = [r for r in models.list_checkins(db) if r.site == "re0"]
            assert len(rows) == 5 and rows[0].ok  # 只新增 1 条成功记录（list 倒序）
            again = await engine.checkin_site("re0", force=True)
            assert again["skipped"] is True and re0.calls == 0
            assert len([r for r in models.list_checkins(db) if r.site == "re0"]) == 5

    asyncio.run(_run())


def test_engine_success_stops_manual_force():
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine

    class FakeOk:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            return {"ok": True, "points": 5, "total": 100, "message": "签到成功"}

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            fake = FakeOk()
            engine = CheckinEngine(db, _Settings(), {"jying": fake}, notify=lambda t: None)
            first = await engine.checkin_site("jying")
            assert first["ok"] is True and fake.calls == 1
            again = await engine.checkin_site("jying", force=True)
            assert again["ok"] is True and again["skipped"] is True
            assert again["message"] == "今日已签到"
            assert fake.calls == 1
            assert len([r for r in models.list_checkins(db) if r.site == "jying"]) == 1

    asyncio.run(_run())


# ---------------------------------------------------------------------------
# 日界：本地日期（2026-12-12 漏签回归）
# ---------------------------------------------------------------------------

def test_checkin_today_uses_local_date():
    """本地 06:30（UTC 前一日 22:30）时，签到当日应为本地日期。"""
    import time

    from app.db import local_today_str
    from app.tesee.engine.checkin import _today

    instant_utc = datetime(2026, 12, 11, 22, 30, tzinfo=timezone.utc)
    old_tz = os.environ.get("TZ")
    os.environ["TZ"] = "Asia/Shanghai"
    time.tzset()
    try:
        assert local_today_str(instant_utc) == "2026-12-12"
        assert _today(instant_utc) == "2026-12-12"
    finally:
        if old_tz is None:
            os.environ.pop("TZ", None)
        else:
            os.environ["TZ"] = old_tz
        time.tzset()


def test_engine_yesterday_success_does_not_block_today():
    """昨日（本地）成功记录不挡今日签到；今日成功才停。"""
    from app.db import local_today_str
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine

    class FakeOk:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            return {"ok": True, "points": 5, "total": 105, "message": "签到成功"}

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            today = local_today_str()
            yesterday = (datetime.fromisoformat(today) - timedelta(days=1)).date().isoformat()
            models.add_checkin(db, site="jying", day=yesterday, ok=True,
                               points=5, message="签到成功", total=100)
            fake = FakeOk()
            engine = CheckinEngine(db, _Settings(), {"jying": fake}, notify=lambda t: None)
            outcome = await engine.checkin_site("jying")
            assert outcome["ok"] is True and outcome["skipped"] is False
            assert fake.calls == 1
            rows = [r for r in models.list_checkins(db) if r.site == "jying"]
            assert sorted(r.day for r in rows) == [yesterday, today]
            # 今日已成功：再次触发不发请求
            again = await engine.checkin_site("jying", force=True)
            assert again["skipped"] is True and fake.calls == 1

    asyncio.run(_run())
