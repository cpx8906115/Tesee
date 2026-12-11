"""Tesee 融入 MyMedia 的合并专项测试。

覆盖融入后才成立的合并语义（Tesee 原测试不覆盖的部分）：

- 解锁门控：auto_unlock=0 / unlock_daily_max=0 / unlock_max_per_run=0
  任一成立即零解锁（与 Tesee 原门控语义一致，且融入后生产默认值为暂停态）；
  门控打开时解锁发生且 tesee_unlock_log 记录 points_before/points_after。
- 115 同会话：Tesee 异步适配层与 MyMedia 秒传同步客户端共用同一份
  settings p115_cookie（QR 登录落库、两条路径请求 Cookie 头一致、
  同步客户端以该 cookie 可 check_login 且转存幂等互通）。
- TG 设置合并：runtime 的 TelegramClient 与 MyMedia notify（tg_send）
  共用同一份 tg_bot_token / tg_chat_id 设置。
- 调度默认值：subs 1800s、radar 1200s、每日签到 06:13。

全部 mock，不联网、不用真实凭据。
"""

from __future__ import annotations

import asyncio
import json
from urllib.parse import urlsplit

import httpx
import pytest

from app.clients.p115 import P115Client as SyncP115Client
from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.notify import tg_send
from app.rapid import make_client as make_rapid_client
from app.tesee import models
from app.tesee.clients.common import ResourceCandidate, TransferResult, UnlockResult
from app.tesee.clients.p115 import P115Client as AdapterP115Client
from app.tesee.clients.tg import TelegramClient
from app.tesee.engine.subs import SubsEngine
from app.tesee.engine.transfer import TransferEngine
from app.tesee.errors import ClientError
from app.tesee.runtime import TeseeRuntime
from app.tesee.scheduler import Scheduler


def run(coro):
    return asyncio.run(coro)


@pytest.fixture()
def env(tmp_path):
    db = Database(tmp_path / "merge.db")
    db.init()
    settings = SettingsStore(db, CredentialCipher(tmp_path / "data"))
    settings.set("search_interval_sec", "0")  # 测试不等待搜索间隔
    return db, settings


# ----------------------------------------------------------------------
# 解锁门控语义
# ----------------------------------------------------------------------
class FakeHDHaven:
    """命中一条需解锁候选的假 HDHaven 客户端（积分 100，解锁扣 5）。"""

    def __init__(self):
        self.unlocks = 0
        self.points = 100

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
        before = self.points
        self.points -= 5
        return UnlockResult(
            link="https://www.guangyapan.com/s/xyz?code=ab12",
            pan_type="guangya", points_before=before, points_after=self.points,
        )


class FakeGuangya:
    def __init__(self):
        self.calls = 0

    async def transfer_share(self, link, target_dir=""):
        self.calls += 1
        return TransferResult(ok=True, status="ok", detail="转存成功", target_dir=target_dir)


def _gating_run(db, settings, **gates):
    """建一条订阅并跑一轮 SubsEngine（假 HDHaven 命中候选）。"""
    for key, value in gates.items():
        settings.set(key, value)
    rule_id = models.create_rule(
        db, name="剧集规则", media_type="tv", pans="guangya",
        auto_unlock=True, auto_transfer=True, target_res="1080p",
    )
    models.create_sub(
        db, title="醉梦", media_type="tv", tmdb_id="279923",
        rule_id=rule_id, pan_pref="guangya",
    )
    hdhaven, guangya = FakeHDHaven(), FakeGuangya()
    notes: list[str] = []
    transfer = TransferEngine(db, settings, clients={"guangya": guangya}, notify=notes.append)
    engine = SubsEngine(
        db, settings,
        clients={"hdhaven": hdhaven, "guangya": guangya},
        transfer_engine=transfer, notify=notes.append,
    )
    summary = run(engine.run_once())
    return summary, hdhaven, guangya, notes


def _assert_no_unlock(db, summary, hdhaven, guangya):
    assert summary["candidates"] == 1  # 候选确实命中，只是被门控拦下
    assert summary["unlocked"] == 0
    assert summary["transferred"] == 0
    assert hdhaven.unlocks == 0
    assert guangya.calls == 0
    logs = models.list_unlock_logs(db)
    assert [log for log in logs if log.status == "ok"] == []


def test_gate_auto_unlock_off(env):
    db, settings = env
    summary, hdhaven, guangya, _ = _gating_run(
        db, settings, auto_unlock="0", unlock_daily_max="50", unlock_max_per_run="3")
    _assert_no_unlock(db, summary, hdhaven, guangya)


def test_gate_daily_max_zero(env):
    db, settings = env
    summary, hdhaven, guangya, _ = _gating_run(
        db, settings, auto_unlock="1", unlock_daily_max="0", unlock_max_per_run="3")
    _assert_no_unlock(db, summary, hdhaven, guangya)


