"""Tesee 追更 Web 层测试：TestClient + 全 mock 运行时（不联网）。

覆盖：登录守卫、订阅 CRUD（含 TMDB 搜索选片）、规则 CRUD、门控设置落库、
手动触发调用 run_job_now、账号绑定（扫码/短信/OAuth/聚影，凭据不回显）、
雷达频道增删、手动转存、仪表盘追更计数。
"""
from __future__ import annotations

import json
import re
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.tesee import models  # noqa: E402

PASSWORD = "testpass123"


# ---------------------------------------------------------------------------
# 假客户端 / 假运行时
# ---------------------------------------------------------------------------

def _status(ok=True, configured=True, message="正常", points=None):
    return SimpleNamespace(ok=ok, configured=configured, message=message,
                           needs_login=False, needs_manual=False, points=points)


class FakeTMDB:
    async def search(self, query, media_type=""):
        return [{
            "tmdb_id": "229192", "id": 229192, "title": "沧元图", "year": "2023",
            "media_type": "tv", "poster_path": "/poster.jpg",
            "overview": "少年孟川的故事", "vote_average": 8.5,
        }]


class FakeGuangya:
    def __init__(self):
        self.sms_logins = []

    async def status(self):
        return _status(message="光鸭已登录")

    async def start_qr_login(self):
        return SimpleNamespace(session_id="gy-qr-1", qr_content="https://example.invalid/gy-qr",
                               status="waiting", message="等待扫码", expires_at=0)

    async def poll_qr_login(self, session_id):
        return SimpleNamespace(session_id=session_id, qr_content="", status="authorized",
                               message="光鸭登录成功", expires_at=0)

    async def send_sms_code(self, phone):
        return {"session_id": "gy-sms-1", "message": "验证码已发送"}

    async def login_sms(self, session_id, code):
        self.sms_logins.append((session_id, code))
        return {"ok": True, "message": "光鸭短信登录成功"}


class FakeP123:
    def __init__(self):
        self.password_logins = []

    async def status(self):
        return _status(message="123 已登录")

    async def start_qr_login(self):
        return SimpleNamespace(session_id="p123-qr-1", qr_content="https://example.invalid/p123-qr",
                               status="waiting", message="等待扫码", expires_at=0)

    async def poll_qr_login(self, session_id):
        return SimpleNamespace(session_id=session_id, qr_content="", status="scanned",
                               message="已扫码，请在手机上确认", expires_at=0)

    async def send_sms_code(self, phone):
        return {"session_id": "p123-sms-1", "message": "验证码已发送"}

    async def login_sms(self, session_id, code):
        return "fake-token"

    async def login_password(self, username, password):
        self.password_logins.append((username, password))
        return "fake-token"


class FakeHDHaven:
    def __init__(self):
        self.oauth_starts = []
        self.oauth_completes = []

    async def status(self):
        return _status(message="已绑定 tester，积分 312", points=312)

    async def profile(self):
        return {"nickname": "tester", "id": "7", "points": 312}

    def start_oauth(self, redirect_uri):
        self.oauth_starts.append(redirect_uri)
        return "https://hdhaven.example/oauth/authorize?x=1"

    async def complete_oauth(self, code, state, redirect_uri):
        self.oauth_completes.append((code, state, redirect_uri))
        return {"nickname": "tester", "id": "7", "points": 312}


class FakeJying:
    def __init__(self):
        self.logins = 0

    async def status(self):
        return _status(message="聚影已登录")

    async def login(self):
        self.logins += 1
        return "fake-token"


class FakeTG:
    def __init__(self):
        self.sent = []

    async def send_message(self, text, chat_id=None, buttons=None):
        self.sent.append(text)
        return {"ok": True}


class FakeTransferEngine:
    def __init__(self):
        self.calls = []

    async def transfer_link(self, url, target_pan=None, target_dir=None,
                            source="manual", unlock_id=None):
        self.calls.append((url, target_pan, target_dir, source, unlock_id))
        return SimpleNamespace(ok=True, status="ok", detail="转存成功", error="")


