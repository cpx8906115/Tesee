"""播放 Web 层：登录守卫/服务器 CRUD/播放设置/缓存/记录（MyRedia test_web 移植）。

路由适配：MyRedia 的 /servers、/drives、/settings、/records、/cache
合并为 Tesee 的 /playback、/playback/settings、/playback/records、
/playback/cache；115 登录入口在主应用 /p115，本页只验状态显示与不回显。
"""

from __future__ import annotations

import pytest
from starlette.testclient import TestClient

from app.main import create_app


@pytest.fixture()
def client(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    with TestClient(app, raise_server_exceptions=False) as test_client:
        yield test_client


@pytest.fixture()
def authed(client):
    resp = client.post("/setup", data={"username": "admin",
                                       "password": "password123",
                                       "confirm": "password123"},
                       follow_redirects=False)
    assert resp.status_code == 303
    return client


def test_healthz_public(client):
    assert client.get("/healthz").json() == {"ok": True}


def test_setup_then_dashboard(authed):
    resp = authed.get("/")
    assert resp.status_code == 200
    assert "仪表盘" in resp.text
    assert "今日播放" in resp.text


def test_login_guard(client):
    client.post("/setup", data={"username": "admin", "password": "password123",
                                "confirm": "password123"}, follow_redirects=False)
    client.post("/logout", follow_redirects=False)
    resp = client.get("/playback", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/login")
    resp = client.post("/login", data={"username": "admin", "password": "wrong-pass"},
                       follow_redirects=False)
    assert resp.status_code == 401
    resp = client.post("/login", data={"username": "admin", "password": "password123"},
                       follow_redirects=False)
    assert resp.status_code == 303


def test_default_server_seeded(authed):
    resp = authed.get("/playback")
    assert "Emby" in resp.text
    assert "8131" in resp.text
    assert "172.17.0.1:8096" in resp.text


def test_server_crud(authed):
    resp = authed.post("/playback/servers/new", data={
        "name": "fnOS", "kind": "generic", "backend_url": "http://127.0.0.1:56662",
        "listen_port": "8132", "emby_api_key": "", "mappings_text": "",
        "enabled": "",
    }, follow_redirects=False)
    assert resp.status_code == 303
    resp = authed.get("/playback")
    assert "fnOS" in resp.text
    # 端口冲突被拒绝
    resp = authed.post("/playback/servers/new", data={
        "name": "冲突", "kind": "generic", "backend_url": "http://127.0.0.1:1",
        "listen_port": "8132", "emby_api_key": "", "mappings_text": "", "enabled": "",
    }, follow_redirects=False)
    assert "err=" in resp.headers["location"]
    # 删除
    servers = authed.app.state.db.list_redia_servers()
    target = next(s for s in servers if s["name"] == "fnOS")
    authed.post(f"/playback/servers/{target['id']}/delete", follow_redirects=False)
    assert "fnOS" not in authed.get("/playback").text


def test_server_mappings_validation(authed):
    resp = authed.post("/playback/servers/new", data={
        "name": "坏映射", "kind": "emby", "backend_url": "http://127.0.0.1:8096",
        "listen_port": "8133", "emby_api_key": "k",
        "mappings_text": "没有箭头的一行", "enabled": "",
    }, follow_redirects=False)
    assert "err=" in resp.headers["location"]


def test_settings_save_and_tg_test(authed):
    resp = authed.post("/playback/settings", data={
        "url_cache_expire": "900", "ua_strategy": "fixed", "ua_fixed": "FixedUA",
        "tg_notify_fail_302": "1", "drive_min_interval_sec": "0.5",
    }, follow_redirects=False)
    assert resp.status_code == 303
    settings = authed.app.state.settings
    assert settings.get("url_cache_expire") == "900"
    assert settings.get("ua_strategy") == "fixed"
    assert authed.app.state.redia.url_cache.default_expire == 900
    # 分事件开关落库：fail_302 开、proxy_start 关（未勾选）
    assert settings.get("tg_notify_fail_302") == "1"
    assert settings.get("tg_notify_proxy_start") == "0"


def test_cache_page_and_clear(authed):
    db = authed.app.state.db
    db.redia_cache_set("115|x.mkv|abc", "115", "x.mkv", "https://cdn/x", "UA", 9999999999)
    resp = authed.get("/playback/cache")
    assert "x.mkv" in resp.text
    authed.post("/playback/cache/clear", follow_redirects=False)
    assert db.redia_cache_list() == []


def test_playback_settings_p115_status(authed):
    resp = authed.get("/playback/settings")
    assert "115 网盘" in resp.text
    assert "光鸭云盘" in resp.text
    # 115 cookie 经主应用同一设置键保存（/p115 扫码写入同一键）
    authed.app.state.settings.set_secret("p115_cookie", "UID=1; CID=2; SEID=3; KID=4")
    resp = authed.get("/playback/settings")
    assert "已登录" in resp.text
    # cookie 不回显
    assert "SEID=3" not in resp.text
    # 播放驱动与秒传共用同一会话
    assert authed.app.state.redia.p115.configured() is True


def test_records_page(authed):
    db = authed.app.state.db
    db.add_redia_play_record(server_id=1, item_id="42", item_name="测试电影",
                             user_name="alice", client="Infuse", result="redirect",
                             drive="115", cloud_path="媒体/x.mkv", duration_ms=120)
    resp = authed.get("/playback/records")
    assert "测试电影" in resp.text
    assert "302 直链" in resp.text
    resp = authed.get("/playback/records?result=failed")
    assert "测试电影" not in resp.text


def test_records_delete_and_clear(authed):
    db = authed.app.state.db
    rid = db.add_redia_play_record(server_id=1, item_id="1", item_name="待删片",
                                   result="redirect", drive="115")
    db.add_redia_play_record(server_id=1, item_id="2", item_name="错误片",
                             result="error", drive="115")
    resp = authed.post(f"/playback/records/{rid}/delete", follow_redirects=False)
    assert resp.status_code == 303
    assert db.count_redia_play_records() == 1
    resp = authed.post("/playback/records/clear", data={"result": "error"},
                       follow_redirects=False)
    assert resp.status_code == 303
    assert db.count_redia_play_records() == 0
    resp = authed.post("/playback/records/999999/delete", follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]


def test_records_page_compact_cards_and_local_time(authed):
    client = authed
    db = client.app.state.db
    db.add_redia_play_record(
        item_id="x1", item_name="测试片 S01E01", user_name="u1",
        drive="guangya", result="redirect", duration_ms=900)
    page = client.get("/playback/records")
    assert page.status_code == 200
    assert 'class="rec-list"' in page.text
    assert "T" not in page.text.split("rec-item-time")[1][:40]  # 非 ISO 原样输出