def test_gate_per_run_max_zero(env):
    db, settings = env
    summary, hdhaven, guangya, _ = _gating_run(
        db, settings, auto_unlock="1", unlock_daily_max="50", unlock_max_per_run="0")
    _assert_no_unlock(db, summary, hdhaven, guangya)


def test_gate_merged_defaults_are_paused(env):
    # 融入后的生产默认值：自动解锁关闭、每日上限 0（暂停态）
    db, settings = env
    assert settings.get("auto_unlock") == "0"
    assert settings.get_int("unlock_daily_max") == 0
    assert settings.get_int("unlock_max_per_run") == 3
    summary, hdhaven, guangya, _ = _gating_run(db, settings)
    _assert_no_unlock(db, summary, hdhaven, guangya)


def test_gate_open_unlocks_and_records_points(env):
    db, settings = env
    summary, hdhaven, guangya, _ = _gating_run(
        db, settings, auto_unlock="1", unlock_daily_max="50", unlock_max_per_run="3")
    assert summary["unlocked"] == 1
    assert summary["transferred"] == 1
    assert hdhaven.unlocks == 1 and guangya.calls == 1
    logs = models.list_unlock_logs(db)
    assert len(logs) == 1
    assert logs[0].status == "ok"
    assert logs[0].points_before == 100
    assert logs[0].points_after == 95
    assert logs[0].source == "hdhaven" and logs[0].slug == "abc123"


# ----------------------------------------------------------------------
# 115 同会话：适配层与秒传同步客户端共用 p115_cookie
# ----------------------------------------------------------------------
def _p115_transport(state: dict):
    """同步客户端 transport 替身，记录每条请求的 Cookie 头。"""

    def transport(method, url, headers, data=None, params=None, timeout=30):
        parts = urlsplit(url)
        host, path = parts.hostname or "", parts.path
        params = dict(params or {})
        form = dict(data) if isinstance(data, dict) else {}
        state.setdefault("calls", []).append(
            {"method": method, "host": host, "path": path, "params": params,
             "form": form, "headers": dict(headers or {})}
        )

        def resp(payload, status=200):
            return status, {}, json.dumps(payload).encode("utf-8")

        if host == "qrcodeapi.115.com" and path.startswith("/api/1.0/web/1.0/token"):
            return resp({"state": 1, "data": {"qrcode": "qr-content", "uid": "uid1",
                                              "time": 123, "sign": "sig"}})
        if host == "qrcodeapi.115.com" and path.startswith("/get/status"):
            state["polls"] = state.get("polls", 0) + 1
            return resp({"state": 1, "data": {"status": 2 if state["polls"] >= 2 else 0}})
        if host == "passportapi.115.com" and "/login/qrcode/" in path:
            return resp({"state": True, "data": {
                "cookie": {"UID": "u1", "CID": "c1", "SEID": "s1", "KID": "k1"},
                "user_id": "42"}})
        if path == "/share/snap":
            return resp({"state": True, "data": {"shareinfo": {}, "count": 1, "list": [
                {"fid": "f1", "n": "movie.mkv", "s": 100, "fc": 1, "sha": "abc"}]}})
        if path == "/files":
            cid = params.get("cid", "0")
            if cid == "0":
                items = [{"cid": "100", "n": "MyHaven", "fc": 0}]
            elif state.get("received"):
                items = [{"fid": "n1", "n": "movie.mkv", "s": 100, "fc": 1, "sha1": "abc"}]
            else:
                items = []
            return resp({"state": True, "count": len(items), "data": items})
        if path == "/share/receive":
            state["received"] = True
            return resp({"state": True})
        if host == "passportapi.115.com" and "/check/sso" in path:
            return resp({"state": True})
        return resp({"state": False, "error": f"unexpected {host}{path}"}, status=404)

    return transport


