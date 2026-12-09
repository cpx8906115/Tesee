"""UI 第二轮优化：骨架屏、toast、分页（50/页）、海报懒加载、表单体验、无障碍、PWA。

全部 mock：TestClient + 本地 DB 播种断言 HTML/JS/CSS 结构；分页用 >50 条记录
断言第 2 页内容与导航，移动端卡片兼容以结构 + CSS 断言覆盖。
"""

from __future__ import annotations

import json
import re
from datetime import datetime, timedelta, timezone
from pathlib import Path

from starlette.testclient import TestClient

from app.main import create_app

ROOT = Path(__file__).resolve().parents[1]
TEMPLATES = ROOT / "app" / "templates"
STATIC = ROOT / "app" / "static"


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


def _css() -> str:
    return (STATIC / "app.css").read_text(encoding="utf-8")


def _js() -> str:
    return (STATIC / "app.js").read_text(encoding="utf-8")


# ---------------------------------------------------------------------------
# 分页：归档历史 / 播放记录 / 解锁台账（每页 50，?page=，导航含总页数）
# ---------------------------------------------------------------------------

def test_history_pagination_page2_and_nav(tmp_path):
    app, client = _client(tmp_path)
    db = app.state.db
    db.create_task(name="归档任务", watch_dir="/tmp/w", target_root="/tmp/m",
                   enabled=1, dry_run=1)
    for i in range(1, 121):
        db.add_history(task_id=1, file_name=f"f{i:03d}.mkv", status="success",
                       title=f"历史片{i:03d}", created=_iso(1))
    page1 = client.get("/history").text
    assert page1.count('data-label="文件"') == 50
    assert "历史片120" in page1 and "历史片071" in page1
    assert "历史片070" not in page1
    assert "第 1 / 3 页" in page1 and "共 120 条" in page1
    assert 'href="/history?page=2"' in page1 and "下一页" in page1
    assert 'data-pager' in page1
    page2 = client.get("/history?page=2").text
    assert page2.count('data-label="文件"') == 50
    assert "历史片070" in page2 and "历史片021" in page2
    assert "历史片120" not in page2 and "历史片020" not in page2
    assert "第 2 / 3 页" in page2
    assert 'href="/history?page=1"' in page2 and "上一页" in page2
    assert 'href="/history?page=3"' in page2
    assert 'aria-current="page">2<' in page2
    page3 = client.get("/history?page=3").text
    assert page3.count('data-label="文件"') == 20
    assert "历史片001" in page3
    # 越界页码钳制到最后一页
    clamped = client.get("/history?page=999").text
    assert "第 3 / 3 页" in clamped and "历史片001" in clamped


def test_play_records_pagination_with_result_filter(tmp_path):
    app, client = _client(tmp_path)
    db = app.state.db
    for i in range(1, 61):
        db.add_redia_play_record(server_id=1, item_id=str(i),
                                 item_name=f"播放片{i:03d}", result="redirect",
                                 drive="115", duration_ms=10)
    for i in range(61, 64):
        db.add_redia_play_record(server_id=1, item_id=str(i),
                                 item_name=f"失败片{i}", result="failed",
                                 drive="115", duration_ms=10)
    page1 = client.get("/playback/records").text
    assert page1.count('data-label="条目"') == 50
    assert "共 63 条" in page1 and "第 1 / 2 页" in page1
    page2 = client.get("/playback/records?page=2").text
    assert page2.count('data-label="条目"') == 13
    assert "播放片001" in page2
    # result 过滤下分页：导航链接保留过滤参数
    filtered = client.get("/playback/records?result=redirect&page=2").text
    assert "播放片010" in filtered and "播放片001" in filtered
    assert "失败片61" not in filtered
    assert "共 60 条" in filtered and "第 2 / 2 页" in filtered
    assert "result=redirect&amp;page=1" in filtered or "result=redirect&page=1" in filtered


def test_unlocks_pagination_page2(tmp_path):
    app, client = _client(tmp_path)
    db = app.state.db
    for i in range(1, 61):
        db.execute(
            "INSERT INTO tesee_unlock_log (ts, title, status) VALUES (?, ?, 'ok')",
            (_iso(1), f"解锁片{i:03d}"))
    page1 = client.get("/tesee/unlocks").text
    assert page1.count('record-card') == 50
    assert "解锁片060" in page1 and "解锁片010" not in page1
    assert "共 60 条" in page1 and "第 1 / 2 页" in page1
    page2 = client.get("/tesee/unlocks?page=2").text
    assert page2.count('record-card') == 10
    assert "解锁片010" in page2 and "解锁片001" in page2
    assert "第 2 / 2 页" in page2
    assert 'href="/tesee/unlocks?page=1"' in page2