class FakeRuntime:
    def __init__(self):
        self._loop = None
        self.clients = {
            "hdhaven": FakeHDHaven(),
            "jying": FakeJying(),
            "guangya": FakeGuangya(),
            "p115": SimpleNamespace(),
            "p123": FakeP123(),
            "radar": SimpleNamespace(),
            "tmdb": FakeTMDB(),
            "tg": FakeTG(),
        }
        self.transfer_engine = FakeTransferEngine()
        self.subs_engine = SimpleNamespace()
        self.checkin_engine = SimpleNamespace()
        self.scheduler = SimpleNamespace()
        self.job_calls: list[str] = []

    def run_job_now(self, name):
        self.job_calls.append(name)
        return {"errors": []}

    def run_coro(self, coro):  # pragma: no cover - 测试走直接 await 路径
        raise AssertionError("不应走 run_coro")

    def start(self):
        pass

    def stop(self):
        pass


# ---------------------------------------------------------------------------
# fixtures / helpers
# ---------------------------------------------------------------------------

@pytest.fixture()
def app(tmp_path):
    application = create_app(tmp_path / "data", start_watcher=False)
    # 关调度循环，测试只走手动触发与 mock
    application.state.settings.set("tesee_scheduler_enabled", "0")
    return application


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        yield c


@pytest.fixture()
def fake(app):
    runtime = FakeRuntime()
    app.state.tesee = runtime
    return runtime


