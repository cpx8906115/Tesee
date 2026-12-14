"""Bug 修复第一批 UI 组回归：海报墙列冲突 / 图标真 PNG 与破缓存 /
落地页域名推导 / [hidden] 全局规则 / 设置搜索框主题。"""

from __future__ import annotations

import json
import re
import struct
import subprocess
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
STATIC = ROOT / "app" / "static"
STATIC_VERSION = "20261214-4"
PNG_MAGIC = b"\x89PNG\r\n\x1a\n"


def _css() -> str:
    return (STATIC / "app.css").read_text(encoding="utf-8")


def _rule(css: str, selector: str) -> str:
    m = re.search(re.escape(selector) + r"\s*\{([^}]*)\}", css)
    assert m, f"CSS 缺少规则 {selector}"
    return m.group(1)


# ① 仪表盘海报墙：不得再与 .media-grid 显式列模板冲突压卡
def test_poster_wall_grid_no_column_template_conflict():
    css = _css()
    rule = _rule(css, ".poster-wall-grid")
    assert "grid-template-columns: none" in rule
    assert "grid-auto-columns: 104px" in rule
    # 即使将来再叠加 .media-grid，高特异性守卫也压过其列模板（含断点规则）
    guard = _rule(css, ".media-grid.poster-wall-grid")
    assert "grid-template-columns: none" in guard
    dashboard = (ROOT / "app/templates/dashboard.html").read_text(
        encoding="utf-8")
    assert 'class="poster-wall-grid"' in dashboard
    assert "media-grid poster-wall-grid" not in dashboard


# ② 图标真 PNG + 尺寸；校验脚本可拦截 base64 文本冒充
def test_icons_are_real_png_with_expected_size():
    for name, size in (("icon-180.png", 180), ("icon-512.png", 512)):
        data = (STATIC / name).read_bytes()
        if not data.startswith(PNG_MAGIC):
            # 文本渠道分发时图标可能是 base64 文本，Docker 构建期 --fix 解码；
            # 这里校验解码后必须是真 PNG
            import base64

            data = base64.b64decode(data)
        assert data.startswith(PNG_MAGIC), f"{name} 不是真 PNG"
        width, height = struct.unpack(">II", data[16:24])
        assert (width, height) == (size, size), name
        assert b"IEND" in data[-32:], name


def test_check_static_assets_script(tmp_path):
    script = ROOT / "tools/check_static_assets.py"
    import shutil

    real = tmp_path / "real"
    real.mkdir()
    for name in ("icon-180.png", "icon-512.png"):
        shutil.copy(STATIC / name, real / name)
    ok = subprocess.run([sys.executable, str(script), "--fix", str(real)],
                        capture_output=True, text=True)
    assert ok.returncode == 0, ok.stderr
    for name in ("icon-180.png", "icon-512.png"):
        assert (real / name).read_bytes().startswith(PNG_MAGIC), name
    # base64 文本冒充 PNG 必须被拦截
    import base64

    fake = tmp_path / "static"
    fake.mkdir()
    for name in ("icon-180.png", "icon-512.png"):
        (fake / name).write_bytes(
            base64.b64encode((STATIC / name).read_bytes()))
    bad = subprocess.run([sys.executable, str(script), str(fake)],
                         capture_output=True, text=True)
    assert bad.returncode != 0
    # Docker 构建期执行校验，坏图标进不了镜像
    dockerfile = (ROOT / "Dockerfile").read_text(encoding="utf-8")
    assert "check_static_assets.py --fix" in dockerfile


def test_icon_urls_versioned_to_break_poisoned_cache():
    for name in ("base.html", "error.html", "login.html", "setup.html"):
        html = (ROOT / "app/templates" / name).read_text(encoding="utf-8")
        assert f"/static/icon-180.png?v={STATIC_VERSION}" in html, name
        assert f"/static/manifest.webmanifest?v={STATIC_VERSION}" in html, name
        assert '"/static/icon-180.png"' not in html, name
    manifest = json.loads(
        (STATIC / "manifest.webmanifest").read_text(encoding="utf-8"))
    srcs = [icon["src"] for icon in manifest["icons"]]
    assert f"/static/icon-180.png?v={STATIC_VERSION}" in srcs
    assert f"/static/icon-512.png?v={STATIC_VERSION}" in srcs
    sw = (STATIC / "sw.js").read_text(encoding="utf-8")
    assert '"/static/icon-180.png?v=" + SW_VERSION' in sw
    assert '"/static/icon-512.png?v=" + SW_VERSION' in sw


# ③ 落地页不写死个人域名（推导行为见 test_mediaserver_emby 落地页用例）
def test_no_hardcoded_personal_domain_in_app_source():
    pattern = re.compile(r"nas\.\d+\.xyz")
    for path in (ROOT / "app").rglob("*.py"):
        assert not pattern.search(path.read_text(encoding="utf-8")), path


# ④ [hidden] 全局规则 + 设置搜索框套主题、字号防 iOS 放大
def test_hidden_global_rule():
    assert "[hidden] { display: none !important; }" in _css()


def test_settings_search_themed_and_16px():
    rule = _rule(_css(), "#settings-search")
    assert "font-size: 16px" in rule
    assert "background: var(--input-bg)" in rule
    assert "color: var(--text)" in rule
    assert "border: 1px solid var(--border-2)" in rule
