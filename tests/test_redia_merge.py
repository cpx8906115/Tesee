"""合并专项：115/光鸭单会话、迁移幂等与优先级、反代监听启停、播放页登录守卫。"""

from __future__ import annotations

import json
import socket
import sqlite3
import time

import httpx
import pytest
from starlette.testclient import TestClient

from app.main import create_app
from app.redia.drives.guangya_drive import GuangyaDrive
from app.redia.drives.p115_drive import P115Drive
from app.tesee.clients.guangya import GuangyaClient
from tests.redia_helpers import db, settings  # noqa: F401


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
    assert app.state.redia is not None
    assert app.state.tesee is not None
    assert app.state.redia.guangya.client is app.state.tesee.clients["guangya"]


# ---------------------------------------------------------------------------
# 迁移脚本：保留 id 幂等搬运 + 设置优先级
# ---------------------------------------------------------------------------

_OLD_SCHEMA = """
CREATE TABLE settings (key TEXT PRIMARY KEY, value TEXT, updated TEXT);
CREATE TABLE servers (
    id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT, kind TEXT DEFAULT 'emby',
    backend_url TEXT, listen_port INTEGER, emby_api_key TEXT DEFAULT '',
    mappings_json TEXT DEFAULT '[]', direct_enabled INTEGER DEFAULT 1,
    fallback_proxy INTEGER DEFAULT 1, enabled INTEGER DEFAULT 1,
    created TEXT, updated TEXT);
CREATE TABLE play_records (
    id INTEGER PRIMARY KEY AUTOINCREMENT, server_id INTEGER, item_id TEXT,
    item_name TEXT, user_name TEXT, client TEXT, result TEXT, drive TEXT,
    cloud_path TEXT, duration_ms INTEGER, error TEXT, created TEXT);
CREATE TABLE url_cache (
    cache_key TEXT PRIMARY KEY, drive TEXT, cloud_path TEXT, url TEXT,
    ua TEXT, created TEXT, expires_at REAL);
"""


def _make_old_db(tmp_path):
    from app.crypto import CredentialCipher

    old_dir = tmp_path / "old"
    old_dir.mkdir()
    old_path = old_dir / "myredia.db"
    conn = sqlite3.connect(old_path)
    conn.executescript(_OLD_SCHEMA)
    cipher = CredentialCipher(old_dir)
    conn.execute(
        "INSERT INTO servers (id, name, kind, backend_url, listen_port, emby_api_key,"
        " mappings_json, direct_enabled, fallback_proxy, enabled, created, updated)"
        " VALUES (7, 'Emby', 'emby', 'http://127.0.0.1:8096', 8131, 'test-old-key-000',"
        " '[{\"from\": \"/media/115/\", \"to\": \"\", \"drive\": \"115\"}]', 1, 1, 1,"
        " '2026-12-08T00:00:00+00:00', '2026-12-08T00:00:00+00:00')")
    conn.execute(
        "INSERT INTO play_records (id, server_id, item_id, item_name, user_name,"
        " client, result, drive, cloud_path, duration_ms, error, created)"
        " VALUES (3, 7, '42', '测试电影', 'Alice', 'Infuse', 'redirect', '115',"
        " '媒体/x.mkv', 120, '', '2026-12-08T01:00:00+00:00')")
    settings_rows = {
        "p115_cookie": cipher.encrypt_value("UID=test-old; CID=test-2; SEID=test-3; KID=test-4"),
        "guangya_access_token": cipher.encrypt_value("test-token-000"),
        "guangya_refresh_token": cipher.encrypt_value("gy-rt-old"),
        "ua_strategy": "fixed",
        "ua_fixed": "OldUA",
        "url_cache_expire": "900",
        "tg_notify_fail_302": "0",
        "tg_bot_token": cipher.encrypt_value("old-bot-token"),
        "tg_chat_id": "111",
        "web_password_hash": "old-hash",
        "web_username": "oldadmin",
    }
    for key, value in settings_rows.items():
        conn.execute("INSERT INTO settings (key, value, updated) VALUES (?, ?, '')",
                     (key, value))
    conn.commit()
    conn.close()
    return old_path, old_dir


def _run_migrate(tmp_path, old_path, old_dir, dry_run=False):
    import migrate_from_myredia as mig
    from app.config import SettingsStore
    from app.crypto import CredentialCipher
    from app.db import Database

    new_dir = tmp_path / "new"
    new_dir.mkdir(exist_ok=True)
    db_new = Database(new_dir / "mymedia.db")
    settings_new = SettingsStore(db_new, CredentialCipher(new_dir))
    old = sqlite3.connect(f"file:{old_path}?mode=ro", uri=True)
    counts = mig.migrate_tables(old, db_new, dry_run)
    keys = mig.migrate_settings(old, CredentialCipher(old_dir), settings_new, dry_run)
    old.close()
    return db_new, settings_new, counts, keys


