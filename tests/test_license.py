"""授权客户端测试：验签、状态机、激活/复验/解绑、宽限边界、门控拦截。

全部 mock 授权服务器（httpx MockTransport），测试密钥对本地生成并注入
LicenseManager(public_keys=...)，不触碰生产占位公钥。
"""

from __future__ import annotations

import asyncio
import base64
import json
import threading
import time

import httpx
import pytest
from cryptography.hazmat.primitives import serialization
from cryptography.hazmat.primitives.asymmetric.ed25519 import Ed25519PrivateKey
from fastapi.testclient import TestClient

from app.license import (
    FEATURE_LABELS,
    FEATURES,
    LicenseManager,
    feature_for_path,
    parse_and_verify_token,
)

KID = "test-2026-01"
GOOD_KEY = "TSEE-AAAA-BBBB-CCCC-DDDD"
PASSWORD = "test-password-123"


def _b64url(data: bytes) -> str:
    return base64.urlsafe_b64encode(data).rstrip(b"=").decode("ascii")


class Signer:
    def __init__(self):
        self.private = Ed25519PrivateKey.generate()
        pub = self.private.public_key().public_bytes(
            serialization.Encoding.Raw, serialization.PublicFormat.Raw)
        self.public_keys = {KID: base64.b64encode(pub).decode("ascii")}

    def token(self, payload: dict) -> str:
        body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
        sig = self.private.sign(body)
        return f"{_b64url(body)}.{_b64url(sig)}"


class FakeServer:
    """按契约实现的 mock 授权服务器，可配置错误码与网络故障。"""

    def __init__(self, signer: Signer, clock):
        self.signer = signer
        self.clock = clock
        self.calls: list[str] = []
        self.activate_error: str | None = None
        self.verify_error: str | None = None
        self.network_down = False
        self.features = list(FEATURES)
        self.plan = "annual"
        self.expires_in = 365 * 86400  # None = 永久
        self.grace_days = 7

    def _issue(self, machine_id: str) -> dict:
        now = int(self.clock())
        expires_at = None if self.expires_in is None else now + self.expires_in
        grace_until = (now + self.grace_days * 86400) if expires_at is None \
            else expires_at + self.grace_days * 86400
        payload = {
            "license_id": "lic_test_1",
            "machine_id": machine_id,
            "plan": self.plan,
            "features": self.features,
            "issued_at": now,
            "expires_at": expires_at,
            "grace_until": grace_until,
            "kid": KID,
        }
        return {
            "token": self.signer.token(payload),
            "plan": self.plan,
            "expires_at": expires_at,
            "grace_until": grace_until,
            "features": self.features,
        }

    def handler(self, request: httpx.Request) -> httpx.Response:
        self.calls.append(request.url.path)
        if self.network_down:
            raise httpx.ConnectError("connection refused", request=request)
        body = json.loads(request.content.decode("utf-8") or "{}")
        if request.url.path == "/api/v1/activate":
            if self.activate_error:
                return httpx.Response(400, json={"error": self.activate_error})
            if body.get("key") != GOOD_KEY:
                return httpx.Response(400, json={"error": "invalid_key"})
            return httpx.Response(200, json=self._issue(body.get("machine_id", "")))
        if request.url.path == "/api/v1/verify":
            if self.verify_error:
                return httpx.Response(403, json={"error": self.verify_error})
            return httpx.Response(200, json=self._issue(body.get("machine_id", "")))
        if request.url.path == "/api/v1/deactivate":
            return httpx.Response(200, json={"ok": True})
        return httpx.Response(404, json={"error": "not_found"})

    def transport(self) -> httpx.MockTransport:
        return httpx.MockTransport(self.handler)


@pytest.fixture()
def clock():
    state = {"now": 1_800_000_000.0}
    return state


@pytest.fixture()
def signer():
    return Signer()


@pytest.fixture()
def server(signer, clock):
    return FakeServer(signer, lambda: clock["now"])


def make_manager(tmp_path, server, signer, clock, settings=None, mode="enforce"):
    return LicenseManager(
        settings if settings is not None else {},
        tmp_path / "data",
        server_url="https://license.test",
        transport=server.transport(),
        public_keys=signer.public_keys,
        clock=lambda: clock["now"],
        mode=mode,
    )


# ---------------------------------------------------------------------------
# 令牌验签
# ---------------------------------------------------------------------------