def test_db_pagination_query_methods(tmp_path):
    app, _client_obj = _client(tmp_path)
    db = app.state.db
    db.create_task(name="t", watch_dir="/tmp/w", target_root="/tmp/m",
                   enabled=1, dry_run=1)
    for i in range(1, 8):
        db.add_history(task_id=1, file_name=f"f{i}.mkv", status="success",
                       title=f"片{i}", created=_iso(1))
        db.add_redia_play_record(server_id=1, item_id=str(i),
                                 item_name=f"播{i}", result="redirect",
                                 drive="115", duration_ms=1)
        db.execute(
            "INSERT INTO tesee_unlock_log (ts, title, status) VALUES (?, ?, 'ok')",
            (_iso(1), f"解{i}"))
    assert db.count_history() == 7
    assert [r["title"] for r in db.list_history(limit=3, offset=3)] == ["片4", "片3", "片2"]
    assert db.count_redia_play_records() == 7
    assert db.count_redia_play_records(result="failed") == 0
    assert [r["item_name"] for r in
            db.list_redia_play_records(limit=2, offset=5)] == ["播2", "播1"]
    assert db.count_tesee_unlock_logs() == 7
    assert [r["title"] for r in db.list_tesee_unlock_logs(limit=3, offset=4)] == ["解3", "解2", "解1"]


def test_pager_mobile_card_compat_structure(tmp_path):
    """移动端卡片布局下分页不破版：卡片 td 标签齐全 + 分页触控/换行 CSS。"""
    app, client = _client(tmp_path)
    db = app.state.db
    db.create_task(name="t", watch_dir="/tmp/w", target_root="/tmp/m",
                   enabled=1, dry_run=1)
    for i in range(1, 61):
        db.add_history(task_id=1, file_name=f"f{i}.mkv", status="success",
                       title=f"片{i}", created=_iso(1))
    mobile_ua = {"User-Agent": "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) "
                               "AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"}
    html = client.get("/history?page=2", headers=mobile_ua).text
    assert 'data-pager' in html and 'aria-label="分页"' in html
    for label in ("时间", "文件", "识别标题", "状态", "操作"):
        assert f'data-label="{label}"' in html, label
    css = _css()
    mobile = css[css.index("@media (max-width: 860px)"):]
    assert ".pager-btn { min-height: 44px" in mobile
    assert ".pager-num { min-width: 44px; min-height: 44px; }" in mobile
    assert ".pager-pages { order: 3; flex-basis: 100%" in mobile  # 页码整行居中不挤压
    assert ".pager { gap: 6px; }" in mobile


# ---------------------------------------------------------------------------
# Toast 组件与服务端 flash 注入
# ---------------------------------------------------------------------------