def test_p115_adapter_and_sync_client_share_one_session(env):
    db, settings = env
    state: dict = {}
    transport = _p115_transport(state)
    adapter = AdapterP115Client(settings, transport=transport)

    async def scenario():
        session = await adapter.start_qr_login()
        assert (await adapter.poll_qr_login(session.session_id)).status == "waiting"
        done = await adapter.poll_qr_login(session.session_id)
        assert done.status == "confirmed"
        result = await adapter.transfer_share(
            "https://115.com/s/swnd82q3zx1?password=ua89")
        assert result.ok is True and result.landed_names == ["movie.mkv"]

    run(scenario())

    # QR 登录成功后 cookie 落 settings p115_cookie（加密落库）
    cookie = settings.get_secret("p115_cookie")
    assert cookie == "UID=u1; CID=c1; SEID=s1; KID=k1"
    raw = db.query_one("SELECT value FROM settings WHERE key='p115_cookie'")["value"]
    assert raw.startswith("enc:") and "UID=u1" not in raw

    # 适配层转存请求携带该 cookie
    adapter_cookies = {
        c["headers"].get("Cookie") for c in state["calls"]
        if c["path"] in ("/share/snap", "/share/receive", "/files")
    }
    assert adapter_cookies == {cookie}

    # 秒传侧以同一 settings cookie 构造客户端（rapid.make_client 同路径）
    assert make_rapid_client(settings).cookie == cookie
    sync = SyncP115Client(cookie, transport=transport,
                          min_interval=0, sleeper=lambda _s: None)
    info = sync.check_login()
    assert info["ok"] is True
    sso_calls = [c for c in state["calls"] if c["path"].endswith("/check/sso")]
    assert sso_calls and sso_calls[-1]["headers"].get("Cookie") == cookie

    # 同一会话下同步客户端转存幂等命中（适配层已转存的文件可见）
    again = sync.transfer_share("swnd82q3zx1", "ua89", "MyHaven")
    assert again["ok"] is True and again["status"] == "exists"
    sync_cookies = {
        c["headers"].get("Cookie") for c in state["calls"]
        if c["path"] in ("/share/snap", "/files")
    }
    assert sync_cookies == {cookie}


def test_p115_adapter_without_cookie_needs_login(env):
    _, settings = env
    adapter = AdapterP115Client(settings, transport=_p115_transport({}))

    async def scenario():
        status = await adapter.status()
        assert status.ok is False and status.configured is False
        assert status.needs_login is True
        with pytest.raises(ClientError) as excinfo:
            await adapter.transfer_share("https://115.com/s/swnd82q3zx1?password=ua89")
        assert excinfo.value.kind == "auth"

    run(scenario())


# ----------------------------------------------------------------------
# TG 设置合并：runtime tg client 与 MyMedia notify 共用一份设置
# ----------------------------------------------------------------------
def test_tg_settings_shared_between_runtime_and_notify(env):
    db, settings = env
    settings.set_secret("tg_bot_token", "123456:TEST-TOKEN")
    settings.set("tg_chat_id", "123456789")

    runtime = TeseeRuntime(db, settings)
    tg = runtime.clients["tg"]
    assert tg.token == "123456:TEST-TOKEN"
    assert tg.chat_id == "123456789"
    assert TelegramClient(settings).token == settings.get_secret("tg_bot_token")

    seen: list[tuple[str, dict]] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append((str(request.url), json.loads(request.content or b"{}")))
        return httpx.Response(200, json={"ok": True, "result": {"message_id": 1}})

    async def scenario():
        async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
            client = TelegramClient(settings, client=http)
            await client.send_message("tesee hello")
            # MyMedia watcher 的读取方式：get_secret(tg_bot_token) + get(tg_chat_id)
            ok = await tg_send(
                settings.get_secret("tg_bot_token"),
                settings.get("tg_chat_id"),
                "mymedia hello",
                client=http,
            )
            assert ok is True

    run(scenario())
    assert len(seen) == 2
    for url, payload in seen:
        assert "/bot123456:TEST-TOKEN/sendMessage" in url
        assert str(payload["chat_id"]) == "123456789"

    # 改设置后两边同时生效：同一 SettingsStore，无第二份拷贝
    settings.set_secret("tg_bot_token", "999:NEW-TOKEN")
    assert runtime.clients["tg"].token == "999:NEW-TOKEN"
    assert TelegramClient(settings).token == "999:NEW-TOKEN"


# ----------------------------------------------------------------------
# 调度默认值
# ----------------------------------------------------------------------
def test_scheduler_defaults_from_merged_settings(env):
    db, settings = env
    sched = Scheduler(db, settings, object(), object())
    assert sched._interval("tesee_subs") == 1800
    assert sched._interval("radar") == 1200
    assert sched._checkin_time() == (6, 13)
    nxt = sched._next_checkin()
    assert (nxt.hour, nxt.minute) == (6, 13)

    # 设置覆盖后按新值生效（融入后键名 subs_poll_interval_sec 等）
    settings.set("subs_poll_interval_sec", "900")
    settings.set("radar_poll_interval_sec", "600")
    settings.set("checkin_hour", "7")
    settings.set("checkin_minute", "5")
    assert sched._interval("tesee_subs") == 900
    assert sched._interval("radar") == 600
    assert sched._checkin_time() == (7, 5)


def test_scheduler_defaults_without_settings():
    sched = Scheduler(None, None, object(), object())
    assert sched._interval("tesee_subs") == 1800
    assert sched._interval("radar") == 1200
    assert sched._checkin_time() == (6, 13)
