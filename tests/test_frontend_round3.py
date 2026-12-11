"""第三轮前端优化：双主题、全局搜索、快捷键、版本号、CI 与双语文档。

全部 mock：静态断言（CSS/JS/模板/YAML/Markdown 结构）+ TestClient 渲染断言，
不联网、不依赖后端 /api/search 是否已落地（前端按契约容错，端点由后端组提供）。
"""

from __future__ import annotations

import re
from pathlib import Path

from starlette.testclient import TestClient

from app import __version__
from app.main import create_app

ROOT = Path(__file__).resolve().parents[1]
STATIC = ROOT / "app" / "static"
TEMPLATES = ROOT / "app" / "templates"
STATIC_VERSION = "20261211-10"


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


def _var_block(css: str, selector: str) -> dict[str, str]:
    match = re.search(re.escape(selector) + r"\s*\{(.*?)\n\}", css, re.S)
    assert match, f"未找到变量块 {selector}"
    pairs = re.findall(r"(--[a-z0-9-]+)\s*:\s*([^;]+);", match.group(1))
    return {name: value.strip() for name, value in pairs}


# ---------------------------------------------------------------------------
# 主题：双变量集键名一致、关键选择器无硬编码颜色、切换与防闪烁结构
# ---------------------------------------------------------------------------

def test_theme_variable_sets_have_identical_keys():
    css = _css()
    dark = _var_block(css, ":root")
    light = _var_block(css, 'html[data-theme="light"]')
    assert set(dark) == set(light), (
        f"深浅变量键不一致：仅深色 {set(dark) - set(light)}，"
        f"仅浅色 {set(light) - set(dark)}")
    # 卡片/表格/表单/侧边栏/状态栏/骨架/toast/搜索依赖的关键变量齐全
    for key in ("--bg", "--card", "--card-2", "--text", "--muted", "--border",
                "--border-2", "--accent", "--input-bg", "--sidebar-bg",
                "--topbar-bg", "--muted-bg", "--ok-bg", "--err-bg",
                "--warn-bg", "--search-bg", "--search-dropdown-bg",
                "--shadow", "--shadow-lg"):
        assert key in dark and key in light, key
    # 浅色确为浅色：背景/卡片/文字与深色不同
    for key in ("--bg", "--card", "--text", "--sidebar-bg", "--topbar-bg"):
        assert dark[key] != light[key], key
    assert "color-scheme: dark" in css and "color-scheme: light" in css


def test_key_selectors_have_no_hardcoded_colors():
    css = _css()
    body = re.sub(r"/\*.*?\*/", "", css, flags=re.S)
    body = re.sub(r":root\s*\{.*?\n\}", "", body, flags=re.S)
    body = re.sub(r'html\[data-theme="light"\]\s*\{.*?\n\}', "", body, flags=re.S)
    # 变量块之外不应再出现十六进制 / rgb(a) 硬编码颜色
    offenders = re.findall(r"#[0-9a-fA-F]{3,8}\b|rgba?\(", body)
    assert offenders == [], f"变量块外仍有硬编码颜色：{offenders[:10]}"
    # 抽查关键选择器均经变量取色
    for selector in (".card {", ".table th", ".btn-primary {", ".sidebar {",
                     ".topbar {", ".toast {", ".skeleton-card {",
                     ".global-search-results", ".form input"):
        idx = body.index(selector)
        rule = body[idx:body.index("}", idx)]
        assert "var(--" in rule, selector


