"""B 组 PT+UI：PT 搜索渐进返回 + UI 合并去重回归。"""
from __future__ import annotations

import asyncio
import json
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app
from app.pt import models as pt_models
from app.pt.engine import iter_completed_site_searches, sort_search_results

PASSWORD = "test-password-123"
ROOT = Path(__file__).resolve().parents[1]
TEMPLATES = ROOT / "app" / "templates"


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


class _Site:
    def __init__(self, delay, results):
        self.delay, self.results = delay, results

    async def search(self, keyword, cat=""):
        await asyncio.sleep(self.delay)
        return self.results


def _torrent(tid, title, free=False, seeders=1):
    return {"id": tid, "title": title, "free": free, "seeders": seeders,
            "leechers": 0, "completed": 0, "size_bytes": 1024,
            "detail_url": "https://pt.example.com/details.php?id=" + tid}


def test_iter_completed_yields_fast_site_first():
    sites = [{"id": 1, "name": "慢站"}, {"id": 2, "name": "快站"}]
    delays = {1: 0.3, 2: 0.01}

    async def search_one(site):
        await asyncio.sleep(delays[site["id"]])
        return [{"id": str(site["id"])}], ""

    async def collect():
        return [name async for _s, _f, _e in
                iter_completed_site_searches(sites, search_one)
                for name in [_s["name"]]]

    assert asyncio.run(collect()) == ["快站", "慢站"]


def test_sort_search_results_free_first():
    rows = [_torrent("1", "a", seeders=99), _torrent("2", "b", free=True),
            _torrent("3", "c", seeders=5)]
    assert [r["id"] for r in sort_search_results(rows)] == ["2", "1", "3"]


def test_pt_search_stream_progressive(app, client):
    slow = pt_models.save_site(app.state.db, app.state.settings, site_id=0,
                               name="慢站", base_url="https://slow.example.com",
                               cookie="", enabled=True, priority=1,
                               category="tesee", cat_movie="", cat_tv="")
    fast = pt_models.save_site(app.state.db, app.state.settings, site_id=0,
                               name="快站", base_url="https://fast.example.com",
                               cookie="", enabled=True, priority=2,
                               category="tesee", cat_movie="", cat_tv="")
    app.state.pt_site_clients = {
        slow: _Site(0.3, [_torrent("s1", "片.慢站免费", free=True)]),
        fast: _Site(0.01, [_torrent("f1", "片.快站", seeders=50)]),
    }
    # 页面秒回外壳，不等慢站（结果不在首屏 HTML 里）
    page = client.get("/pt/search", params={"q": "片"})
    assert "pt-stream-status" in page.text and "片.慢站免费" not in page.text
    # 流式：快站事件先于慢站到达，done 收尾
    resp = client.get("/pt/search/stream", params={"q": "片"})
    assert resp.headers["content-type"].startswith("application/x-ndjson")
    events = [json.loads(line) for line in resp.text.splitlines() if line.strip()]
    assert events[0]["type"] == "start" and events[-1] == {"type": "done", "total": 2}
    site_events = [e for e in events if e["type"] == "site"]
    assert [e["site_name"] for e in site_events] == ["快站", "慢站"]
    assert site_events[0]["results"][0]["site_name"] == "快站"
    assert "downloaded" in site_events[0]["results"][0]
    # sync 回退仍整页渲染且免费优先
    page = client.get("/pt/search", params={"q": "片", "sync": "1"})
    assert page.text.index("片.慢站免费") < page.text.index("片.快站")


def test_ui_dedup_assertions(client):
    html = client.get("/tesee/subs").text
    assert "crumb-current" not in html
    assert "立即轮询订阅" in html
    assert "立即雷达扫描" not in html and "立即签到" not in html
    html = client.get("/tesee/unlocks").text
    assert "立即轮询订阅" not in html
    html = client.get("/mp/downloads").text
    assert '<details class="fold-note">' in html and "当前下载器配置" in html
    assert "立即检查完成并归档" in html
    resp = client.get("/license", follow_redirects=False)
    assert resp.status_code == 303 and resp.headers["location"] == "/settings#license"
    resp = client.get("/license", params={"err": "x"}, follow_redirects=False)
    assert resp.headers["location"] == "/settings?err=x#license"


def test_ui_template_dedup_static():
    settings_subs = (TEMPLATES / "settings_subs.html").read_text(encoding="utf-8")
    assert "立即发送简报" in settings_subs
    for gone in ("立即轮询订阅", "立即雷达扫描", "立即签到", "立即处理转存重试"):
        assert gone not in settings_subs
    panel = (TEMPLATES / "media_server_panel.html").read_text(encoding="utf-8")
    assert panel.count("empty_state(") >= 6
    assert '<p class="muted">尚无' not in panel and '<p class="muted">暂无' not in panel
    assert 'class="fold-note"' in panel  # 迁移长说明折叠
    settings = (TEMPLATES / "settings.html").read_text(encoding="utf-8")
    assert "{% if completeness.pending %}" in settings  # 就绪时不渲染完成度卡