def test_migration_idempotent_and_priority(tmp_path):
    old_path, old_dir = _make_old_db(tmp_path)
    db_new, settings_new, counts, keys = _run_migrate(tmp_path, old_path, old_dir)
    assert counts == {"redia_servers": 1, "redia_play_records": 1, "redia_url_cache": 0}
    server = db_new.get_redia_server(7)
    assert server is not None and server["name"] == "Emby"
    assert server["listen_port"] == 8131
    records = db_new.list_redia_play_records()
    assert records[0]["id"] == 3 and records[0]["item_name"] == "测试电影"
    # 设置：登录态迁入（重加密后可读）、播放设置覆盖、TG 机器人不迁、登录不迁
    assert settings_new.get_secret("p115_cookie") == "UID=test-old; CID=test-2; SEID=test-3; KID=test-4"
    assert settings_new.get_secret("guangya_access_token") == "test-token-000"
    assert settings_new.get_secret("guangya_token") == "test-token-000"  # 镜像键同步
    assert settings_new.get("ua_strategy") == "fixed"
    assert settings_new.get("url_cache_expire") == "900"
    assert settings_new.get("tg_notify_fail_302") == "0"
    assert settings_new.get_secret("tg_bot_token") == ""
    assert settings_new.get("tg_chat_id") == ""
    assert settings_new.get("web_username") == ""  # 登录不迁：新库无默认用户名，走首次设置
    assert "tg_bot_token" not in keys and "web_password_hash" not in keys
    # 幂等：重跑行数不变、无重复行
    db_new2, _s2, counts2, _k2 = _run_migrate(tmp_path, old_path, old_dir)
    assert counts2 == counts
    assert len(db_new2.list_redia_servers()) == 1
    assert len(db_new2.list_redia_play_records()) == 1


def test_migration_keeps_new_login_state(tmp_path):
    old_path, old_dir = _make_old_db(tmp_path)
    # 新库已有 115 登录态时不被旧值覆盖
    import migrate_from_myredia as mig
    from app.config import SettingsStore
    from app.crypto import CredentialCipher
    from app.db import Database

    new_dir = tmp_path / "new"
    new_dir.mkdir()
    db_new = Database(new_dir / "mymedia.db")
    settings_new = SettingsStore(db_new, CredentialCipher(new_dir))
    settings_new.set_secret("p115_cookie", "UID=new; CID=2; SEID=3; KID=4")
    settings_new.set("tg_chat_id", "999")
    old = sqlite3.connect(f"file:{old_path}?mode=ro", uri=True)
    mig.migrate_tables(old, db_new, False)
    keys = mig.migrate_settings(old, CredentialCipher(old_dir), settings_new, False)
    old.close()
    assert settings_new.get_secret("p115_cookie") == "UID=new; CID=2; SEID=3; KID=4"
    assert "p115_cookie" not in keys
    assert settings_new.get("tg_chat_id") == "999"
    # 光鸭新库为空仍迁入
    assert settings_new.get_secret("guangya_access_token") == "test-token-000"


def test_migration_dry_run_writes_nothing(tmp_path):
    old_path, old_dir = _make_old_db(tmp_path)
    db_new, settings_new, counts, keys = _run_migrate(
        tmp_path, old_path, old_dir, dry_run=True)
    assert counts["redia_servers"] == 1
    assert "p115_cookie" in keys
    assert db_new.list_redia_servers() == []
    assert settings_new.get_secret("p115_cookie") == ""


# ---------------------------------------------------------------------------
# 反代监听随条目保存启停（真实端口）
# ---------------------------------------------------------------------------

def _free_port() -> int:
    sock = socket.socket()
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    sock.close()
    return port


def _can_connect(port: int) -> bool:
    try:
        with socket.create_connection(("127.0.0.1", port), timeout=1.0):
            return True
    except OSError:
        return False


def test_proxy_listener_start_stop_on_save(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False, start_proxies=True)
    # 先停用种子条目，避免占用 8131
    seeded = app.state.db.list_redia_servers()[0]
    app.state.db.update_redia_server(int(seeded["id"]), {"enabled": 0})
    port = _free_port()
    with TestClient(app, raise_server_exceptions=False) as client:
        client.post("/setup", data={"username": "admin", "password": "test-password-123",
                                    "confirm": "test-password-123"}, follow_redirects=False)
        resp = client.post("/playback/servers/new", data={
            "name": "测试反代", "kind": "generic",
            "backend_url": "http://127.0.0.1:9", "listen_port": str(port),
            "emby_api_key": "", "mappings_text": "", "enabled": "1",
        }, follow_redirects=False)
        assert resp.status_code == 303
        assert "err=" not in resp.headers["location"]
        assert _can_connect(port)
        server = next(s for s in app.state.db.list_redia_servers()
                      if s["name"] == "测试反代")
        assert app.state.redia.manager.status[int(server["id"])].startswith("监听")
        # 保存为停用后监听关闭
        resp = client.post(f"/playback/servers/{server['id']}/edit", data={
            "name": "测试反代", "kind": "generic",
            "backend_url": "http://127.0.0.1:9", "listen_port": str(port),
            "emby_api_key": "", "mappings_text": "", "enabled": "",
        }, follow_redirects=False)
        assert resp.status_code == 303
        assert not _can_connect(port)


# ---------------------------------------------------------------------------
# 播放页登录守卫
# ---------------------------------------------------------------------------

def test_playback_pages_login_guard(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    with TestClient(app, raise_server_exceptions=False) as client:
        client.post("/setup", data={"username": "admin", "password": "test-password-123",
                                    "confirm": "test-password-123"}, follow_redirects=False)
        client.post("/logout", follow_redirects=False)
        for path in ("/playback", "/playback/records", "/playback/cache",
                     "/playback/settings", "/accounts", "/api/status"):
            resp = client.get(path, follow_redirects=False)
            assert resp.status_code == 303, path
            assert resp.headers["location"].startswith("/login"), path
        # 登录后可访问
        client.post("/login", data={"username": "admin", "password": "test-password-123"},
                    follow_redirects=False)
        assert client.get("/api/status").status_code == 200
        assert client.get("/playback/settings").status_code == 200
