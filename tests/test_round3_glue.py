"""第三轮衔接：主题服务端同步、容器 stats 渲染、版本号对齐。"""

from __future__ import annotations

from pathlib import Path

from fastapi.testclient import TestClient

from app import __version__
from app.main import create_app
from app.system_status import APP_VERSION

PASSWORD = "test-password-123"
STATIC = Path(__file__).resolve().parent.parent / "app" / "static"


def _client(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False, startup_delay=0)
    client = TestClient(app)
    resp = client.post(
        "/setup",
        data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
        follow_redirects=False,
    )
    assert resp.status_code == 303
    return client


def test_theme_pref_roundtrip(tmp_path):
    client = _client(tmp_path)
    resp = client.get("/api/prefs/theme")
    assert resp.status_code == 200 and resp.json()["theme"] == ""
    resp = client.post("/api/prefs/theme", json={"theme": "light"})
    assert resp.status_code == 200 and resp.json() == {"ok": True, "theme": "light"}
    assert "tesee-theme=light" in resp.headers.get("set-cookie", "")
    resp = client.get("/api/prefs/theme")
    assert resp.json()["theme"] == "light"
    resp = client.post("/api/prefs/theme", json={"theme": "blue"})
    assert resp.status_code == 400


def test_theme_pref_requires_login(tmp_path):
    app = create_app(tmp_path / "data", start_watcher=False, startup_delay=0)
    client = TestClient(app)
    resp = client.get("/api/prefs/theme", follow_redirects=False)
    assert resp.status_code in (303, 401, 403)


def test_version_aligned():
    assert __version__ == "1.4.1"
    assert APP_VERSION == __version__


def test_container_stats_rendering_in_js():
    js = (STATIC / "app.js").read_text(encoding="utf-8")
    assert "stats_available" in js
    assert "cpu_pct_display" in js and "mem_pct_display" in js
    assert "mem_alert" in js
    assert "/api/prefs/theme" in js