def test_token_verify_and_tamper_rejected(signer, clock, tmp_path, server):
    manager = make_manager(tmp_path, server, signer, clock)
    payload = {
        "license_id": "lic_1", "machine_id": manager.machine_id(),
        "plan": "annual", "features": ["archive"], "issued_at": 1,
        "expires_at": None, "grace_until": 2_000_000_000, "kid": KID,
    }
    token = signer.token(payload)
    assert parse_and_verify_token(token, signer.public_keys)["license_id"] == "lic_1"
    # 篡改 payload（改 plan 不重签）必须拒绝
    body, sig = token.split(".")
    tampered_payload = dict(payload, plan="perpetual")
    tampered = f"{_b64url(json.dumps(tampered_payload).encode())}.{sig}"
    with pytest.raises(ValueError):
        parse_and_verify_token(tampered, signer.public_keys)
    # 未知 kid 拒绝
    bad_kid = signer.token(dict(payload, kid="unknown"))
    with pytest.raises(ValueError):
        parse_and_verify_token(bad_kid, signer.public_keys)
    # 格式错误拒绝
    with pytest.raises(ValueError):
        parse_and_verify_token("not-a-token", signer.public_keys)


def test_machine_id_format_and_stability(tmp_path, server, signer, clock):
    m1 = make_manager(tmp_path, server, signer, clock)
    m2 = make_manager(tmp_path, server, signer, clock)
    assert m1.machine_id().startswith("sha256:")
    assert len(m1.machine_id()) == len("sha256:") + 64
    assert m1.machine_id() == m2.machine_id()  # 同数据卷稳定
    (tmp_path / "data" / "machine.id").write_text("different-uuid", encoding="utf-8")
    m3 = make_manager(tmp_path, server, signer, clock)
    assert m3.machine_id() != m1.machine_id()


# ---------------------------------------------------------------------------
# 激活 / 复验 / 解绑 / 终局令牌
# ---------------------------------------------------------------------------

def test_activate_success_and_state(tmp_path, server, signer, clock):
    manager = make_manager(tmp_path, server, signer, clock)
    assert manager.state() == "unlicensed"
    assert not manager.feature_allowed("archive")
    result = manager.activate(GOOD_KEY)
    assert result["ok"] and result["state"] == "active"
    assert manager.feature_allowed("subs")
    status = manager.status()
    assert status["plan"] == "annual"
    assert status["features"] == list(FEATURES)


@pytest.mark.parametrize("code,fragment", [
    ("invalid_key", "无效"),
    ("expired", "已过期"),
    ("revoked", "吊销"),
    ("activation_limit", "名额已满"),
    ("rate_limited", "过于频繁"),
])
def test_activate_error_messages(tmp_path, server, signer, clock, code, fragment):
    server.activate_error = code
    manager = make_manager(tmp_path, server, signer, clock)
    result = manager.activate(GOOD_KEY)
    assert not result["ok"]
    assert result["error_code"] == code
    assert fragment in result["message"]
    assert manager.state() == "unlicensed"


def test_activate_network_error(tmp_path, server, signer, clock):
    server.network_down = True
    manager = make_manager(tmp_path, server, signer, clock)
    result = manager.activate(GOOD_KEY)
    assert not result["ok"] and result["error_code"] == "network"
    assert "无法连接" in result["message"]


def test_verify_rolling_and_rejections(tmp_path, server, signer, clock):
    manager = make_manager(tmp_path, server, signer, clock)
    manager.activate(GOOD_KEY)
    first_token = manager._stored_token()
    clock["now"] += 3600
    result = manager.verify()
    assert result["ok"] and result["previous_state"] == "active"
    assert manager._stored_token() != first_token  # 滚动换新令牌

    server.verify_error = "revoked"
    result = manager.verify()
    assert not result["ok"] and manager.state() == "revoked"
    assert not manager.feature_allowed("archive")

    # 重新激活可清除吊销锁定
    server.verify_error = None
    assert manager.activate(GOOD_KEY)["ok"]
    assert manager.state() == "active"

    server.verify_error = "expired"
    manager.verify()
    assert manager.state() == "expired"


