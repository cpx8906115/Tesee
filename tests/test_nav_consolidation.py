"""导航整合测试（2026-12-12）：侧栏 5 组+设置顶层条目、去重复页内标签、115 秒传单入口+页内标签。"""
from __future__ import annotations

import re
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app

PASSWORD = "test-password-123"
TEMPLATES = Path(__file__).resolve().parents[1] / "app" / "templates"


@pytest.fixture()
def client(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    with TestClient(app) as c:
        resp = c.post("/setup", data={
            "username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


def _sidebar(html: str) -> str:
    start = html.index('<nav class="nav">')
    end = html.index("</nav>", start)
    return html[start:end]


def _group_labels(html: str, gid: str) -> list[str]:
    start = html.index(f'id="nav-items-{gid}"')
    end = html.index("</div>", html.index("</a>", start))
    # 取到该组最后一个 </a> 为止
    rest = html[start + 10:]
    ends = [i for i in (rest.find('data-nav-group="'),
                        rest.find('nav-standalone')) if i >= 0]
    block = html[start:start + 10 + min(ends)] if ends else html[start:]
    return re.findall(r'<span class="nav-label">([^<]+)</span>', block)


def test_sidebar_five_groups_and_items(client):
    html = client.get("/").text
    sidebar = _sidebar(html)
    groups = re.findall(r'data-nav-group="([^"]+)"', sidebar)
    assert groups == ["overview", "tesee", "archive", "playback", "tools"]
    labels = re.findall(r'<span class="nav-group-label">([^<]+)</span>', sidebar)
    assert labels == ["概览", "追更", "归档", "播放", "工具"]
    assert _group_labels(sidebar, "overview") == ["仪表盘", "发现", "媒体库"]
    assert _group_labels(sidebar, "tesee") == ["订阅", "PT", "签到", "记录"]
    assert _group_labels(sidebar, "archive") == [
        "归档任务", "历史", "下载", "字幕补全", "识别测试"]
    assert _group_labels(sidebar, "playback") == ["播放记录", "直链缓存", "媒体服务端"]
    assert _group_labels(sidebar, "tools") == ["STRM 同步", "115 秒传", "助手", "全局日志"]
    # 设置为顶层独立条目：无组头/折叠，位于工具组之后
    assert 'data-nav-group="settings"' not in sidebar
    assert 'id="nav-items-settings"' not in sidebar
    m = re.search(r'<a href="/settings"[^>]*class="nav-standalone[^"]*"', sidebar)
    assert m, sidebar[-800:]
    assert sidebar.index('data-nav-group="tools"') < m.start()
    assert '<span class="nav-label">设置</span>' in sidebar[m.start():]
    # 115 四页侧栏只留单入口
    for gone in ('href="/p115"', 'href="/rapid/codes"', 'href="/clean"'):
        assert gone not in sidebar
    assert sidebar.count('href="/rapid"') == 1


@pytest.mark.parametrize("path", [
    "/mp/subtitles", "/mp/downloads", "/mp/assistant",
    "/playback/records", "/playback/cache",
])
def test_no_duplicate_tab_bars(client, path):
    page = client.get(path)
    assert page.status_code == 200, path
    # mp_nav / playback_nav 的标签链接不再出现（页面自身功能按钮除外：
    # 字幕页「去设置修改字幕配置」、播放记录结果筛选）
    for frag in ('btn-sm" href="/mp/discover">发现</a>',
                 'btn-sm" href="/mp/assistant">助手</a>',
                 'btn-sm" href="/settings#media">设置</a>',
                 'btn-sm" href="/playback/records">播放记录</a>',
                 'btn-sm" href="/playback/cache">直链缓存</a>',
                 'btn-sm" href="/settings#playback">播放设置</a>'):
        assert frag not in page.text, (path, frag)


def test_duplicate_partials_deleted():
    assert not (TEMPLATES / "mp_nav.html").exists()
    assert not (TEMPLATES / "playback_nav.html").exists()
    assert (TEMPLATES / "rapid_tabs.html").exists()


@pytest.mark.parametrize("path,active", [
    ("/rapid", "/rapid"),
    ("/rapid/codes", "/rapid/codes"),
    ("/clean", "/clean"),
    ("/p115", "/p115"),
])
def test_rapid_pages_tabs_interlink(client, path, active):
    page = client.get(path)
    assert page.status_code == 200, path
    for href in ("/rapid", "/rapid/codes", "/clean", "/p115"):
        assert f'href="{href}"' in page.text, (path, href)
    assert f'class="btn btn-sm btn-primary" href="{active}"' in page.text
    # 侧栏单入口在四页均高亮
    sidebar = _sidebar(page.text)
    m = re.search(r'<a href="/rapid"[^>]*>', sidebar)
    assert m and 'class="active"' in m.group(0)


def test_function_tabs_kept(client):
    page = client.get("/tesee/subs")
    for label in ("订阅", "规则", "缺集扫描", "雷达", "追更设置"):
        assert f">{label}</a>" in page.text
    page = client.get("/pt/search")
    for label in ("搜索", "订阅", "站点设置"):
        assert f">{label}</a>" in page.text
    page = client.get("/tesee/transfers")
    for label in ("转存", "解锁记录"):
        assert f">{label}</a>" in page.text


def test_settings_sections_still_reachable(client):
    # mp_nav/playback_nav 深链消失后，设置页锚点条仍可达媒体/播放区块
    page = client.get("/settings")
    assert page.status_code == 200
    assert 'id="media"' in page.text
    assert 'id="playback"' in page.text
    assert 'href="#group-media"' in page.text
    # 设置条目在设置页高亮，面包屑不显示组名（无「设置 / 设置」）
    sidebar = _sidebar(page.text)
    m = re.search(r'<a href="/settings"[^>]*>', sidebar)
    assert m and "nav-standalone active" in m.group(0)
    crumb = re.search(r'<nav class="breadcrumb".*?</nav>', page.text, re.S)
    assert crumb and "crumb-group" not in crumb.group(0)
    assert '<span class="crumb-current">设置</span>' in crumb.group(0)