def do_setup(client: TestClient):
    resp = client.post("/setup", data={"username": "admin", "password": PASSWORD,
                                       "confirm": PASSWORD}, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    return resp


def create_sub(client: TestClient, title="沧元图", **overrides) -> int:
    data = {"title": title, "media_type": "tv", "tmdb_id": "229192",
            "year": "2023", "pan_pref": "guangya"}
    data.update(overrides)
    resp = client.post("/tesee/subs", data=data, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    listing = client.get("/tesee/subs")
    m = re.search(r"/tesee/subs/(\d+)", listing.text)
    assert m, listing.text
    return int(m.group(1))


# ---------------------------------------------------------------------------
# 登录守卫
# ---------------------------------------------------------------------------

def test_tesee_pages_redirect_to_login_when_unauthenticated(app, client):
    do_setup(client)
    fresh = TestClient(app)
    for path in ("/tesee/subs", "/tesee/rules", "/tesee/settings", "/tesee/accounts",
                 "/oauth/hdhaven/start", "/oauth/hdhaven/callback"):
        resp = fresh.get(path, follow_redirects=False)
        assert resp.status_code == 303, path
        assert resp.headers["location"].startswith("/login"), path


def test_tesee_subs_reachable_after_login(client, fake):
    do_setup(client)
    resp = client.get("/tesee/subs")
    assert resp.status_code == 200
    assert "追更订阅" in resp.text
    assert "Tesee" in resp.text


# ---------------------------------------------------------------------------
# 订阅 CRUD + TMDB 搜索
# ---------------------------------------------------------------------------

def test_sub_create_list_detail_update_toggle_delete(app, client, fake):
    do_setup(client)
    sub_id = create_sub(client)
    subs = models.list_subs(app.state.db)
    assert len(subs) == 1
    assert subs[0].title == "沧元图"
    assert subs[0].tmdb_id == "229192"
    assert subs[0].enabled is True

    detail = client.get(f"/tesee/subs/{sub_id}")
    assert detail.status_code == 200
    assert "已处理资源台账" in detail.text

    resp = client.post(f"/tesee/subs/{sub_id}", data={
        "rule_id": "", "pan_pref": "p115", "target_res": "2160p",
        "state": "following", "flags_present": "1", "wait_upgrade": "1",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    updated = models.get_sub(app.state.db, sub_id)
    assert updated.pan_pref == "p115"
    assert updated.target_res == "2160p"
    assert updated.wait_upgrade is True
    assert updated.enabled is False  # flags_present 且未勾 enabled

    client.post(f"/tesee/subs/{sub_id}/toggle", follow_redirects=False)
    assert models.get_sub(app.state.db, sub_id).enabled is True

    client.post(f"/tesee/subs/{sub_id}/delete", follow_redirects=False)
    assert models.list_subs(app.state.db) == []
    assert "沧元图" not in client.get("/tesee/subs").text


def test_sub_create_requires_title(client, fake):
    do_setup(client)
    resp = client.post("/tesee/subs", data={"title": ""}, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]


def test_tmdb_search_and_subscribe_from_result(app, client, fake):
    do_setup(client)
    app.state.settings.set_secret("tmdb_api_key", "fake-key")
    page = client.get("/tesee/subs/new", params={"q": "沧元图", "media_type": "tv"})
    assert page.status_code == 200
    assert "沧元图" in page.text
    assert "229192" in page.text

    api = client.post("/tesee/api/tmdb/search", data={"q": "沧元图", "media_type": "tv"})
    assert api.status_code == 200
    assert api.json()["ok"] is True
    assert api.json()["results"][0]["tmdb_id"] == 229192

    sub_id = create_sub(client)
    assert models.get_sub(app.state.db, sub_id).poster_path == ""  # 手动字段未传海报
    # 重复订阅同一 TMDB 条目应被拦下
    resp = client.post("/tesee/subs", data={"title": "沧元图", "media_type": "tv",
                                            "tmdb_id": "229192"}, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    assert len(models.list_subs(app.state.db)) == 1


# ---------------------------------------------------------------------------
# 规则 CRUD
# ---------------------------------------------------------------------------

def test_rule_crud(app, client, fake):
    do_setup(client)
    seeded_ids = {r.id for r in models.list_rules(app.state.db)}  # 库内预置默认规则
    resp = client.post("/tesee/rules", data={
        "name": "测试剧集规则", "media_type": "tv", "sort": "1",
        "include_words": "国语,中字", "resolution": "1080p",
        "max_points": "10", "min_eps": "1",
        "pans": ["guangya", "p115"],
        "enabled": "1", "auto_unlock": "1", "auto_transfer": "1",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    created = [r for r in models.list_rules(app.state.db) if r.id not in seeded_ids]
    assert len(created) == 1
    rule = created[0]
    assert rule.name == "测试剧集规则"
    assert rule.pans == "guangya,p115"
    assert rule.max_points == 10
    assert rule.enabled is True

    page = client.get("/tesee/rules")
    assert "测试剧集规则" in page.text

    resp = client.post("/tesee/rules", data={
        "id": str(rule.id), "name": "测试剧集规则改", "media_type": "tv",
        "pans": ["p123"], "enabled": "1",
    }, follow_redirects=False)
    assert resp.status_code == 303
    updated = models.get_rule(app.state.db, rule.id)
    assert updated.name == "测试剧集规则改"
    assert updated.pans == "p123"
    assert updated.auto_unlock is False  # 未勾选即关

    client.post(f"/tesee/rules/{rule.id}/delete", follow_redirects=False)
    assert models.get_rule(app.state.db, rule.id) is None


# ---------------------------------------------------------------------------
# 追更设置：门控落库 / 间隔换算 / 只读项
# ---------------------------------------------------------------------------

def test_gate_settings_persist_auto_unlock_zero(app, client, fake):
    do_setup(client)
    settings = app.state.settings
    resp = client.post("/tesee/settings", data={
        "unlock_daily_max": "0", "unlock_max_per_run": "3",
        "unlock_max_points_per_item": "5", "unlock_min_balance_reserve": "20",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "checkin_enabled": "1",
        "guangya_target_dir": "来自：分享", "tg_notify_enabled": "1",
        # auto_unlock 不传 = 未勾选
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    assert settings.get("auto_unlock") == "0"
    assert settings.get("unlock_daily_max") == "0"
    assert settings.get("unlock_max_per_run") == "3"
    assert settings.get("unlock_max_points_per_item") == "5"
    assert settings.get("unlock_min_balance_reserve") == "20"
    assert settings.get("subs_poll_interval_sec") == "1800"
    assert settings.get("radar_poll_interval_sec") == "1200"
    assert settings.get("checkin_hour") == "6"
    assert settings.get("checkin_minute") == "13"

    page = client.get("/tesee/settings")
    assert page.status_code == 200
    assert "暂停" in page.text  # 门控暂停提示
    # 设置整合后：旧追更设置页跳转 /tesee/subs/settings（追更设置真页面）；
    # TG token / TMDB key 仍在设置中心页可编辑
    assert "追更设置" in page.text
    settings_page = client.get("/settings")
    assert 'name="tg_bot_token"' in settings_page.text
    assert 'name="tmdb_api_key"' in settings_page.text
    assert "设置" in settings_page.text
    assert "设置中心" not in settings_page.text

    resp = client.post("/tesee/settings", data={
        "auto_unlock": "1", "unlock_daily_max": "20", "unlock_max_per_run": "3",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert settings.get("auto_unlock") == "1"
    assert settings.get("unlock_daily_max") == "20"


# ---------------------------------------------------------------------------
# 手动触发
# ---------------------------------------------------------------------------

def test_manual_jobs_call_run_job_now(client, fake):
    do_setup(client)
    for name, job in (("subs", "tesee_subs"), ("radar", "radar"), ("checkin", "checkin")):
        resp = client.post(f"/tesee/jobs/{name}/run", follow_redirects=False)
        assert resp.status_code == 303, name
        assert fake.job_calls[-1] == job
    sub_id = create_sub(client)
    client.post(f"/tesee/subs/{sub_id}/run", follow_redirects=False)
    assert fake.job_calls[-1] == "tesee_subs"
    client.post("/tesee/checkins/run", follow_redirects=False)
    assert fake.job_calls[-1] == "checkin"
    client.post("/tesee/radar/run", follow_redirects=False)
    assert fake.job_calls[-1] == "radar"


# ---------------------------------------------------------------------------
# 账号绑定
# ---------------------------------------------------------------------------

def test_accounts_page_reachable_and_links_p115(client, fake):
    do_setup(client)
    resp = client.get("/tesee/accounts")
    assert resp.status_code == 200
    for text in ("光鸭", "115", "123", "HDHaven", "聚影"):
        assert text in resp.text
    assert 'href="/p115"' in resp.text


def test_accounts_secrets_not_echoed(app, client, fake):
    do_setup(client)
    secret = "SECRET-APP-KEY-12345"
    resp = client.post("/tesee/accounts/hdhaven/save", data={
        "hdhaven_app_id": "app-1", "hdhaven_app_key": secret,
        "hdhaven_api_base": "https://hdhaven.com/api/openapi/v1",
        "hdhaven_daily_max": "200",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get_secret("hdhaven_app_key") == secret
    page = client.get("/tesee/accounts")
    assert secret not in page.text
    assert "已设置" in page.text

    jsecret = "JYING-PASS-67890"
    client.post("/tesee/accounts/jying/save", data={
        "jying_username": "user1", "jying_password": jsecret,
    }, follow_redirects=False)
    assert app.state.settings.get_secret("jying_password") == jsecret
    assert jsecret not in client.get("/tesee/accounts").text


def test_guangya_qr_and_sms_login(client, fake):
    do_setup(client)
    start = client.post("/tesee/accounts/guangya/qr/start")
    assert start.status_code == 200
    data = start.json()
    assert data["ok"] is True
    assert data["session_id"] == "gy-qr-1"
    assert "<svg" in data["qr_svg"]

    poll = client.get("/tesee/accounts/guangya/qr/poll", params={"session_id": "gy-qr-1"})
    assert poll.json()["status"] == "done"

    send = client.post("/tesee/accounts/guangya/sms/send", data={"phone": "13800000000"})
    assert send.json()["session_id"] == "gy-sms-1"
    login = client.post("/tesee/accounts/guangya/sms/login",
                        data={"session_id": "gy-sms-1", "code": "123456"})
    assert login.json()["ok"] is True
    assert fake.clients["guangya"].sms_logins == [("gy-sms-1", "123456")]


def test_p123_password_login_and_qr(app, client, fake):
    do_setup(client)
    resp = client.post("/tesee/accounts/p123/password-login",
                       data={"username": "user@example.com", "password": "p123pass"})
    assert resp.status_code == 200
    assert resp.json()["ok"] is True
    assert fake.clients["p123"].password_logins == [("user@example.com", "p123pass")]
    assert app.state.settings.get("p123_username") == "user@example.com"
    assert "p123pass" not in client.get("/tesee/accounts").text

    start = client.post("/tesee/accounts/p123/qr/start")
    assert start.json()["ok"] is True
    poll = client.get("/tesee/accounts/p123/qr/poll", params={"session_id": "p123-qr-1"})
    assert poll.json()["status"] == "scanned"


def test_hdhaven_oauth_start_and_callback(client, fake):
    do_setup(client)
    start = client.get("/oauth/hdhaven/start", follow_redirects=False)
    assert start.status_code == 303
    assert start.headers["location"] == "https://hdhaven.example/oauth/authorize?x=1"
    assert fake.clients["hdhaven"].oauth_starts == ["http://testserver/oauth/hdhaven/callback"]

    cb = client.get("/oauth/hdhaven/callback", params={"code": "abc", "state": "xyz"},
                    follow_redirects=False)
    assert cb.status_code == 303
    assert cb.headers["location"].startswith("/tesee/accounts")
    assert fake.clients["hdhaven"].oauth_completes == [
        ("abc", "xyz", "http://testserver/oauth/hdhaven/callback")]

    denied = client.get("/oauth/hdhaven/callback", params={"error": "access_denied"},
                        follow_redirects=False)
    assert denied.status_code == 303
    assert "err=" in denied.headers["location"]


def test_jying_login(client, fake):
    do_setup(client)
    client.post("/tesee/accounts/jying/save",
                data={"jying_username": "u", "jying_password": "p"}, follow_redirects=False)
    resp = client.post("/tesee/accounts/jying/login", follow_redirects=False)
    assert resp.status_code == 303
    assert fake.clients["jying"].logins == 1


def test_account_status_test_endpoint(client, fake):
    do_setup(client)
    resp = client.post("/tesee/accounts/hdhaven/test")
    assert resp.status_code == 200
    assert resp.json()["ok"] is True
    resp = client.post("/tesee/accounts/p115/test")
    assert resp.status_code == 200
    assert resp.json()["status"]["label"] == "未登录"


# ---------------------------------------------------------------------------
# 雷达 / 转存 / 签到 / 解锁页
# ---------------------------------------------------------------------------

def test_radar_channel_crud(app, client, fake):
    do_setup(client)
    resp = client.post("/tesee/radar/channels",
                       data={"name": "https://t.me/s/testchan", "label": "测试频道"},
                       follow_redirects=False)
    assert resp.status_code == 303
    page = client.get("/tesee/radar")
    assert "testchan" in page.text
    channels = json.loads(app.state.settings.get("radar_channels"))
    assert any(c["name"] == "testchan" and c["enabled"] == 1 for c in channels)

    client.post("/tesee/radar/channels/testchan/toggle", follow_redirects=False)
    channels = json.loads(app.state.settings.get("radar_channels"))
    assert any(c["name"] == "testchan" and c["enabled"] == 0 for c in channels)

    client.post("/tesee/radar/channels/testchan/delete", follow_redirects=False)
    assert "testchan" not in client.get("/tesee/radar").text

    bad = client.post("/tesee/radar/channels", data={"name": "!!bad"},
                      follow_redirects=False)
    assert "err=" in bad.headers["location"]


def test_manual_transfer_and_retry(app, client, fake):
    do_setup(client)
    resp = client.post("/tesee/transfers/manual", data={
        "url": "https://example.invalid/share/abc", "pan": "guangya", "target_dir": "",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert "msg=" in resp.headers["location"]
    assert fake.transfer_engine.calls[0][0] == "https://example.invalid/share/abc"
    assert fake.transfer_engine.calls[0][1] == "guangya"

    tid = models.add_transfer(app.state.db, pan="p123",
                              share_url="https://example.invalid/share/xyz",
                              target_dir="MyHaven", status="failed", error="boom")
    page = client.get("/tesee/transfers")
    assert "失败" in page.text
    client.post(f"/tesee/transfers/{tid}/retry", follow_redirects=False)
    assert fake.transfer_engine.calls[-1][0] == "https://example.invalid/share/xyz"
    assert fake.transfer_engine.calls[-1][3] == "retry"


def test_unlocks_and_checkins_pages(app, client, fake):
    do_setup(client)
    sub_id = create_sub(client)
    models.add_unlock_log(app.state.db, source="hdhaven", sub_id=sub_id, title="沧元图",
                          pan_type="guangya", points_before=317, points_after=312,
                          episode_range="E107", status="ok")
    page = client.get("/tesee/unlocks")
    assert page.status_code == 200
    assert "317" in page.text and "312" in page.text

    models.add_checkin(app.state.db, site="hdhaven", ok=True, points=5,
                       message="签到成功", total=312)
    models.add_checkin(app.state.db, site="p115", ok=True, points=1,
                       message="签到成功，连续 3 天", total=42)
    page = client.get("/tesee/checkins")
    assert page.status_code == 200
    assert "HDHaven" in page.text
    assert "成功" in page.text
    # 115 今日状态卡：已签到 + 枫叶 + 余额 + 立即签到按钮
    assert "今日已签到" in page.text
    assert "+1 枫叶" in page.text
    assert "余额 42 枫叶" in page.text
    assert 'action="/tesee/checkins/p115"' in page.text

    async def _fake_p115_checkin(site, force=False):
        assert site == "p115" and force is True
        return {"site": "p115", "ok": True, "skipped": False,
                "message": "签到成功，连续 4 天", "points": 2, "total": 44}

    fake.checkin_engine.checkin_site = _fake_p115_checkin
    resp = client.post("/tesee/checkins/p115", follow_redirects=False)
    assert resp.status_code in (302, 303)
    assert "checkins" in resp.headers["location"]


# ---------------------------------------------------------------------------
# 仪表盘追更计数
# ---------------------------------------------------------------------------

def test_dashboard_shows_tesee_counts(app, client, fake):
    do_setup(client)
    app.state.settings.set_secret("hdhaven_access_token", "fake-token")
    sub_id = create_sub(client)
    models.add_unlock_log(app.state.db, source="hdhaven", sub_id=sub_id,
                          title="沧元图", status="ok")
    models.add_transfer(app.state.db, pan="guangya", share_url="https://example.invalid/a",
                        status="pending")
    resp = client.get("/")
    assert resp.status_code == 200
    assert "追更订阅" in resp.text
    assert "今日解锁" in resp.text
    assert "HDHaven 积分余额" in resp.text
    assert "312" in resp.text  # 假 HDHaven profile 积分
    assert "待转存" in resp.text
    assert "Tesee" in resp.text
    assert "MyMedia" not in resp.text


def test_dashboard_points_dash_when_unavailable(client, fake):
    do_setup(client)
    # 未绑定 HDHaven：积分显示 —
    fake.clients["hdhaven"] = SimpleNamespace(
        status=lambda: _status(ok=False, configured=False, message="未绑定"))
    resp = client.get("/")
    assert resp.status_code == 200
    assert "HDHaven 积分余额" in resp.text


def test_logs_clear_one_click(app, client):
    do_setup(client)
    db = app.state.db
    for i in range(3):
        models.add_log(db, "INFO", "test", f"日志 {i}")
    page = client.get("/logs")
    assert page.status_code == 200
    assert "一键清理" in page.text
    assert "一键清理应用日志（3 条）" in page.text
    assert "全局日志" in page.text
    resp = client.post("/logs/clear", follow_redirects=False)
    assert resp.status_code == 303
    assert models.count_logs(db) == 0
    page = client.get("/logs?category=app")
    assert "暂无日志" in page.text
    assert "一键清理" not in page.text


def test_logs_clear_requires_login(app, client):
    do_setup(client)
    db = app.state.db
    models.add_log(db, "INFO", "test", "不应被未登录清理")
    fresh = TestClient(app)
    resp = fresh.post("/logs/clear", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/login")
    assert models.count_logs(db) == 1
