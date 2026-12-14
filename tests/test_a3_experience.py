"""A3 体验 bug 针对性测试：时间格式 / bundled 授权 / toast / 雷达不可用 /
PT 空状态 / 英文内部词中文化 / 重复 CTA。"""
from __future__ import annotations

import json
import re
import sys
from datetime import date, datetime
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.tesee import models  # noqa: E402

PASSWORD = "test-password-123"
ROOT = Path(__file__).resolve().parents[1]


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post("/setup", data={"username": "admin", "password": PASSWORD,
                                      "confirm": PASSWORD}, follow_redirects=False)
        assert resp.status_code == 303
        yield c


def _local(iso_utc: str) -> str:
    return (datetime.fromisoformat(iso_utc.replace("Z", "+00:00"))
            .astimezone().strftime("%m-%d %H:%M:%S"))


def test_dashboard_generated_at_not_reparsed():
    js = (ROOT / "app/static/app.js").read_text(encoding="utf-8")
    # 仅 ISO 原串才 new Date 解析，已格式化的 MM-DD 串直接上屏（防 2001-12-12）
    assert r"/^\d{4}-\d{2}-\d{2}[T ]/.test(String(value))" in js
    assert "getFullYear" not in js.split("generated_at")[1].split("}")[0]


def test_dashboard_updated_at_local_format(client):
    html = client.get("/").text
    m = re.search(r"更新于 <span[^>]*>([^<]+)</span>", html)
    assert m and re.fullmatch(r"\d{2}-\d{2} \d{2}:\d{2}:\d{2}", m.group(1).strip()), m
    payload = client.get("/api/system-status").json()
    assert re.fullmatch(r"\d{2}-\d{2} \d{2}:\d{2}:\d{2}", payload["generated_at"])


def test_settings_times_local_and_bundled_license(app, client):
    s = app.state.settings
    s.set("p115_check_at", "2026-12-12T00:01:02+00:00")
    s.set("guangya_verified_at", "2026-12-11T16:30:00+00:00")
    s.set("maintenance_last_run", "2026-12-12T01:02:03+00:00")
    html = client.get("/settings").text
    assert f"最近验证 {_local('2026-12-12T00:01:02+00:00')}" in html
    assert f"最近验证 {_local('2026-12-11T16:30:00+00:00')}" in html
    assert f"上次维护：{_local('2026-12-12T01:02:03+00:00')}" in html
    assert "2026-12-12T00:01:02" not in html and "+00:00" not in html
    # bundled 社区授权：绿色徽标，无未激活/复验/解绑
    assert "社区授权已内置 · 永久 · 全功能" in html
    assert "立即复验" not in html and "解绑本机" not in html
    # 授权页已合并进设置卡：旧 URL 重定向，设置页即唯一入口
    resp = client.get("/license", follow_redirects=False)
    assert resp.status_code == 303 and resp.headers["location"] == "/settings#license"
    assert 'href="/license"' not in html


def test_error_toast_longer_and_closable():
    js = (ROOT / "app/static/app.js").read_text(encoding="utf-8")
    assert 'kind === "error" ? 12000 : 4500' in js
    assert 'toast.addEventListener("mouseenter", pause)' in js  # 悬停暂停
    assert '"关闭提示"' in js  # × 关闭按钮


def test_radar_unavailable_channel_hint(app, client):
    s = app.state.settings
    s.set("radar_channels", json.dumps(
        [{"name": "deadchan", "label": "死频道", "enabled": 1}]))
    s.set("radar_dead_channels", json.dumps(
        {"deadchan": date.today().isoformat()}))
    html = client.get("/tesee/radar").text
    assert "不可用" in html and "无公开预览" in html
    assert "今日已跳过扫描" in html


def test_pt_search_empty_states_and_no_duplicate_cta(client):
    html = client.get("/pt/search").text
    assert "尚无可用 PT 站点" in html  # 无站点 + 未搜索不再是空白卡
    assert "站点管理" not in html  # 页签已有「站点设置」，不重复 CTA
    # 渐进搜索：页面秒回外壳，结果走 NDJSON 流；sync=1 为整页回退
    html = client.get("/pt/search", params={"q": "不存在的片"}).text
    assert "没有可用的 PT 站点" in html  # 无站点时不进流式，直接报错
    html = client.get("/pt/search", params={"q": "不存在的片", "sync": "1"}).text
    assert "搜索未返回结果" in html


def test_no_duplicate_new_cta_on_empty_lists(client):
    for path, href in (("/tasks", "/tasks/new"), ("/rapid", "/rapid/new"),
                       ("/clean", "/clean/new"),
                       ("/tesee/subs", "/tesee/subs/new")):
        html = client.get(path).text
        assert html.count(f'href="{href}"') == 1, (path, href)


def test_english_internal_words_localized(app, client):
    from app.mediaserver.panel import LIB_TYPE_LABELS, SCAN_STATUS_LABELS
    assert LIB_TYPE_LABELS["mixed"] == "混合"
    assert SCAN_STATUS_LABELS["idle"] == "空闲"
    panel = (ROOT / "app/templates/media_server_panel.html").read_text(encoding="utf-8")
    assert "{{ lib.lib_type }}" not in panel and "{{ lib.scan_status }}" not in panel
    assert "（{{ t }}）" not in panel
    models.add_log(app.state.db, "WARNING", "web", "一条警告日志")
    html = client.get("/logs").text
    assert "一条警告日志" in html and ">警告<" in html
    assert ">WARNING<" not in html
    # TG 转存记录 guangya -> 光鸭
    app.state.settings.set("tg_link_bot_recent", json.dumps(
        [{"at": "2026-12-12T00:00:00+00:00", "pan": "guangya",
          "status": "ok", "text": "转存一条"}]))
    html = client.get("/settings").text
    assert "光鸭 · 成功 · 转存一条" in html
    assert "guangya · ok" not in html


def test_static_version_bumped():
    for rel in ("app/templates/base.html", "app/static/app.js", "app/static/sw.js"):
        assert "20261214-3" in (ROOT / rel).read_text(encoding="utf-8"), rel
    for rel in ("tests/test_ui_layout.py", "tests/test_mediaserver_ui.py",
                "tests/test_frontend_round3.py", "tests/test_ui_round2.py",
                "tests/test_perf.py"):
        assert "20261214-3" in (ROOT / rel).read_text(encoding="utf-8"), rel
        assert "20261212-3" not in (ROOT / rel).read_text(encoding="utf-8"), rel