def test_theme_toggle_and_antiflash_structure(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/").text
    assert 'data-theme="dark"' in html
    assert 'id="theme-toggle"' in html and "icon-sun" in html and "icon-moon" in html
    assert 'aria-pressed="false"' in html
    # 首屏防闪烁：内联脚本在样式表之前读 localStorage + cookie
    assert html.index("tesee-theme") < html.index("app.css?v=")
    assert "document.cookie" in html and "tesee-theme=" in html
    js = _js()
    assert 'var THEME_KEY = "tesee-theme"' in js
    assert "localStorage.setItem(THEME_KEY" in js
    assert 'document.cookie = THEME_KEY + "=" + next' in js
    assert "SameSite=Lax" in js and "Max-Age=31536000" in js
    assert "window.teseeTheme" in js
    # 独立页面（登录/首次设置/错误）同样带防闪烁主题脚本
    for name in ("login.html", "setup.html", "error.html"):
        text = (TEMPLATES / name).read_text(encoding="utf-8")
        assert "tesee-theme" in text and 'data-theme="dark"' in text, name


# ---------------------------------------------------------------------------
# 全局搜索：结构、契约容错、防抖与键盘导航
# ---------------------------------------------------------------------------

def test_global_search_structure(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/").text
    assert 'id="global-search"' in html
    assert 'id="global-search-input"' in html and 'role="combobox"' in html
    assert 'id="global-search-results"' in html and 'role="listbox"' in html
    assert 'id="search-toggle"' in html  # 移动端折叠图标
    assert 'aria-controls="global-search-results"' in html
    js = _js()
    assert '"/api/search?q=" + encodeURIComponent(query)' in js
    assert "var SEARCH_DEBOUNCE_MS = 250" in js
    assert "setTimeout(function () { runSearch(query); }, SEARCH_DEBOUNCE_MS)" in js
    # 契约 {groups:[{group,label,items:[{title,subtitle,url}]}]} + 等效结构容错
    assert "payload.groups" in js and "g.items || g.results" in js
    assert "payload.results" in js and "payload.items" in js
    assert "raw.url || raw.href || raw.link" in js
    assert "raw.title || raw.name || raw.label" in js
    for label in ("订阅", "归档", "任务", "设置", "播放"):
        assert label in js, label
    # 键盘：上下选择、回车跳转、Esc 关闭；空结果与失败提示
    assert '"ArrowDown"' in js and '"ArrowUp"' in js
    assert '"Enter"' in js and "window.location.href = target.url" in js
    assert "没有找到与「" in js and "search-empty" in js
    assert "搜索暂时不可用" in js
    assert "AbortController" in js  # 取消过期请求
    css = _css()
    assert ".global-search.is-open .global-search-box" in css  # 移动端展开
    assert ".search-item.is-active" in css


# ---------------------------------------------------------------------------
# 快捷键：g 序列、/、? 浮层、输入区不触发
# ---------------------------------------------------------------------------

def test_keyboard_shortcuts(tmp_path):
    _app, client = _client(tmp_path)
    html = client.get("/").text
    assert 'id="shortcuts-overlay"' in html and 'role="dialog"' in html
    assert 'id="shortcuts-open"' in html and 'id="shortcuts-close"' in html
    for text in ("仪表盘", "设置中心", "播放记录", "聚焦全局搜索",
                 "打开 / 关闭本说明", "选择搜索结果", "打开选中的搜索结果",
                 "关闭搜索结果"):
        assert text in html, text
    js = _js()
    assert 'var SHORTCUT_ROUTES = { d: "/", s: "/settings", p: "/playback/records" }' in js
    assert "SHORTCUT_G_WINDOW_MS = 1200" in js
    assert 'e.key === "/"' in js and "focusSearch()" in js
    assert 'e.key === "?"' in js and "toggleShortcuts()" in js
    # 输入框/文本域/下拉/可编辑区内不触发（含 / 与 ?）
    assert "function isEditableTarget" in js
    assert '"textarea"' in js and '"select"' in js and "isContentEditable" in js
    assert "if (isEditableTarget(e.target)) return;" in js
    assert "e.metaKey || e.ctrlKey || e.altKey" in js


# ---------------------------------------------------------------------------
# 版本与页脚：__version__、页脚与系统卡对齐、静态版本 bump
# ---------------------------------------------------------------------------

def test_version_footer_and_system_card(tmp_path):
    assert __version__ == "1.7.0"
    init = (ROOT / "app" / "__init__.py").read_text(encoding="utf-8")
    assert f'__version__ = "{__version__}"' in init
    _app, client = _client(tmp_path)
    html = client.get("/").text
    assert f'<span class="app-version" data-app-version="{__version__}">Tesee v{__version__}</span>' in html
    assert 'class="site-footer"' in html
    # 系统卡 Tesee 分区版本与 __version__ 对齐（模板变量注入，轮询不覆盖）
    assert f'<span class="sys-value" data-app-version="{__version__}">v{__version__}</span>' in html
    assert 'data-system-bind="app.version"' not in html
    # 模板不得硬编码版本号
    for name in ("base.html", "dashboard.html", "error.html", "login.html", "setup.html"):
        tpl = (ROOT / "app" / "templates" / name).read_text(encoding="utf-8")
        assert "{{ app_version }}" in tpl, name
        assert __version__ not in tpl, name
    # 独立页面同样显示版本
    client.post("/logout", follow_redirects=False)
    login = client.get("/login").text
    assert f"Tesee v{__version__}" in login


def test_static_version_bumped_everywhere():
    for base in (TEMPLATES, STATIC):
        for path in sorted(base.rglob("*")):
            if path.is_file() and path.suffix in (".html", ".js", ".css"):
                text = path.read_text(encoding="utf-8")
                assert "20261208-8" not in text, path
    base = (TEMPLATES / "base.html").read_text(encoding="utf-8")
    assert f"app.css?v={STATIC_VERSION}" in base
    assert f"app.js?v={STATIC_VERSION}" in base
    assert f'var SW_VERSION = "{STATIC_VERSION}"' in _js()
    sw = (STATIC / "sw.js").read_text(encoding="utf-8")
    assert f'const SW_VERSION = "{STATIC_VERSION}"' in sw
    settings = (TEMPLATES / "settings.html").read_text(encoding="utf-8")
    assert f"settings.js?v={STATIC_VERSION}" in settings


# ---------------------------------------------------------------------------
# CI：workflow YAML 可解析且含关键步骤
# ---------------------------------------------------------------------------

def _load_workflow(name: str):
    text = (ROOT / ".github" / "workflows" / name).read_text(encoding="utf-8")
    try:
        import yaml
    except ImportError:
        return text, None
    return text, yaml.safe_load(text)


def _workflow_steps(data) -> list[dict]:
    steps: list[dict] = []
    for job in (data or {}).get("jobs", {}).values():
        steps.extend(job.get("steps", []))
    return steps


def test_ci_workflow_yaml_and_steps():
    text, data = _load_workflow("ci.yml")
    assert "push:" in text and "pull_request:" in text
    assert 'python-version: "3.12"' in text
    assert "cache: pip" in text and "requirements.txt" in text
    assert "yaml.safe_load" in text  # YAML 语法校验步骤
    assert "python -m pytest -q" in text
    if data is not None:
        assert isinstance(data, dict) and "jobs" in data
        steps = _workflow_steps(data)
        uses = [s.get("uses", "") for s in steps]
        assert any(u.startswith("actions/checkout@") for u in uses)
        assert any(u.startswith("actions/setup-python@") for u in uses)
        runs = " ".join(s.get("run", "") for s in steps)
        assert "pip install -r requirements.txt" in runs
        assert "pytest" in runs


def test_docker_workflow_yaml_and_steps():
    text, data = _load_workflow("docker.yml")
    assert 'tags:' in text and '"v*"' in text
    assert "packages: write" in text
    assert "linux/amd64,linux/arm64" in text
    assert "ghcr.io/" in text and "tesee" in text
    assert "secrets.GITHUB_TOKEN" in text
    assert "tr '[:upper:]' '[:lower:]'" in text  # owner 小写处理
    if data is not None:
        assert isinstance(data, dict) and "jobs" in data
        assert data["permissions"]["packages"] == "write"
        steps = _workflow_steps(data)
        uses = [s.get("uses", "") for s in steps]
        assert any(u.startswith("docker/setup-buildx-action@") for u in uses)
        assert any(u.startswith("docker/login-action@") for u in uses)
        assert any(u.startswith("docker/build-push-action@") for u in uses)
        build = next(s for s in steps
                     if s.get("uses", "").startswith("docker/build-push-action@"))
        assert build["with"]["platforms"] == "linux/amd64,linux/arm64"
        assert build["with"]["push"] is True


# ---------------------------------------------------------------------------
# 文档：CHANGELOG 双语、README 镜像拉取小节
# ---------------------------------------------------------------------------

def test_changelog_bilingual_keep_a_changelog():
    text = (ROOT / "CHANGELOG.md").read_text(encoding="utf-8")
    assert "# Changelog / 更新日志" in text
    assert "Keep a Changelog" in text
    assert "## [1.0.0] - 2026-12-08" in text
    assert "### Added / 新增" in text
    # 三轮主要功能中英双语齐全
    for marker in ("round 1", "round 2", "round 3", "第一轮", "第二轮", "第三轮",
                   "global search", "全局搜索", "GHCR", "Semantic Versioning",
                   "语义化版本"):
        assert marker in text, marker


def test_readmes_have_image_pull_section():
    for name in ("README.md", "README.zh-CN.md"):
        text = (ROOT / name).read_text(encoding="utf-8")
        assert "## 镜像拉取" in text, name
        assert "docker pull ghcr.io/cpx8906115/tesee:latest" in text, name
        assert f"docker pull ghcr.io/cpx8906115/tesee:v{__version__}" in text, name
        assert "image: ghcr.io/cpx8906115/tesee:latest" in text, name
        assert "linux/amd64" in text and "linux/arm64" in text, name
        assert f"v{__version__}" in text, name
