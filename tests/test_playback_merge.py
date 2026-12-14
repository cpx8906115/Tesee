"""合并专项：115/光鸭单会话、播放页登录守卫。"""

from __future__ import annotations

import time

import httpx
from starlette.testclient import TestClient

from app.main import create_app
from app.playback.drives.guangya_drive import GuangyaDrive
from app.playback.drives.p115_drive import P115Drive
from app.tesee.clients.guangya import GuangyaClient
from tests.playback_helpers import db, settings  # noqa: F401


# ---------------------------------------------------------------------------
# 115 单会话：秒传 make_client 与播放直链读同一 p115_cookie
# ---------------------------------------------------------------------------

def test_p115_single_session(settings):
    from app.rapid import make_client

    settings.set_secret("p115_cookie", "UID=1; CID=2; SEID=3; KID=4")
    rapid_client = make_client(settings)
    drive = P115Drive(settings)
    assert rapid_client.cookie == "UID=1; CID=2; SEID=3; KID=4"
    assert drive._cookie() == rapid_client.cookie
    # 换 cookie 后两边同读新值（同一设置键）
    settings.set_secret("p115_cookie", "UID=9; CID=8; SEID=7; KID=6")
    assert make_client(settings).cookie == "UID=9; CID=8; SEID=7; KID=6"
    assert P115Drive(settings)._cookie() == "UID=9; CID=8; SEID=7; KID=6"


# ---------------------------------------------------------------------------
# 光鸭单会话：播放短信登录/刷新与追更客户端共用同一令牌键
# ---------------------------------------------------------------------------

class _GuangyaMock:
    def __init__(self):
        self.calls: list[str] = []

    def handler(self, request: httpx.Request) -> httpx.Response:
        url = str(request.url)
        self.calls.append(url)
        if url.endswith("/v1/shield/captcha/init"):
            return httpx.Response(200, json={"captcha_token": "ct-1"})
        if url.endswith("/v1/auth/verification"):
            return httpx.Response(200, json={"verification_id": "vid-1", "expires_in": 300})
        if url.endswith("/v1/auth/verification/verify"):
            return httpx.Response(200, json={"verification_token": "vt-1"})
        if url.endswith("/v1/auth/signin"):
            return httpx.Response(200, json={"access_token": "at-1",
                                             "refresh_token": "rt-1", "expires_in": 7200})
        if url.endswith("/v1/auth/token"):
            return httpx.Response(200, json={"access_token": "at-2",
                                             "refresh_token": "rt-2", "expires_in": 7200})
        return httpx.Response(404, json={"code": 404, "message": "not found"})


async def test_guangya_sms_login_shares_tesee_tokens(settings):
    mock = _GuangyaMock()
    drive = GuangyaDrive(settings, transport=httpx.MockTransport(mock.handler))
    sent = await drive.send_sms_code("13800000000")
    result = await drive.login_sms(sent["session_id"], "123456")
    assert result["ok"] is True
    # 写入 Tesee 令牌键，追更客户端直接读到同一会话
    assert settings.get_secret("guangya_access_token") == "at-1"
    tesee_client = GuangyaClient(settings)
    assert tesee_client._access_token() == "at-1"
    assert tesee_client._refresh_token_value() == "rt-1"
    await drive.aclose()
    await tesee_client.aclose()


async def test_guangya_refresh_delegates_to_tesee_client(settings):
    mock = _GuangyaMock()
    settings.set_secret("guangya_access_token", "at-old")
    settings.set_secret("guangya_refresh_token", "rt-1")
    settings.set("guangya_token_expires_at", str(int(time.time()) - 10))
    drive = GuangyaDrive(settings, transport=httpx.MockTransport(mock.handler))
    token = await drive.ensure_token()
    assert token == "at-2"
    assert any(u.endswith("/v1/auth/token") for u in mock.calls)
    # 轮换后的令牌回写同一键，追更侧立即可见
    assert settings.get_secret("guangya_access_token") == "at-2"
    assert settings.get_secret("guangya_refresh_token") == "rt-2"
    await drive.aclose()


def test_runtime_reuses_tesee_guangya_client(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    assert app.state.playback is not None
    assert app.state.tesee is not None
    assert app.state.playback.guangya.client is app.state.tesee.clients["guangya"]


# ---------------------------------------------------------------------------
# 播放页登录守卫
# ---------------------------------------------------------------------------

def test_playback_pages_login_guard(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    with TestClient(app, raise_server_exceptions=False) as client:
        client.post("/setup", data={"username": "admin", "password": "password123",
                                    "confirm": "password123"}, follow_redirects=False)
        client.post("/logout", follow_redirects=False)
        for path in ("/playback", "/playback/records", "/playback/cache",
                     "/settings", "/api/status"):
            resp = client.get(path, follow_redirects=False)
            assert resp.status_code == 303, path
            assert resp.headers["location"].startswith("/login"), path
        # 登录后可访问
        client.post("/login", data={"username": "admin", "password": "password123"},
                    follow_redirects=False)
        assert client.get("/api/status").status_code == 200
        assert client.get("/settings").status_code == 200
