"""系统情况面板：宿主机/存储/容器/提取/隧道数据组装与降级。"""
from __future__ import annotations

import json
import sys
from pathlib import Path
from types import SimpleNamespace

import httpx
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.db import Database
from app.main import create_app
from app.system_status import (
    build_system_status, cpu_limit_constraint_pct, parse_ha_connections)

PASSWORD = "test-password-123"


def _write_proc(root: Path) -> None:
    root.mkdir(parents=True, exist_ok=True)
    (root / "loadavg").write_text("3.00 1.50 0.60 1/200 123\n", encoding="utf-8")
    (root / "meminfo").write_text(
        "MemTotal:       16384000 kB\nMemAvailable:    4096000 kB\n",
        encoding="utf-8",
    )
    (root / "uptime").write_text("90061.00 100000.00\n", encoding="utf-8")


def _write_progress(host_data_dir: Path) -> None:
    path = host_data_dir / "extraction" / "progress.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps({
        "guard_mode": "normal",
        "complete": False,
        "mediainfo": {"pct": 100.0, "eta": "", "rate": 0},
        "fingerprint": {"pct": 12.5, "eta": "2027-01-20 04:31", "rate": 0.386},
    }), encoding="utf-8")


def _fake_statvfs(path: str):
    if "hostdata" in str(path):
        # 100 GB 总量、80 GB 已用（80% 预警）
        return SimpleNamespace(f_blocks=100, f_bavail=20, f_frsize=1024**3)
    return SimpleNamespace(f_blocks=40, f_bavail=30, f_frsize=1024**3)


def _docker_client() -> httpx.AsyncClient:
    summaries = [
        {"Id": "emby-id", "Names": ["/embyserver"], "State": "running"},
        {"Id": "tesee-id", "Names": ["/Tesee"], "State": "running"},
        {"Id": "bad-id", "Names": ["/badsvc"], "State": "running"},
        {"Id": "stop-id", "Names": ["/oldsvc"], "State": "exited"},
    ]
    inspects = {
        "emby-id": {"Name": "/embyserver", "State": {"Status": "running", "Health": {"Status": "healthy"}}, "HostConfig": {"NanoCpus": 600_000_000}},
        "tesee-id": {"Name": "/Tesee", "State": {"Status": "running", "Health": {"Status": "unhealthy"}}, "HostConfig": {"NanoCpus": 30_000_000}},
        "bad-id": {"Name": "/badsvc", "State": {"Status": "running"}, "HostConfig": {"NanoCpus": 370_000_000}},
        "stop-id": {"Name": "/oldsvc", "State": {"Status": "exited"}, "HostConfig": {"NanoCpus": 0}},
    }

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/containers/json":
            return httpx.Response(200, json=summaries)
        cid = request.url.path.split("/")[2]
        return httpx.Response(200, json=inspects[cid])

    return httpx.AsyncClient(
        transport=httpx.MockTransport(handler), base_url="http://docker"
    )


def _metrics_client() -> httpx.AsyncClient:
    def handler(request: httpx.Request) -> httpx.Response:
        return httpx.Response(
            200,
            text="# HELP x\ncloudflared_tunnel_ha_connections 4\n",
        )

    return httpx.AsyncClient(transport=httpx.MockTransport(handler))


