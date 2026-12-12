"""UI 整合：侧边栏分组与状态点、顶部状态栏、移动抽屉、仪表盘整合、品牌扫描扩展。

全部 mock：TestClient + 本地 DB 播种断言 HTML 结构与 CSS 类；
JS 逻辑以静态断言为主（轮询/折叠持久化/抽屉开关的脚本存在性）。
"""

from __future__ import annotations

import json
import re
from datetime import datetime, timedelta, timezone
from pathlib import Path

from starlette.testclient import TestClient

from app.main import create_app

ROOT = Path(__file__).resolve().parents[1]
STATIC_VERSION = "20261212-3"


def _iso(hours_ago: float = 0) -> str:
    return (datetime.now(timezone.utc) - timedelta(hours=hours_ago)).isoformat(
        timespec="seconds")


def _client(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False)
    client = TestClient(app, raise_server_exceptions=False)
    client.__enter__()
    resp = client.post("/setup", data={"username": "admin",
                                       "password": "password123",
                                       "confirm": "password123"},
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    return app, client


def _seed_status_data(app):
    """播种让各组 level 可区分：归档 error、同步 running、追更 warn、播放 warn。"""
    db = app.state.db
    settings = app.state.settings
    db.create_task(name="归档任务", watch_dir="/tmp/w", target_root="/tmp/m",
                   enabled=1, dry_run=1)
    for i in range(3):
        db.add_history(task_id=1, file_name=f"f{i}.mkv", status="failed",
                       title=f"失败片{i}", created=_iso(1))
    sync_id = db.create_sync_task(name="同步", media_dir="/tmp/a",
                                  strm_dir="/tmp/b", enabled=1)
    db.create_sync_run(sync_id)
    db.execute("INSERT INTO tesee_subs (title, enabled, state, created)"
               " VALUES ('追更剧', 1, 'following', ?)", (_iso(5),))
    db.execute("INSERT INTO tesee_transfers (ts, status, share_url, detail)"
               " VALUES (?, 'pending', 'https://example.com/s/1', '待转存片')",
               (_iso(0.2),))
    db.execute("INSERT INTO tesee_checkin_log (site, day, ts, ok, points, total)"
               " VALUES ('hdhaven', '2026-12-08', ?, 1, 5, 312)", (_iso(1),))
    db.execute("INSERT INTO tesee_unlock_log (ts, title, status)"
               " VALUES (?, '解锁剧', 'ok')", (_iso(0.5),))
    db.add_play_record(server_id=1, item_id="1", item_name="电影甲",
                             result="redirect", drive="115", duration_ms=10)
    db.add_play_record(server_id=1, item_id="2", item_name="电影乙",
                             result="failed", drive="guangya", duration_ms=20)
    settings.set_secret("guangya_access_token", "at-1")
    settings.set("guangya_token_expires_at",
                 str(int(datetime.now(timezone.utc).timestamp()) + 3600))


def _anchor(html: str, href: str) -> str:
    match = re.search(rf'<a href="{re.escape(href)}"[^>]*>', html)
    assert match, f"未找到链接 {href}"
    return match.group(0)


# ---------------------------------------------------------------------------
# 侧边栏：分组、状态点、当前页高亮、折叠持久化
# ---------------------------------------------------------------------------

def test_sidebar_groups_and_status_dots(tmp_path):
    app, client = _client(tmp_path)
    _seed_status_data(app)
    html = client.get("/").text
    for group in ("概览", "追更", "归档", "播放", "工具"):
        assert f'<span class="nav-group-label">{group}</span>' in html, group
    # 设置为顶层独立条目，无组头
    assert '<span class="nav-group-label">设置</span>' not in html
    assert 'class="nav-standalone"' in html
    for key in ("overall", "tesee", "archive", "playback", "rapid", "drives"):
        assert f'data-status-group="{key}"' in html, key
    # level -> 点颜色类（归档 3 次失败=error 红；同步 running 蓝；追更待转存=warn 黄）
    assert 'class="dot dot-error" data-status-group="archive"' in html
    assert 'class="dot dot-running" data-status-group="sync"' in html
    assert 'class="dot dot-warn" data-status-group="tesee"' in html
    assert 'class="dot dot-warn" data-status-group="playback"' in html
    # 品牌区与折叠按钮
    assert "Te" in html and 'class="grad">see</span>' in html
    assert 'id="sidebar-collapse"' in html
    assert "tesee-sidebar-collapsed" in html  # 首屏防闪烁内联脚本


def test_sidebar_all_group_pages_linked(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/").text
    for href in ("/", "/mp/discover", "/media", "/tasks", "/history", "/recognize",
                 "/mp/subtitles", "/mp/downloads", "/sync", "/rapid",
                 "/tesee/subs", "/pt/search",
                 "/tesee/transfers", "/tesee/checkins",
                 "/playback/records", "/playback/cache", "/media-server",
                 "/mp/assistant", "/settings"):
        assert f'href="{href}"' in html, href
    for old_href in ("/playback", "/playback/settings", "/accounts", "/tesee/settings",
                     "/mp/settings", "/settings#tg-notify",
                     # 侧边栏瘦身：设置分区锚点只在设置中心页内导航，不再占侧栏
                     # （顶栏网盘状态点 /settings#pan-accounts 是状态深链，保留）
                     "/settings#security", "/settings#media",
                     "/settings#downloader",
                     "/settings#notify", "/settings#playback",
                     "/settings#system", "/settings#media-server",
                     "/tesee/subs/settings"):
        assert f'href="{old_href}"' not in html, old_href


def test_sidebar_current_page_highlight(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/tasks").text
    assert 'class="active"' in _anchor(html, "/tasks")
    assert 'class="active"' not in _anchor(html, "/history")
    # 秒传码子页：侧栏单入口「115 秒传」高亮，页内标签高亮秒传码
    html = client.get("/rapid/codes").text
    assert 'class="active"' in _anchor(html, "/rapid")
    assert 'class="btn btn-sm btn-primary" href="/rapid/codes"' in html
    assert 'class="btn btn-sm btn-primary" href="/rapid"' not in html
    # 播放记录子页：只高亮播放记录
    html = client.get("/playback/records").text
    assert 'class="active"' in _anchor(html, "/playback/records")
    assert 'class="active"' not in _anchor(html, "/playback/cache")
    # 仪表盘：根路径高亮
    html = client.get("/").text
    assert 'class="active"' in _anchor(html, "/")


def test_topbar_breadcrumb(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/tesee/subs").text
    assert '<span class="crumb-group">追更</span>' in html
    assert '<span class="crumb-current">订阅</span>' in html
    html = client.get("/mp/library-scan").text
    assert '<span class="crumb-current">缺集扫描</span>' in html


# ---------------------------------------------------------------------------
# 顶部状态栏：徽标渲染、异常醒目色、轮询脚本
# ---------------------------------------------------------------------------

def test_topbar_badges_render_values(tmp_path):
    app, client = _client(tmp_path)
    _seed_status_data(app)
    html = client.get("/").text
    assert 'class="topbar"' in html
    # 积分资源站积分（签到总积分 312）
    assert 'data-status-bind="tesee.points.value"' in html
    assert re.search(r'tesee\.points\.value"[^>]*>312<', html)
    # 今日播放 2 · 命中率 50%
    assert re.search(r'playback\.today_total">2<', html)
    assert "50%" in html
    # 待处理 >0 时醒目色
    assert "tb-pending is-alert" in html
    assert 'data-pending-badge' in html
    # 网盘小徽标：115 未登录 warn、光鸭已登录 ok、123 未登录 warn
    assert 'class="dot dot-warn" data-drive-dot="p115"' in html
    assert 'class="dot dot-ok" data-drive-dot="guangya"' in html
    assert 'class="dot dot-warn" data-drive-dot="p123"' in html


def test_status_polling_script(tmp_path):
    _app, client = _client(tmp_path)
    js = client.get("/static/app.js").text
    assert '"/api/status"' in js
    assert "30000" in js and "setInterval" in js
    assert "data-status-bind" in js and "data-status-group" in js
    assert "data-drive-dot" in js and "data-pending-badge" in js
    assert "catch" in js  # 失败保留旧值
    # 折叠持久化 + 抽屉开关
    assert "tesee-sidebar-collapsed" in js and "localStorage.setItem" in js
    assert "drawer-open" in js and "drawer-overlay" in js
    assert "Escape" in js and "aria-expanded" in js


# ---------------------------------------------------------------------------
# 移动端（428px）：抽屉结构、精简状态栏、单列卡片、触控与安全区
# ---------------------------------------------------------------------------

def test_mobile_drawer_structure(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/").text
    assert 'id="drawer-toggle"' in html and 'aria-controls="sidebar"' in html
    assert 'id="drawer-overlay"' in html
    assert 'class="drawer-status"' in html  # 抽屉顶部完整状态区
    assert 'class="sidebar" id="sidebar"' in html


def test_mobile_css_rules():
    css = (ROOT / "app" / "static" / "app.css").read_text(encoding="utf-8")
    assert "@media (max-width: 860px)" in css
    assert "translateX(-105%)" in css  # 抽屉滑出
    assert "body.drawer-open .sidebar" in css
    assert "body.drawer-open .drawer-overlay" in css
    assert ".tb-play, .tb-drives { display: none; }" in css  # 精简状态栏
    assert ".menu-btn { display: inline-flex;" in css
    assert ".drawer-status" in css
    assert ".sys-sections { grid-template-columns: 1fr;" in css  # 系统卡分区移动端单列
    assert ".biz-strip { grid-template-columns: repeat(2, 1fr);" in css  # 业务指标条两列
    assert ".sys-section .meter { width: 100%;" in css  # 进度条全宽
    assert "min-height: 44px" in css  # 触控目标
    assert "env(safe-area-inset-top)" in css and "env(safe-area-inset-bottom)" in css
    assert "overflow-x: auto" in css  # 表格横向滚动
    assert "html.sidebar-collapsed .sidebar" in css  # 桌面折叠图标栏
    for level in ("ok", "running", "warn", "error"):
        assert f".dot-{level}" in css


# ---------------------------------------------------------------------------
# 仪表盘去杂：系统单卡、业务指标条、时间线（旧状态总览已移除）
# ---------------------------------------------------------------------------

def test_dashboard_single_system_card_and_biz_strip(tmp_path):
    app, client = _client(tmp_path)
    _seed_status_data(app)
    html = client.get("/").text
    # 系统数据统一到一张卡：单卡标记唯一、六个分区齐全、头部徽标与更新时间
    assert html.count("data-system-single-card") == 1
    assert html.count('class="card system-single drawer"') == 1
    for section in ("host", "storage", "containers", "app"):
        assert f'data-system-section="{section}"' in html, section
    for title in ("主机", "存储", "容器", "Tesee"):
        # 分区标题带小图标（sys-section-icon），标题文本仍在 h3 内
        assert f">{title}</h3>" in html, title
        assert "sys-section-icon" in html
    assert "data-system-overall" in html and "更新于" in html
    assert "data-system-abnormal" in html and "data-system-containers" in html
    assert "全部容器" in html  # 明细收进可展开区
    # 业务概览：五组紧凑指标条 + 快捷链接 chips
    assert "业务概览" in html
    assert html.count('class="biz-item"') == 5
    for title in ("归档", "同步", "115 秒传", "追更", "播放"):
        assert f'<span class="biz-name">{title}</span>' in html, title
    for href in ("/mp/discover", "/mp/subtitles", "/mp/downloads"):
        assert f'href="{href}"' in html, href
    # 层级：系统卡 → 业务概览 → 媒体库海报墙（最近活动已替换）
    assert html.index("当前系统情况") < html.index("业务概览") < html.index("媒体库海报墙")
    assert "最近活动" not in html
    # 三大区块为可折叠抽屉，侧边栏分组亦可折叠
    for drawer in ("system", "biz", "media"):
        assert f'data-drawer="{drawer}"' in html, drawer
    for group in ("overview", "tesee", "archive", "playback", "tools"):
        assert f'data-nav-group="{group}"' in html, group
    assert 'data-nav-group="settings"' not in html  # 设置已改为顶层条目
    assert "nav-group-toggle" in html
    # 旧区块已移除：状态总览、五组大卡、小卡、快捷操作、最近归档
    for gone in ("状态总览", "group-card", "mini-card", "overview-item",
                 "快捷操作", "最近归档"):
        assert gone not in html, gone
    assert "异常" in html  # 系统总体/归档 error 文案


def test_dashboard_poster_wall_caps_at_36(tmp_path):
    app, client = _client(tmp_path)
    _seed_status_data(app)
    db = app.state.db
    lib_id = db.ms_create_library(name="电影", lib_type="movie",
                                  root_paths=["/media/电影"])
    for i in range(40):
        db.execute(
            "INSERT INTO ms_items (library_id, type, name, poster_path, path, added_at) "
            "VALUES (?, 'movie', ?, 'p.jpg', ?, ?)",
            (lib_id, f"海报片{i}", f"/media/电影/{i}.strm", f"2026-12-10T00:{i:02d}:00"))
    html = client.get("/").text
    assert len(re.findall(r'class="media-card"', html)) == 36
    assert "海报片39" in html  # 最新入库优先
    assert "poster-wall-grid" in html  # 横向双排滑动容器


def test_dashboard_poster_wall_rendering(tmp_path):
    app, client = _client(tmp_path)
    _seed_status_data(app)
    db = app.state.db
    lib_id = db.ms_create_library(name="电影", lib_type="movie",
                                  root_paths=["/media/电影"])
    db.execute(
        "INSERT INTO ms_items (library_id, type, name, year, poster_path, path, added_at) "
        "VALUES (?, 'movie', '海报墙电影', 2026, 'p.jpg', '/media/电影/a.strm', '2026-12-10T00:00:00')",
        (lib_id,))
    html = client.get("/").text
    assert "媒体库海报墙" in html
    assert "海报墙电影" in html
    assert "/media/api/items/" in html and "/image/Primary" in html
    assert 'href="/media"' in html and 'href="/media-server"' in html
    assert "最近活动" not in html


# ---------------------------------------------------------------------------
# 品牌统一：去标签扫描全部模板/静态资源 + 渲染页可见文案 + 版本号
# ---------------------------------------------------------------------------

def _visible_text(html: str) -> str:
    text = re.sub(r"<script.*?</script>", " ", html, flags=re.S | re.I)
    text = re.sub(r"<style.*?</style>", " ", text, flags=re.S | re.I)
    text = re.sub(r"<[^>]+>", "", text)
    return re.sub(r"\s+", "", text).lower()


def test_brand_scan_all_templates_and_static_tag_stripped():
    offenders: list[str] = []
    for base in (ROOT / "app" / "templates", ROOT / "app" / "static"):
        for path in sorted(base.rglob("*")):
            if not path.is_file():
                continue
            try:
                text = path.read_text(encoding="utf-8", errors="strict")
            except (UnicodeDecodeError, ValueError):
                continue
            visible = _visible_text(text)
            for legacy in ("my" + "media", "myre" + "dia"):
                if legacy in visible:
                    offenders.append(f"{path.relative_to(ROOT)}: {legacy}")
    assert offenders == [], f"去标签后仍含旧品牌：{offenders}"


def test_brand_rendered_pages_only_tesee(tmp_path):
    app, client = _client(tmp_path)
    _seed_status_data(app)
    pages = ("/", "/tasks", "/tesee/subs", "/playback/records", "/mp/discover",
             "/mp/assistant", "/accounts", "/settings", "/rapid/codes")
    for page in pages:
        html = client.get(page).text
        title = re.search(r"<title>(.*?)</title>", html, re.S)
        assert title and "Tesee" in title.group(1), page
        visible = _visible_text(html)
        assert "my" + "media" not in visible and "myre" + "dia" not in visible, page
    # 登录页独立品牌（登出后访问）
    client.post("/logout", follow_redirects=False)
    login = client.get("/login").text
    assert "<title>登录 · Tesee</title>" in login
    assert 'class="auth-word">Te<span class="grad">see</span>' in login
    assert "my" + "media" not in _visible_text(login)


def test_brand_manifest_and_static_version():
    manifest = json.loads(
        (ROOT / "app" / "static" / "manifest.webmanifest").read_text(encoding="utf-8"))
    assert manifest["name"] == "Tesee"
    assert manifest["short_name"] == "Tesee"
    for name in ("base.html", "login.html", "setup.html"):
        text = (ROOT / "app" / "templates" / name).read_text(encoding="utf-8")
        assert f"app.css?v={STATIC_VERSION}" in text, name
        assert 'apple-mobile-web-app-title" content="Tesee"' in text, name
    base = (ROOT / "app" / "templates" / "base.html").read_text(encoding="utf-8")
    assert f"app.js?v={STATIC_VERSION}" in base


# ---------------------------------------------------------------------------
# 移动端卡片式表格：data-label 齐全、CSS 卡片规则、路径断行、操作区触控
# ---------------------------------------------------------------------------

def test_mobile_table_card_css_rules():
    css = (ROOT / "app" / "static" / "app.css").read_text(encoding="utf-8")
    mobile = css[css.index("@media (max-width: 860px)"):]
    # 卡片式：行变块、表头视觉隐藏、标签由 data-label 生成
    assert ".table tbody tr {" in mobile and "display: block" in mobile
    assert "content: attr(data-label)" in mobile
    assert ".table thead { position: absolute" in mobile
    assert ".table-wrap { overflow: visible; }" in mobile
    # 路径完整显示：取消省略截断 + 任意断行
    assert "word-break: break-all" in mobile
    assert "text-overflow: clip" in mobile
    assert ".nowrap { white-space: normal; }" in mobile
    # 操作区横排 + 触控 ≥44px
    assert '.table td[data-label="操作"]' in mobile
    assert "flex-direction: row; flex-wrap: wrap" in mobile
    # 其他溢出修复
    assert ".detail-head .kv { min-width: 0" in mobile
    assert "pre { white-space: pre-wrap" in mobile
    # 桌面端表格保持原样（横向滚动容器 + 常规表格布局在移动媒体查询之外）
    desktop = css[:css.index("@media (max-width: 860px)")]
    assert ".table-wrap { overflow-x: auto" in desktop
    assert "border-collapse: collapse" in desktop
    assert "attr(data-label)" not in desktop


def test_all_template_table_cells_have_data_labels():
    """全部模板：每个 tbody td 的 data-label 与对应 th 文案一致（空表头=海报列）。"""
    templates = ROOT / "app" / "templates"
    checked = 0
    for path in sorted(templates.glob("*.html")):
        text = path.read_text(encoding="utf-8")
        for block in re.findall(r"<table\b[^>]*>.*?</table>", text, re.S):
            heads = [re.sub(r"<[^>]+>", "", h).strip()
                     for h in re.findall(r"<th\b[^>]*>(.*?)</th>", block, re.S)]
            assert heads, f"{path.name}: 表格缺表头"
            body = re.search(r"<tbody>(.*?)</tbody>", block, re.S)
            assert body, f"{path.name}: 表格缺 tbody"
            for row in re.findall(r"<tr\b[^>]*>(.*?)</tr>", body.group(1), re.S):
                tags = re.findall(r"<td\b[^>]*>", row)
                assert len(tags) == len(heads), (
                    f"{path.name}: td 数 {len(tags)} != th 数 {len(heads)}")
                for tag, head in zip(tags, heads):
                    match = re.search(r'data-label="([^"]*)"', tag)
                    assert match, f"{path.name}: td 缺 data-label: {tag}"
                    expected = head if head else "海报"
                    assert match.group(1) == expected, (
                        f"{path.name}: data-label={match.group(1)!r} != {expected!r}")
                    checked += 1
    # 发现页已改为海报卡片网格，不再贡献 6 个表格单元格；
    # 同步/归档/秒传/清理四个任务列表页已改为紧凑任务卡，不再贡献 30 个表格单元格；
    # 追更全部子页（订阅/详情/解锁/转存/签到/雷达）已改为紧凑记录卡，不再贡献 72 个表格单元格。
    # 2026-12-11 设置整合：媒体库/用户/API Key 表格随管理块迁到媒体面板
    # （库改为卡片表单，不再贡献表格单元格），阈值相应下调
    # 2026-12-12 媒体面板播放活动改紧凑记录卡，不再贡献 5 个表格单元格
    assert checked >= 76, checked
    discover = (templates / "mp_discover.html").read_text(encoding="utf-8")
    assert "<table" not in discover and "data-discover-grid" in discover


def test_mobile_tasks_page_card_structure(tmp_path):
    """归档任务页：紧凑任务卡结构（卡头+pill、路径行、操作行），不再用表格转卡片。"""
    app, client = _client(tmp_path)
    long_path = "/CloudNAS/光鸭云盘/来自：分享/很长的目录名/Season 1/沧元图.S01E107.2160p.WEB-DL.H.265.mkv"
    app.state.db.create_task(name="GY", watch_dir=long_path,
                             target_root="/CloudNAS/光鸭云盘/media",
                             enabled=1, dry_run=1)
    mobile_ua = {"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) "
                               "AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"}
    html = client.get("/tasks", headers=mobile_ua).text
    assert 'class="task-card"' in html and 'class="task-card-head"' in html
    assert 'class="pill pill-ok">启用' in html
    assert 'class="pill pill-warn">演练' in html
    assert 'class="task-path"' in html and long_path in html  # 路径在 title 与文本中完整保留
    assert 'class="task-actions"' in html and "立即扫描" in html
    assert "btn-danger-ghost" in html  # 删除弱化为小号幽灵按钮
    assert 'class="table"' not in html and "badge-ok" not in html
    assert "app.css?v=" + STATIC_VERSION in html


def test_sync_tasks_page_compact_card(tmp_path):
    """STRM 同步任务页：紧凑卡、pill 徽标、未运行无孤立「—」占位、删除弱化。"""
    app, client = _client(tmp_path)
    app.state.db.create_sync_task(name="115open", media_dir="/CloudNAS/115open/媒体",
                                  strm_dir="/media/115open", enabled=1, dry_run=1)
    html = client.get("/sync").text
    assert 'class="task-list"' in html and 'class="task-card"' in html
    assert 'class="pill pill-ok">启用' in html
    assert 'class="pill pill-warn">演练' in html
    assert "定时：手动" in html
    assert "上次运行：未运行" in html
    assert "上次运行：—" not in html and '<div class="nowrap">—</div>' not in html  # 任务卡内无孤立占位行
    assert "立即同步" in html and "运行记录" in html
    assert 'class="task-delete"' in html and "btn-danger-ghost" in html
    assert 'class="table"' not in html


def test_task_card_css_pill_rules():
    """紧凑任务卡 CSS：pill 通用类双主题变量、路径单行截断、操作触控 ≥44px。"""
    css = (ROOT / "app" / "static" / "app.css").read_text(encoding="utf-8")
    for cls in (".pill {", ".pill-ok", ".pill-warn", ".pill-info", ".pill-muted", ".pill-err"):
        assert cls in css, cls
    assert ".task-card {" in css and ".task-path {" in css
    assert "text-overflow: ellipsis" in css[css.index(".task-path {"):]
    assert ".task-actions .btn { min-height: 44px" in css
    assert ".task-actions .task-delete { margin-left: auto; }" in css
    # 移动端表格内徽标不再被 flex 拉满整行
    mobile = css[css.index("@media (max-width: 860px)"):]
    assert ".table td .badge, .table td .pill { align-self: flex-start; }" in mobile
    # 双主题均定义 pill 用到的变量
    for var in ("--ok-bg", "--warn-bg", "--info-bg", "--muted-bg", "--err-bg"):
        assert css.count(var + ":") >= 2, var


def test_mobile_table_js_label_fallback(tmp_path):
    _app, client = _client(tmp_path)
    js = client.get("/static/app.js").text
    assert 'querySelectorAll("table.table")' in js
    assert 'setAttribute("data-label"' in js
    assert "thead th" in js
