"""登录「记住我」：30 天长效会话、用户名预填、登出失效。"""

from __future__ import annotations

import re
import time

from fastapi.testclient import TestClient
from itsdangerous import URLSafeTimedSerializer

from app.main import create_app
from app.session_cookie import (
    COOKIE_MAX_AGE,
    REMEMBER_MAX_AGE,
    make_session_cookie,
    parse_session_payload,
)

PASSWORD = "remember-me-test-password"


def _make_app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False, startup_delay=0)


def _setup(client: TestClient) -> None:
    resp = client.post(
        "/setup",
        data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
        follow_redirects=False,
    )
    assert resp.status_code == 303


def _login(client: TestClient, remember: bool):
    data = {"username": "admin", "password": PASSWORD, "next": "/"}
    if remember:
        data["remember"] = "1"
    return client.post("/login", data=data, follow_redirects=False)


def _cookie_header(resp, name: str) -> str:
    for header in resp.headers.get_list("set-cookie"):
        if header.startswith(f"{name}="):
            return header
    raise AssertionError(f"响应无 {name} cookie: {resp.headers.get_list('set-cookie')}")


def _max_age(header: str) -> int:
    match = re.search(r"[Mm]ax-[Aa]ge=(\d+)", header)
    assert match, header
    return int(match.group(1))


def test_remember_me_cookie_max_age_30_days(tmp_path):
    app = _make_app(tmp_path)
    _setup(TestClient(app))
    resp = _login(TestClient(app), remember=True)
    assert resp.status_code == 303
    header = _cookie_header(resp, "mymedia_session")
    assert _max_age(header) == REMEMBER_MAX_AGE == 30 * 24 * 3600
    assert "HttpOnly" in header and "SameSite=lax" in header


def test_without_remember_keeps_7_days(tmp_path):
    app = _make_app(tmp_path)
    _setup(TestClient(app))
    resp = _login(TestClient(app), remember=False)
    assert resp.status_code == 303
    assert _max_age(_cookie_header(resp, "mymedia_session")) == COOKIE_MAX_AGE


def test_login_page_checkbox_default_checked_and_username_prefilled(tmp_path):
    app = _make_app(tmp_path)
    client = TestClient(app)
    _setup(client)
    # 登录成功后带上次用户名 cookie，登录页预填且勾选框默认勾选
    client.post("/logout", follow_redirects=False)
    page = client.get("/login")
    assert page.status_code == 200
    assert 'name="remember"' in page.text and "checked" in page.text
    assert 'value="admin"' in page.text
    # 用户名 cookie 不含密码
    assert PASSWORD not in page.text


def test_logout_invalidates_remember_session(tmp_path):
    app = _make_app(tmp_path)
    client = TestClient(app)
    _setup(client)
    _login(client, remember=True)
    assert client.get("/", follow_redirects=False).status_code == 200
    client.post("/logout", follow_redirects=False)
    resp = client.get("/", follow_redirects=False)
    assert resp.status_code == 303 and "/login" in resp.headers["location"]
    # 用户名预填保留
    assert 'value="admin"' in client.get("/login").text


def test_signature_age_limit_follows_remember_flag():
    secret = "test-secret"
    now = int(time.time())
    serializer = URLSafeTimedSerializer(secret, salt="mymedia-session")
    # 8 天前签发：普通会话已过期，记住我仍有效
    old = now - 8 * 24 * 3600
    plain = serializer.dumps({"u": "admin", "sid": "s1"}, )  # 现签
    assert parse_session_payload(secret, plain)["r"] is False
    # 用 itsdangerous 内部时间戳伪造旧签发时间
    import itsdangerous.timed as timed

    orig = timed.TimestampSigner.get_timestamp
    try:
        timed.TimestampSigner.get_timestamp = lambda self: old
        aged_plain = make_session_cookie(secret, "admin", "s1", remember=False)
        aged_remember = make_session_cookie(secret, "admin", "s1", remember=True)
        aged_31d = None
        timed.TimestampSigner.get_timestamp = lambda self: now - 31 * 24 * 3600
        aged_31d = make_session_cookie(secret, "admin", "s1", remember=True)
    finally:
        timed.TimestampSigner.get_timestamp = orig
    assert parse_session_payload(secret, aged_plain) is None
    payload = parse_session_payload(secret, aged_remember)
    assert payload and payload["u"] == "admin" and payload["r"] is True
    assert parse_session_payload(secret, aged_31d) is None


def test_login_cookie_has_no_secure_flag_for_http(tmp_path):
    """HTTP 直连部署：cookie 带 Secure 会被浏览器丢弃，必须不带。"""
    app = _make_app(tmp_path)
    _setup(TestClient(app))
    resp = _login(TestClient(app), remember=True)
    for name in ("mymedia_session", "tesee_last_user"):
        header = _cookie_header(resp, name)
        assert "Secure" not in header, header
        assert "HttpOnly" in header and "Path=/" in header
        assert "SameSite=lax" in header


def test_login_page_no_webview_hint(tmp_path):
    app = _make_app(tmp_path)
    _setup(TestClient(app))
    fn_ua = ("Mozilla/5.0 (iPhone; CPU iPhone OS 17_5_1 like Mac OS X) "
             "AppleWebKit/605.1.15 Mobile/15E148 FNOS/1.2.1202 "
             "FNAppType/iOS FNAppVer/1.38.4")
    client = TestClient(app, headers={"user-agent": fn_ua})
    assert "检测到在 App 内置浏览器" not in client.get("/login").text
    safari = TestClient(app, headers={"user-agent": "Mozilla/5.0 Safari/604.1"})
    assert "检测到在 App 内置浏览器" not in safari.get("/login").text
