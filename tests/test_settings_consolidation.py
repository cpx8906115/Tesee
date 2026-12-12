"""设置整合测试（2026-12-11）：订阅设置迁追更页、PT 站点管理迁 PT 页、
媒体管理块收归媒体服务端面板、旧锚点兼容跳转。

口径：
- GET /tesee/subs/settings、GET /pt/settings 为真页面（带标签栏高亮）；
- 保存沿用既有接口与键名，保存后跳回各自新页面；
- /settings 不再含订阅/PT 节与媒体管理块，只留服务配置 + 面板入口；
- settings.js 对旧 hash（#subs/#pt-sites/#group-subs）跳转新页面；
- 媒体管理端点保存后跳回 /media-server 对应锚点。
"""
from __future__ import annotations

import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402

PASSWORD = "test-password-123"
ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303, resp.text
        yield c


def test_subs_settings_page_renders(client):
    resp = client.get("/tesee/subs/settings")
    assert resp.status_code == 200
    html = resp.text
    # 标签栏高亮追更设置
    assert 'href="/tesee/subs/settings"' in html
    assert "追更设置" in html
    # 保存表单与关键字段（键名不变）
    assert 'action="/settings/subs"' in html
    for field in ("auto_unlock", "unlock_daily_max", "unlock_max_per_run",
                  "daily_briefing_time", "checkin_enabled",
                  "p115_checkin_enabled", "subs_interval_minutes",
                  "candidate_score_weight_size"):
        assert f'name="{field}"' in html, field
    # 签到时间入口在签到页，不在设置页：此处只留指引链接
    assert 'name="checkin_time"' not in html
    assert 'href="/tesee/checkins#checkin-time"' in html
    # 立即触发按钮
    for action in ("/tesee/jobs/subs/run", "/tesee/jobs/checkin/run",
                   "/tesee/jobs/briefing/run"):
        assert f'action="{action}"' in html, action


def test_subs_settings_save_redirects_to_new_page(app, client):
    resp = client.post("/settings/subs", data={
        "auto_unlock": "1", "unlock_daily_max": "20",
        "unlock_max_per_run": "3", "unlock_max_points_per_item": "5",
        "unlock_min_balance_reserve": "20",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "daily_briefing_time": "08:30",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].split("?")[0] == "/tesee/subs/settings"
    assert app.state.settings.get("auto_unlock") == "1"
    assert app.state.settings.get("unlock_daily_max") == "20"
    # 校验失败同样回新页
    resp = client.post("/settings/subs", data={
        "unlock_daily_max": "abc", "unlock_max_per_run": "3",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "daily_briefing_time": "08:30",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert "/tesee/subs/settings" in resp.headers["location"]
    assert "err=" in resp.headers["location"]


def test_pt_settings_page_renders(client):
    resp = client.get("/pt/settings")
    assert resp.status_code == 200
    html = resp.text
    assert "PT 站点" in html
    assert 'href="/pt/settings"' in html
    for action in ("/settings/pt/save", "/settings/pt/sites/save"):
        assert f'action="{action}"' in html, action
    for field in ("pt_enabled", "pt_checkin_enabled",
                  "pt_min_seeders", "pt_max_per_run"):
        assert f'name="{field}"' in html, field
    # PT 签到时间唯一编辑入口在签到页：PT 设置只读回显 + 指引链接
    assert 'name="pt_checkin_time"' not in html
    assert 'href="/tesee/checkins#pt-checkin-time"' in html


def test_pt_save_redirects_to_new_page(app, client):
    resp = client.post("/settings/pt/save", data={
        "pt_enabled": "1", "pt_checkin_enabled": "1",
        "pt_checkin_time": "7:30", "pt_poll_interval_sec": "1800",
        "pt_min_seeders": "1", "pt_max_per_run": "3",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].split("?")[0] == "/pt/settings"
    assert app.state.settings.get("pt_checkin_time") == "07:30"
    resp = client.post("/settings/pt/sites/save", data={
        "name": "测试站", "base_url": "pt.example.com",
        "cookie": "c_secure_uid=9", "enabled": "1",
        "priority": "5", "category": "tesee"}, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].split("?")[0] == "/pt/settings"


def test_settings_center_slimmed(client):
    html = client.get("/settings").text
    # 订阅/PT 节已迁出
    assert 'id="group-subs"' not in html
    assert 'id="subs"' not in html
    assert 'id="pt-sites"' not in html
    assert 'action="/settings/subs"' not in html
    assert 'action="/settings/pt/save"' not in html
    # 媒体管理块不在设置页
    for action in ("/settings/media-server/libraries",
                   "/settings/media-server/users",
                   "/settings/media-server/api-keys",
                   "/settings/media-server/import/dry-run",
                   "/settings/media-server/guangya-compare",
                   "/settings/media-server/p115-compare",
                   "/settings/media-server/images/scan"):
        assert f'action="{action}"' not in html, action
    # 服务配置保留 + 面板入口
    assert 'id="media-server"' in html
    assert 'action="/settings/media-server/save"' in html
    assert 'name="media_server_port"' in html
    assert 'href="/media-server"' in html
    assert "打开媒体服务端面板" in html
    # 完成度清单解锁项指向新页
    assert 'href="/tesee/subs/settings"' in html


def test_legacy_hash_redirect_in_settings_js():
    js = (ROOT / "app" / "static" / "settings.js").read_text(encoding="utf-8")
    assert "LEGACY_HASH_REDIRECTS" in js
    assert '"subs": "/tesee/subs/settings"' in js
    assert '"pt-sites": "/pt/settings"' in js
    assert "location.replace" in js


def test_panel_hosts_media_management(client):
    html = client.get("/media-server").text
    assert html
    # 库添加/导入（对照校验已移除）
    assert 'action="/settings/media-server/libraries"' in html
    assert 'id="import"' in html
    assert 'id="compare"' not in html
    assert 'action="/settings/media-server/guangya-compare"' not in html
    assert 'action="/settings/media-server/p115-compare"' not in html
    assert 'name="emby_db_path"' in html


def test_media_management_redirects_to_panel(client):
    resp = client.post("/settings/media-server/libraries", data={
        "name": "电影", "lib_type": "movies",
        "root_paths": "/media/电影"}, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/media-server")
    assert resp.headers["location"].endswith("#libraries")
    resp = client.post("/settings/media-server/images/scan",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].endswith("#images")


def test_legacy_tesee_settings_redirect(client):
    resp = client.get("/tesee/settings", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"] == "/tesee/subs/settings"
    resp = client.get("/tesee/settings?msg=hello", follow_redirects=False)
    assert resp.headers["location"] == "/tesee/subs/settings?msg=hello"