def test_grace_period_boundaries(tmp_path, server, signer, clock):
    server.expires_in = 3600  # 1 小时后到期，宽限 7 天
    manager = make_manager(tmp_path, server, signer, clock)
    manager.activate(GOOD_KEY)
    assert manager.state() == "active"

    # 到期后、宽限内 → grace，功能照常
    clock["now"] += 3601
    assert manager.state() == "grace"
    assert manager.feature_allowed("archive")
    assert manager.status()["grace_days_remaining"] == 6

    # 服务器连不上且在宽限内 → 仍 grace
    server.network_down = True
    result = manager.verify()
    assert not result["ok"] and result["error_code"] == "network"
    assert manager.state() == "grace"

    # 宽限边界：now == grace_until 仍 grace，超过即 expired
    grace_until = manager.status()["grace_until"]
    clock["now"] = float(grace_until)
    assert manager.state() == "grace"
    clock["now"] = float(grace_until) + 1
    assert manager.state() == "expired"
    assert not manager.feature_allowed("archive")


def test_network_error_before_expiry_enters_grace(tmp_path, server, signer, clock):
    manager = make_manager(tmp_path, server, signer, clock)
    manager.activate(GOOD_KEY)
    server.network_down = True
    manager.verify()
    assert manager.state() == "grace"
    server.network_down = False
    manager.verify()
    assert manager.state() == "active"


def test_deactivate(tmp_path, server, signer, clock):
    manager = make_manager(tmp_path, server, signer, clock)
    manager.activate(GOOD_KEY)
    server.network_down = True
    result = manager.deactivate()
    assert not result["ok"] and manager.state() == "active"  # 网络失败保留令牌
    server.network_down = False
    result = manager.deactivate()
    assert result["ok"] and manager.state() == "unlicensed"
    assert manager._stored_token() == ""


def test_end_of_life_token(tmp_path, server, signer, clock):
    manager = make_manager(tmp_path, server, signer, clock)
    eol = signer.token({"type": "end_of_life", "issued_at": 1, "kid": KID})
    result = manager.import_end_of_life(eol)
    assert result["ok"] and manager.state() == "end_of_life"
    assert manager.feature_allowed("mp")
    # 终局状态跳过复验（不打服务器）
    calls_before = len(server.calls)
    assert manager.verify()["ok"]
    assert len(server.calls) == calls_before
    # 普通令牌不能冒充终局令牌
    normal = signer.token({
        "license_id": "x", "machine_id": manager.machine_id(), "plan": "annual",
        "features": [], "issued_at": 1, "expires_at": None,
        "grace_until": 2_000_000_000, "kid": KID})
    manager2 = make_manager(tmp_path / "other", server, signer, clock)
    assert not manager2.import_end_of_life(normal)["ok"]
    assert manager2.state() == "unlicensed"


def test_features_subset_gating(tmp_path, server, signer, clock):
    server.features = ["archive"]
    manager = make_manager(tmp_path, server, signer, clock)
    manager.activate(GOOD_KEY)
    assert manager.state() == "active"
    assert manager.feature_allowed("archive")
    assert not manager.feature_allowed("subs")
    assert not manager.feature_allowed("proxy")
    assert not manager.feature_allowed("media")


def test_media_feature_registered():
    assert "media" in FEATURES
    assert FEATURE_LABELS["media"] == "媒体服务端"
    # 每个功能位都有展示文案（授权页/设置页按 FEATURE_LABELS 展示）
    assert set(FEATURE_LABELS) == set(FEATURES)


def test_media_old_token_then_reverify(tmp_path, server, signer, clock):
    """老令牌不含 media：feature_allowed 为 False；复验换新令牌后 True。"""
    server.features = ["archive", "subs", "proxy", "rapid", "mp"]
    manager = make_manager(tmp_path, server, signer, clock)
    manager.activate(GOOD_KEY)
    assert manager.state() == "active"
    assert manager.feature_allowed("media") is False
    assert "media" not in manager.status()["features"]
    # 服务器存量补位后复验签发的新令牌带 media
    server.features = list(FEATURES)
    assert manager.verify()["ok"]
    assert manager.feature_allowed("media") is True
    assert "media" in manager.status()["features"]


