"""媒体服务端运行时测试：端口/服务器标识/启停/真端口冒烟/直链共享解析。"""

from __future__ import annotations

import socket

import httpx
import pytest

from app.mediaserver import build_runtime
from app.redia.cache import DirectUrlCache
from app.redia.playback import mappings_json_for_db, resolve_source_direct_url
from tests.redia_helpers import FakeDrive
from tests.test_mediaserver_helpers import (  # noqa: F401
    fake_meta,
    ms_db,
    ms_runtime,
    ms_settings,
)


def _free_port() -> int:
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return int(sock.getsockname()[1])


def test_port_env_override(ms_db, ms_settings, tmp_path, monkeypatch):
    monkeypatch.setenv("TESEE_MEDIA_PORT", "9999")
    runtime = build_runtime(ms_db, ms_settings, tmp_path)
    assert runtime.port == 9999
    monkeypatch.delenv("TESEE_MEDIA_PORT")
    ms_settings.set("media_server_port", "8200")
    assert runtime.port == 8200
    ms_settings.set("media_server_port", "")
    assert runtime.port == 8140


def test_server_id_generated_and_persisted(ms_db, ms_settings, tmp_path):
    runtime = build_runtime(ms_db, ms_settings, tmp_path)
    server_id = runtime.server_id()
    assert len(server_id) == 32
    assert ms_settings.get("media_server_id") == server_id
    runtime2 = build_runtime(ms_db, ms_settings, tmp_path)
    assert runtime2.server_id() == server_id
    assert runtime.server_name() == "Tesee"
    ms_settings.set("media_server_name", "家庭影院")
    assert runtime.server_name() == "家庭影院"


async def test_start_disabled_does_not_listen(ms_runtime):
    ms_runtime.settings.set("media_server_enabled", "0")
    assert ms_runtime.enabled() is False
    assert await ms_runtime.start() is False
    assert ms_runtime.listening is False


async def test_real_port_smoke(ms_runtime, monkeypatch):
    port = _free_port()
    monkeypatch.setenv("TESEE_MEDIA_PORT", str(port))
    assert await ms_runtime.start() is True
    try:
        async with httpx.AsyncClient(trust_env=False) as client:
            resp = await client.get(
                f"http://127.0.0.1:{port}/System/Info/Public", timeout=5)
            assert resp.status_code == 200
            assert resp.json()["ServerName"] == "Tesee"
            resp = await client.get(
                f"http://127.0.0.1:{port}/emby/System/Info/Public",
                timeout=5)
            assert resp.status_code == 200
    finally:
        await ms_runtime.stop()
    assert ms_runtime.listening is False


async def test_scan_library_async_background(ms_runtime, tmp_path):
    root = tmp_path / "lib"
    root.mkdir()
    (root / "电影 (2024) {tmdb-1}.strm").write_text(
        "/CloudNAS/115open/a.mkv", encoding="utf-8")
    lib = ms_runtime.db.ms_create_library({
        "name": "电影", "path": str(root), "lib_type": "movies"})
    result = await ms_runtime.scan_library_async(lib)
    assert result["status"] == "started"
    task = ms_runtime._scan_tasks.get(lib)
    if task is not None:
        await task
    status = ms_runtime.scan_status()
    assert status["running"] is False
    assert status["libraries"][str(lib)]["status"] == "done"
    assert status["last_report"]["movies"] == 1


async def test_shared_direct_url_resolution(ms_db, ms_settings):
    cache = DirectUrlCache(ms_db, default_expire=1800)
    drive = FakeDrive(files={"媒体/x.mkv": "https://cdn.example/x.mkv"})
    mappings = '[{"from": "/CloudNAS/115open/", "to": "", "drive": "115"}]'
    decision = await resolve_source_direct_url(
        "/CloudNAS/115open/媒体/x.mkv", mappings, "UA/1.0",
        item_name="x", cache=cache, drives={"115": drive})
    assert decision.action == "redirect"
    assert decision.url == "https://cdn.example/x.mkv"
    http = await resolve_source_direct_url(
        "https://example.com/a.mkv", mappings, "UA",
        cache=cache, drives={})
    assert http.action == "redirect" and http.drive == "http"
    unmapped = await resolve_source_direct_url(
        "/elsewhere/a.mkv", mappings, "UA", cache=cache, drives={})
    assert unmapped.action == "proxy"


def test_mappings_json_prefers_enabled_server(ms_db):
    default = mappings_json_for_db(ms_db)
    assert "115open" in default
    ms_db.create_redia_server({
        "name": "Emby", "kind": "emby", "backend_url": "http://x",
        "listen_port": 8131,
        "mappings_json": '[{"from": "/mnt/115/", "to": "", "drive": "115"}]',
        "enabled": 1})
    assert "/mnt/115/" in mappings_json_for_db(ms_db)
