"""追更导航合并测试：11 项收成 订阅/PT/记录/签到 4 项，页内标签栏与签到页 PT 区块。"""
from __future__ import annotations

import re
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app
from app.pt import models as pt_models

PASSWORD = "test-password-123"


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post("/setup", data={
            "username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


def _sidebar_tesee_block(html: str) -> str:
    start = html.index('id="nav-items-tesee"')
    end = html.index('data-nav-group="archive"', start)
    return html[start:end]


def _active_tab(html: str, href: str) -> bool:
    return f'class="btn btn-sm btn-primary" href="{href}"' in html


def test_sidebar_tesee_group_has_four_items(client):
    page = client.get("/tesee/subs")
    assert page.status_code == 200
    block = _sidebar_tesee_block(page.text)
    labels = re.findall(r'<span class="nav-label">([^<]+)</span>', block)
    assert labels == ["订阅", "PT", "签到", "记录"]
    assert "账号绑定" not in block


def test_old_routes_still_200(client):
    for path in ("/tesee/subs", "/tesee/rules", "/tesee/radar", "/mp/library-scan",
                 "/pt/search", "/pt/subs", "/tesee/transfers", "/tesee/unlocks",
                 "/logs", "/tesee/checkins"):
        resp = client.get(path)
        assert resp.status_code == 200, path


@pytest.mark.parametrize("path,href", [
    ("/tesee/subs", "/tesee/subs"),
    ("/tesee/rules", "/tesee/rules"),
    ("/tesee/radar", "/tesee/radar"),
    ("/mp/library-scan", "/mp/library-scan"),
    ("/pt/search", "/pt/search"),
    ("/pt/subs", "/pt/subs"),
    ("/tesee/transfers", "/tesee/transfers"),
    ("/tesee/unlocks", "/tesee/unlocks"),
    
])
def test_tab_highlight(client, path, href):
    page = client.get(path)
    assert page.status_code == 200
    assert _active_tab(page.text, href), path


def test_subs_tabs_present_on_subs_page(client):
    page = client.get("/tesee/subs")
    for label in ("订阅", "规则", "缺集扫描", "雷达"):
        assert f">{label}</a>" in page.text


def test_pt_tabs_present(client):
    page = client.get("/pt/search")
    assert ">搜索</a>" in page.text and ">订阅</a>" in page.text
    assert _active_tab(page.text, "/pt/search")
    assert not _active_tab(page.text, "/pt/subs")


def test_records_tabs_present(client):
    page = client.get("/tesee/transfers")
    for label in ("转存", "解锁记录"):
        assert f">{label}</a>" in page.text
    assert ">日志</a>" not in page.text


def test_crumbs_reflect_merged_structure(client):
    page = client.get("/tesee/rules")
    assert '<span class="crumb-group">订阅</span>' in page.text
    assert '<span class="crumb-current">规则</span>' in page.text
    page = client.get("/logs")
    assert '<span class="crumb-group">工具</span>' in page.text
    assert '<span class="crumb-current">全局日志</span>' in page.text
    resp = client.get("/tesee/logs", follow_redirects=False)
    assert resp.status_code == 303 and resp.headers["location"] == "/logs"
    page = client.get("/pt/subs")
    assert '<span class="crumb-group">PT</span>' in page.text


class _FakeCheckinClient:
    def __init__(self):
        self.calls = 0

    async def attendance(self):
        self.calls += 1
        return {"status": "ok", "bonus": "50", "bonus_value": 50.0,
                "streak_days": 3, "message": "签到成功，获得 50 魔力"}


def test_checkins_page_pt_section_and_actions(app, client):
    sid = pt_models.save_site(
        app.state.db, app.state.settings,
        name="测试站", base_url="https://example.com", cookie="c_secure_uid=1")
    fake = _FakeCheckinClient()
    app.state.pt_site_clients = {sid: fake}

    page = client.get("/tesee/checkins")
    assert page.status_code == 200
    assert "PT 站点签到" in page.text and "测试站" in page.text
    assert "今日未签到" in page.text

    resp = client.post(f"/tesee/checkins/pt/{sid}", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/tesee/checkins")
    assert "err=" not in resp.headers["location"]
    assert fake.calls == 1

    page = client.get("/tesee/checkins")
    assert "今日已签到" in page.text and "+50 魔力" in page.text
    assert "连续 3 天" in page.text

    resp = client.post("/tesee/checkins/pt/run", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/tesee/checkins")