def test_toast_component_and_flash_injection(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/tasks?msg=任务已启用").text
    assert 'id="toast-root"' in html and 'aria-live="polite"' in html
    assert 'data-flash data-flash-type="success" data-flash-message="任务已启用"' in html
    html_err = client.get("/tasks?err=扫描失败").text
    assert 'data-flash data-flash-type="error" data-flash-message="扫描失败"' in html_err
    js = _js()
    assert "window.teseeToast = teseeToast" in js
    assert 'querySelectorAll("[data-flash]")' in js
    assert 'data-flash-message' in js and "is-toasted" in js
    assert 'setAttribute("aria-label", "关闭提示")' in js
    assert "toast-success" in js and "toast-error" in js and "toast-info" in js
    css = _css()
    assert ".toast-root" in css and ".toast-success" in css and ".toast-error" in css
    assert ".flash[data-flash].is-toasted { display: none; }" in css
    # 任务启停等 POST 结果经重定向 msg/err 进入同一 toast 通道
    resp = client.post("/tasks", data={"name": "T1", "watch_dir": "/tmp/w",
                                       "target_root": "/tmp/m"},
                       follow_redirects=False)
    assert resp.status_code == 303
    landed = client.get(resp.headers["location"]).text
    assert 'data-flash-type="success"' in landed and "已创建" in landed


def test_login_flash_uses_toast_channel(tmp_path):
    _app, client = _client(tmp_path)
    client.post("/logout", follow_redirects=False)
    resp = client.post("/login", data={"username": "admin", "password": "wrong-pass"},
                       follow_redirects=False)
    assert 'data-flash data-flash-type="error"' in resp.text
    assert 'id="toast-root"' in resp.text and "/static/app.js?v=" in resp.text


# ---------------------------------------------------------------------------
# 骨架屏与按钮防重复
# ---------------------------------------------------------------------------

def test_skeleton_structures_present(tmp_path):
    _app, client = _client(tmp_path)
    dash = client.get("/").text
    assert 'data-skeleton="dashboard-system"' in dash
    assert 'data-skeleton="dashboard-biz"' in dash
    assert 'data-skeleton-wait="system"' in dash
    assert dash.count("data-skeleton-host") >= 2
    assert 'data-skeleton-content' in dash
    for path in ("/history", "/playback/records", "/tesee/unlocks", "/mp/discover"):
        html = client.get(path).text
        assert "data-skeleton-host" in html, path
        assert "data-skeleton=" in html, path
        assert "skeleton-row" in html or "skeleton-poster" in html, path
    js = _js()
    assert "markSkeletonReady" in js and "markSystemSkeletonReady" in js
    assert "readyStaticSkeletons" in js and "skeleton-pending" in js
    css = _css()
    assert "html.js [data-skeleton-host]:not(.is-ready) .skeleton-block" in css
    assert ".skeleton-poster" in css and ".skeleton-card" in css


def test_submit_loading_anti_double_click():
    js = _js()
    assert 'form.dataset.submitting === "1"' in js
    assert "is-loading" in js and "is-submitting" in js
    assert "SUBMIT_RESTORE_MS" in js and "15000" in js
    assert "setButtonLoading" in js
    assert 'form.classList.contains("js-scan")' in js and "处理中…" in js
    assert "data-no-loading" in js
    css = _css()
    assert ".btn.is-loading" in css and "@keyframes btn-spin" in css
    assert "pointer-events: none" in css


# ---------------------------------------------------------------------------
# 海报懒加载与表单体验
# ---------------------------------------------------------------------------

def test_poster_images_lazy_with_reserved_space():
    offenders = []
    for path in sorted(TEMPLATES.glob("*.html")):
        text = path.read_text(encoding="utf-8")
        for tag in re.findall(r"<img\b[^>]*>", text):
            # 首行/主图海报可 eager + fetchpriority=high，其余必须 lazy
            if "poster" in tag and 'loading="lazy"' not in tag and 'fetchpriority="high"' not in tag:
                offenders.append(f"{path.name}: {tag[:80]}")
            if "poster" in tag and "width=" not in tag:
                offenders.append(f"{path.name} 缺尺寸预留: {tag[:80]}")
    assert offenders == [], offenders
    css = _css()
    # aspect-ratio 已并入 .poster/.poster-lg 主定义（第四轮去重）
    assert ".poster {" in css and "aspect-ratio: 2 / 3; background: var(--muted-bg); }" in css
    assert ".poster-lg {" in css and css.count("aspect-ratio: 2 / 3") >= 2
    assert ".poster-empty" in css


def test_form_utils_and_password_toggle(tmp_path):
    _app, client = _client(tmp_path)
    js = _js()
    assert "window.teseeFormUtils" in js
    for fn in ("validateField", "validateForm", "markInvalid", "clearInvalid",
               "togglePassword", "initPasswordToggles", "setButtonLoading"):
        assert fn in js, fn
    assert "data-password-toggle" in js and "显示密码" in js and "隐藏密码" in js
    assert "field-error" in js and "aria-invalid" in js
    assert "form.noValidate = true" in js  # JS 兜底校验接管原生气泡
    css = _css()
    assert ".password-toggle" in css and ".field-error" in css
    assert ".is-invalid" in css
    # 登录页：label for/id 关联 + 密码框可切换（JS 按 type=password 自动注入按钮）
    client.post("/logout", follow_redirects=False)
    login = client.get("/login").text
    assert 'for="login-username"' in login and 'id="login-username"' in login
    assert 'for="login-password"' in login and 'id="login-password"' in login
    assert 'type="password"' in login and "required" in login


def test_labels_associated_on_non_settings_templates():
    """非设置页模板：每个可见控件须被 label 包裹、或有 label[for=id]、或 aria-label。"""
    offenders = []
    for path in sorted(TEMPLATES.glob("*.html")):
        if path.name.startswith("settings"):
            continue
        text = path.read_text(encoding="utf-8")
        label_fors = set(re.findall(r'<label\b[^>]*\bfor="([^"]+)"', text))
        wrapped = "".join(re.findall(r"<label\b[^>]*>(.*?)</label>", text, re.S))
        for tag in re.findall(r"<(?:input|select|textarea)\b[^>]*>", text):
            if 'type="hidden"' in tag:
                continue
            if tag in wrapped or "aria-label=" in tag:
                continue
            id_match = re.search(r'\bid="([^"]+)"', tag)
            if id_match and id_match.group(1) in label_fors:
                continue
            offenders.append(f"{path.name}: {tag[:90]}")
    assert offenders == [], offenders


# ---------------------------------------------------------------------------
# 键盘与无障碍
# ---------------------------------------------------------------------------

def test_focus_visible_and_aria_structure(tmp_path):
    css = _css()
    assert ":focus-visible" in css
    for sel in ("a:focus-visible", "button:focus-visible", ".btn:focus-visible",
                ".icon-btn:focus-visible", ".pager-num:focus-visible",
                ".form input:focus-visible"):
        assert sel in css, sel
    assert "outline: 2px solid var(--accent-2)" in css
    js = _js()
    assert 'e.key === "Escape"' in js and "setDrawer(false)" in js  # Esc 关闭抽屉
    assert 'aria-expanded' in js and "关闭导航菜单" in js
    _app, client = _client(tmp_path)
    html = client.get("/").text
    # 图标按钮均有 aria-label
    for btn_id in ("sidebar-collapse", "drawer-toggle"):
        tag = re.search(rf'<button[^>]*id="{btn_id}"[^>]*>', html)
        assert tag and "aria-label=" in tag.group(0), btn_id
    # 分页当前页 aria-current（无分页数据时以模板结构断言兜底）
    pager = (TEMPLATES / "_pager.html").read_text(encoding="utf-8")
    assert 'aria-current="page"' in pager and 'aria-label="分页"' in pager


# ---------------------------------------------------------------------------
# PWA：service worker / 离线页 / manifest
# ---------------------------------------------------------------------------

def test_service_worker_route_and_registration(tmp_path):
    _app, client = _client(tmp_path)
    resp = client.get("/sw.js")
    assert resp.status_code == 200
    assert resp.headers.get("service-worker-allowed") == "/"
    assert "no-cache" in resp.headers.get("cache-control", "")
    sw = resp.text
    assert "SW_VERSION" in sw and "tesee-static-" in sw
    assert 'url.pathname.startsWith("/static/")' in sw  # 静态 cache-first 分支
    assert "caches.match(request)" in sw
    assert 'request.mode === "navigate"' in sw  # 页面 network-first
    assert "/static/offline.html" in sw
    assert 'request.method !== "GET"' in sw
    assert 'startsWith("/api/")' in sw
    js = _js()
    assert 'navigator.serviceWorker.register("/sw.js?v=" + SW_VERSION' in js
    assert '{ scope: "/" }' in js
    assert 'var SW_VERSION = "20261209-2"' in js  # 占位常量与静态版本同源
    assert 'const SW_VERSION = "20261209-2"' in sw


def test_offline_page_and_manifest(tmp_path):
    _app, client = _client(tmp_path)
    resp = client.get("/static/offline.html")
    assert resp.status_code == 200
    assert "离线" in resp.text and "重新连接" in resp.text
    manifest = json.loads((STATIC / "manifest.webmanifest").read_text(encoding="utf-8"))
    assert manifest["name"] == "Tesee" and manifest["short_name"] == "Tesee"
    assert manifest["start_url"] == "/" and manifest["scope"] == "/"
    assert manifest["display"] == "standalone"
    assert manifest["theme_color"] and manifest["background_color"]
    assert manifest["lang"] == "zh-CN" and manifest["id"] == "/"
    sizes = {icon["sizes"] for icon in manifest["icons"]}
    assert sizes == {"any"}  # 公开版使用 SVG 图标（快照推送仅支持文本文件）
    assert all(icon["src"].endswith(".svg") for icon in manifest["icons"])
    assert any("maskable" in icon.get("purpose", "") for icon in manifest["icons"])