def test_token_stored_encrypted(tmp_path, server, signer, clock):
    from app.config import SettingsStore
    from app.crypto import CredentialCipher
    from app.db import Database

    data_dir = tmp_path / "data"
    data_dir.mkdir(parents=True, exist_ok=True)
    db = Database(data_dir / "mymedia.db")
    settings = SettingsStore(db, CredentialCipher(data_dir))
    manager = make_manager(tmp_path, server, signer, clock, settings=settings)
    manager.activate(GOOD_KEY)
    raw = settings._raw("license_token")
    assert raw and raw.startswith("enc:")
    assert settings.get_secret("license_token") == manager._stored_token()


def test_permanent_plan_no_expiry(tmp_path, server, signer, clock):
    server.plan = "perpetual"
    server.expires_in = None
    manager = make_manager(tmp_path, server, signer, clock)
    manager.activate(GOOD_KEY)
    assert manager.status()["expires_at"] is None
    # 永久版无到期时间，但 grace_until 随复验滚动：长期不复验会越过宽限，
    # 复验成功后恢复 active（服务器滚动签发新 grace_until）。
    clock["now"] += 400 * 86400
    assert manager.state() == "expired"
    assert manager.verify()["ok"]
    assert manager.state() == "active"


# ---------------------------------------------------------------------------
# 路径映射与 Web 门控
# ---------------------------------------------------------------------------

def test_feature_for_path():
    assert feature_for_path("/") is None
    assert feature_for_path("/settings") is None
    assert feature_for_path("/license") is None
    assert feature_for_path("/tasks") == "archive"
    assert feature_for_path("/sync/3/run") == "archive"
    assert feature_for_path("/tesee/subs") == "subs"
    assert feature_for_path("/tesee/accounts") is None
    assert feature_for_path("/rapid") == "rapid"
    assert feature_for_path("/playback") == "proxy"
    assert feature_for_path("/playback/settings") is None
    assert feature_for_path("/mp/discover") == "mp"
    assert feature_for_path("/mp/settings") is None
    # media：网页与设置端点门控；/settings 本体仍放行，/mp 不受影响
    assert feature_for_path("/media") == "media"
    assert feature_for_path("/media/libraries") == "media"
    assert feature_for_path("/settings/media-server") == "media"
    assert feature_for_path("/settings/media-server/save") == "media"
    assert feature_for_path("/settings") is None
    assert feature_for_path("/settings/backup") is None
    assert feature_for_path("/mediacenter") is None  # 前缀须以 / 分界


def _enforce_client(tmp_path, server, signer, clock, monkeypatch):
    import app.license as _license_module

    monkeypatch.setattr(_license_module, "DEFAULT_MODE", "enforce")
    from app.main import create_app

    application = create_app(tmp_path / "data", start_watcher=False)
    manager = LicenseManager(
        application.state.settings, tmp_path / "data",
        server_url="https://license.test", transport=server.transport(),
        public_keys=signer.public_keys, clock=lambda: clock["now"], mode="enforce")
    application.state.license_manager = manager
    return application, manager


def _setup_login(client: TestClient):
    resp = client.post("/setup", data={
        "username": "admin", "password": PASSWORD, "confirm": PASSWORD},
        follow_redirects=False)
    assert resp.status_code == 303, resp.text
    resp = client.post("/login", data={
        "username": "admin", "password": PASSWORD, "next": "/"},
        follow_redirects=False)
    assert resp.status_code == 303, resp.text


def test_web_gating_unlicensed_then_activate(tmp_path, server, signer, clock, monkeypatch):
    application, manager = _enforce_client(tmp_path, server, signer, clock, monkeypatch)
    with TestClient(application) as client:
        _setup_login(client)
        # 仪表盘只读放行且带未激活横幅
        resp = client.get("/")
        assert resp.status_code == 200
        assert "尚未激活" in resp.text
        # 功能页被挡 → 跳转激活页
        resp = client.get("/tasks", follow_redirects=False)
        assert resp.status_code == 303
        assert resp.headers["location"].startswith("/license")
        resp = client.get("/tesee/subs", follow_redirects=False)
        assert resp.status_code == 303
        # API 风格请求回 403 JSON
        resp = client.get("/mp/discover", headers={"accept": "application/json"})
        assert resp.status_code == 403
        assert resp.json()["error"] == "license_required"
        # 设置与激活页放行
        assert client.get("/settings").status_code == 200
        assert "授权" in client.get("/settings").text
        resp = client.get("/license")
        assert resp.status_code == 200 and "授权激活" in resp.text
        status = client.get("/api/license/status").json()
        assert status["state"] == "unlicensed"
        # 错误 key 给中文提示
        resp = client.post("/license/activate", data={"key": "TSEE-WRONG"},
                           follow_redirects=True)
        assert "无效" in resp.text
        # 正确激活后功能解锁
        resp = client.post("/license/activate", data={"key": GOOD_KEY},
                           follow_redirects=True)
        assert "激活成功" in resp.text
        assert client.get("/tasks").status_code == 200
        assert client.get("/api/license/status").json()["state"] == "active"