async def test_build_system_status_assembly(tmp_path):
    proc = tmp_path / "proc"
    host_data_dir = tmp_path / "hostdata"
    _write_proc(proc)
    _write_progress(host_data_dir)
    db = Database(tmp_path / "test.db")
    db.add_redia_play_record(
        server_id=1, item_id="1", item_name="电影甲",
        result="redirect", drive="115", duration_ms=10,
    )
    payload = await build_system_status(
        db,
        {},
        proc_root=proc,
        host_data_dir=host_data_dir,
        metrics_url="http://127.0.0.1:20241/metrics",
        docker_client=_docker_client(),
        metrics_client=_metrics_client(),
        cpu_count=6,
        statvfs_func=_fake_statvfs,
    )
    assert payload["host"]["load"]["pct1"] == 50.0
    assert payload["host"]["memory"]["pct"] == 75.0
    assert payload["host"]["uptime_display"].startswith("1 天")
    assert payload["storage"]["data"]["pct"] == 80.0
    assert payload["storage"]["data"]["level"] == "warn"
    assert payload["storage"]["system"]["pct"] == 25.0
    assert payload["containers"]["running_count"] == 3
    assert payload["containers"]["cpu_limit_total_cores"] == 1.0
    assert payload["containers"]["cpu_limit_pct"] == 16.7
    by_name = {item["name"]: item for item in payload["containers"]["items"]}
    assert by_name["Tesee"]["status_label"] == "unhealthy"
    assert by_name["Tesee"]["level"] == "error"
    assert by_name["oldsvc"]["level"] == "error"
    assert payload["extraction"]["fingerprint"]["pct"] == 12.5
    assert payload["extraction"]["fingerprint"]["eta_display"] == "2027-01-20 04:31"
    assert payload["tunnel"]["ha_connections"] == 4
    assert payload["app"]["playback"]["today_total"] == 1
    assert payload["app"]["playback"]["hit_rate_display"] == "100%"


async def test_build_system_status_degrades_missing_sources(tmp_path):
    db = Database(tmp_path / "test.db")

    def fail_metrics(request: httpx.Request) -> httpx.Response:
        return httpx.Response(503, text="down")

    payload = await build_system_status(
        db,
        {},
        proc_root=tmp_path / "missing-proc",
        host_data_dir=tmp_path / "missing-hostdata",
        metrics_url="http://127.0.0.1:20241/metrics",
        docker_socket=tmp_path / "missing.sock",
        metrics_client=httpx.AsyncClient(transport=httpx.MockTransport(fail_metrics)),
        statvfs_func=lambda _path: (_ for _ in ()).throw(OSError("no fs")),
    )
    assert payload["ok"] is True
    assert payload["host"]["available"] is False
    assert payload["storage"]["available"] is False
    assert payload["containers"]["available"] is False
    assert payload["extraction"]["available"] is False
    assert payload["tunnel"]["available"] is False
    assert payload["app"]["available"] is True


def test_parse_ha_connections():
    assert parse_ha_connections("cloudflared_tunnel_ha_connections{conn=0} 2\ncloudflared_tunnel_ha_connections{conn=1} 2\n") == 4
    assert parse_ha_connections("other_metric 1\n") is None


def test_system_status_endpoint_and_dashboard(tmp_path):
    proc = tmp_path / "proc"
    host_data_dir = tmp_path / "hostdata"
    _write_proc(proc)
    _write_progress(host_data_dir)
    app = create_app(tmp_path / "data", start_watcher=False)
    app.state.system_status_proc_root = proc
    app.state.system_status_host_data_dir = host_data_dir
    app.state.system_status_metrics_url = "http://127.0.0.1:20241/metrics"
    app.state.system_status_docker_client = _docker_client()
    app.state.system_status_metrics_client = _metrics_client()
    with TestClient(app) as client:
        resp = client.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303
        api = client.get("/api/system-status")
        assert api.status_code == 200
        payload = api.json()
        for key in ("host", "storage", "containers", "extraction", "tunnel", "app"):
            assert key in payload
        assert payload["containers"]["cpu_limit_constraint_pct"] is None
        assert payload["containers"]["cpu_limit_constraint_display"] == "未设置"
        page = client.get("/")
        assert page.status_code == 200
        assert "当前系统情况" in page.text
        assert "embyserver" in page.text
        assert "2027-01-20 04:31" in page.text
        assert page.text.count("data-system-single-card") == 1
        assert page.text.index("当前系统情况") < page.text.index("业务概览")


def test_cpu_limit_constraint_pct_env(monkeypatch):
    monkeypatch.delenv("TESEE_CPU_LIMIT_PCT", raising=False)
    assert cpu_limit_constraint_pct() is None
    monkeypatch.setenv("TESEE_CPU_LIMIT_PCT", "50")
    assert cpu_limit_constraint_pct() == 50.0
    monkeypatch.setenv("TESEE_CPU_LIMIT_PCT", "bad")
    assert cpu_limit_constraint_pct() is None