def test_web_gating_features_subset(tmp_path, server, signer, clock, monkeypatch):
    server.features = ["archive"]
    application, manager = _enforce_client(tmp_path, server, signer, clock, monkeypatch)
    with TestClient(application) as client:
        _setup_login(client)
        client.post("/license/activate", data={"key": GOOD_KEY}, follow_redirects=True)
        assert client.get("/tasks").status_code == 200
        resp = client.get("/tesee/subs", follow_redirects=False)
        assert resp.status_code == 303
        assert resp.headers["location"].startswith("/license")


def test_web_gating_media_feature(tmp_path, server, signer, clock, monkeypatch):
    """enforce 模式：无 media 位时 /media 跳激活页、API 风格回 403；有位放行。"""
    server.features = ["archive", "subs", "proxy", "rapid", "mp"]  # 老令牌
    application, manager = _enforce_client(tmp_path, server, signer, clock, monkeypatch)
    with TestClient(application) as client:
        _setup_login(client)
        client.post("/license/activate", data={"key": GOOD_KEY}, follow_redirects=True)
        assert manager.feature_allowed("media") is False
        # HTML 请求：跳转激活页
        resp = client.get("/media", follow_redirects=False)
        assert resp.status_code == 303
        assert resp.headers["location"].startswith("/license")
        resp = client.get("/settings/media-server", follow_redirects=False)
        assert resp.status_code == 303
        assert resp.headers["location"].startswith("/license")
        # API 风格请求：403 JSON 且标明 media
        resp = client.get("/media", headers={"accept": "application/json"})
        assert resp.status_code == 403
        assert resp.json()["error"] == "license_required"
        assert resp.json()["feature"] == "media"
        # 既有路径不受影响
        assert client.get("/settings").status_code == 200
        assert client.get("/tasks").status_code == 200
        # 复验拿到带 media 的新令牌后不再被授权门控拦截
        server.features = list(FEATURES)
        assert manager.verify()["ok"]
        assert manager.feature_allowed("media") is True
        resp = client.get("/media", follow_redirects=False)
        assert not (resp.status_code == 303
                    and resp.headers.get("location", "").startswith("/license"))
        resp = client.get("/media", headers={"accept": "application/json"})
        assert resp.status_code != 403 or resp.json().get("error") != "license_required"
        resp = client.get("/settings/media-server", follow_redirects=False)
        assert not (resp.status_code == 303
                    and resp.headers.get("location", "").startswith("/license"))


def test_web_grace_banner(tmp_path, server, signer, clock, monkeypatch):
    application, manager = _enforce_client(tmp_path, server, signer, clock, monkeypatch)
    with TestClient(application) as client:
        _setup_login(client)
        client.post("/license/activate", data={"key": GOOD_KEY}, follow_redirects=True)
        server.network_down = True
        manager.verify()
        assert manager.state() == "grace"
        resp = client.get("/")
        assert resp.status_code == 200
        assert "剩余宽限" in resp.text
        # 宽限期功能照常
        assert client.get("/tasks").status_code == 200


# ---------------------------------------------------------------------------
# 调度层与反代门控
# ---------------------------------------------------------------------------

def test_tesee_scheduler_gated(tmp_path, server, signer, clock):
    from app.tesee.scheduler import Scheduler

    calls = []

    class FakeEngine:
        async def run_once(self):
            calls.append("subs")
            return {"errors": []}

        async def run_radar_once(self):
            calls.append("radar")
            return {"errors": []}

    manager = make_manager(tmp_path, server, signer, clock)
    scheduler = Scheduler(None, {}, FakeEngine(), FakeEngine(),
                          license_manager=manager)
    result = asyncio.run(scheduler.run_job_now("tesee_subs"))
    assert result.get("skipped") == "license"
    assert calls == []
    manager.activate(GOOD_KEY)
    asyncio.run(scheduler.run_job_now("tesee_subs"))
    assert calls == ["subs"]


def test_sync_scheduler_gated(tmp_path, server, signer, clock):
    from app.db import Database
    from app.syncer import scheduler_loop

    data_dir = tmp_path / "data"
    data_dir.mkdir(parents=True, exist_ok=True)
    db = Database(data_dir / "mymedia.db")
    task_id = db.create_sync_task({
        "name": "同步", "media_dir": str(tmp_path / "media"),
        "strm_dir": str(tmp_path / "strm"), "enabled": 1, "interval_minutes": 5,
    })
    manager = make_manager(tmp_path, server, signer, clock)
    stop = threading.Event()
    thread = threading.Thread(
        target=scheduler_loop, args=(db, stop),
        kwargs={"tick_sec": 0.05, "license_manager": manager}, daemon=True)
    thread.start()
    time.sleep(0.3)
    stop.set()
    thread.join(timeout=5)
    assert db.list_sync_runs(task_id) == []


def test_proxy_gated(tmp_path, server, signer, clock):
    from app.db import Database
    from app.redia.cache import DirectUrlCache
    from app.redia.playback import PlaybackResolver
    from app.redia.proxy import ProxyContext, make_proxy_app

    data_dir = tmp_path / "data"
    data_dir.mkdir(parents=True, exist_ok=True)
    db = Database(data_dir / "mymedia.db")
    settings: dict = {}
    resolver = PlaybackResolver(settings, DirectUrlCache(db), drives={})

    def backend(request: httpx.Request) -> httpx.Response:
        return httpx.Response(200, json={"ok": True})

    manager = make_manager(tmp_path, server, signer, clock)
    ctx = ProxyContext(
        db=db, settings=settings, resolver=resolver,
        http_client_factory=lambda: httpx.AsyncClient(
            transport=httpx.MockTransport(backend), follow_redirects=False),
        license_manager=manager)
    server_row = {"id": 1, "name": "Emby", "kind": "emby",
                  "backend_url": "http://backend", "direct_enabled": 1,
                  "fallback_proxy": 1}
    client = TestClient(make_proxy_app(server_row, ctx), raise_server_exceptions=False)
    resp = client.get("/emby/System/Info")
    assert resp.status_code == 403
    assert resp.json()["error"] == "license_required"
    manager.activate(GOOD_KEY)
    resp = client.get("/emby/System/Info")
    assert resp.status_code == 200


def test_engines_gated(tmp_path, server, signer, clock):
    from app.tesee.engine.checkin import CheckinEngine
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine

    manager = make_manager(tmp_path, server, signer, clock)
    subs = SubsEngine(None, {}, clients={}, license_manager=manager)
    summary = asyncio.run(subs.run_once())
    assert summary.get("skipped") == "license"
    result = asyncio.run(subs.manual_unlock_candidate(1))
    assert result["ok"] is False and result["action"] == "license"

    transfer = TransferEngine(None, {}, clients={}, license_manager=manager)
    assert asyncio.run(transfer.process_retry_queue()) == {
        "checked": 0, "succeeded": 0, "failed": 0}
    with pytest.raises(Exception) as excinfo:
        asyncio.run(transfer.transfer_link("https://example.com/share"))
    assert "授权" in str(excinfo.value)

    checkin = CheckinEngine(None, {}, clients={}, license_manager=manager)
    results = asyncio.run(checkin.run_once(force=True))
    assert all(r["skipped"] for r in results.values())


def test_mode_off_bypasses(tmp_path, server, signer, clock):
    manager = make_manager(tmp_path, server, signer, clock, mode="off")
    assert manager.state() == "active"
    assert all(manager.feature_allowed(f) for f in FEATURES)


def test_machine_id_stable_across_hostname_change(tmp_path, server, signer, clock, monkeypatch):
    """指纹只依赖数据卷 UUID：容器重建（hostname 变化）不得改变 machine_id。"""
    manager = make_manager(tmp_path, server, signer, clock)
    first = manager.machine_id()
    manager._machine_id = None
    monkeypatch.setattr("socket.gethostname", lambda: "totally-different-host")
    assert manager.machine_id() == first
    # 新 manager（模拟容器重建后进程重启）读同一数据卷，指纹一致
    manager2 = make_manager(tmp_path, server, signer, clock)
    assert manager2.machine_id() == first
