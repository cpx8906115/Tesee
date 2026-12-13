"""系统情况面板：宿主机/存储/容器/提取/隧道数据组装与降级。"""
from __future__ import annotations

import json
import sys
from pathlib import Path
from types import SimpleNamespace

import httpx
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app

PASSWORD = "testpass123"


def _write_proc(root: Path) -> None:
    root.mkdir(parents=True, exist_ok=True)
    (root / "loadavg").write_text("3.00 1.50 0.60 1/200 123\n", encoding="utf-8")
    (root / "meminfo").write_text(
        "MemTotal:       16384000 kB\nMemAvailable:    4096000 kB\n",
        encoding="utf-8",
    )
    (root / "uptime").write_text("90061.00 100000.00\n", encoding="utf-8")


def _write_progress(hostvol1: Path) -> None:
    path = hostvol1 / "1000" / "docker" / "strm-guard" / "progress.json"
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(json.dumps({
        "guard_mode": "normal",
        "complete": False,
        "mediainfo": {"pct": 100.0, "eta": "", "rate": 0},
        "fingerprint": {"pct": 12.5, "eta": "2027-01-20 04:31", "rate": 0.386},
    }), encoding="utf-8")


def _fake_statvfs(path: str):
    if "hostvol1" in str(path):
        # 100 GB 总量、80 GB 已用（80% 预警）
        return SimpleNamespace(f_blocks=100, f_bavail=20, f_frsize=1024**3)
    return SimpleNamespace(f_blocks=40, f_bavail=30, f_frsize=1024**3)


def _docker_client() -> httpx.AsyncClient:
    summaries = [
        {"Id": "emby-id", "Names": ["/embyserver"], "State": "running"},
        {"Id": "tesee-id", "Names": ["/Tesee"], "State": "running"},
        {"Id": "bad-id", "Names": ["/badsvc"], "State": "running"},
        {"Id": "stop-id", "Names": ["/tgto123"], "State": "exited"},
    ]
    inspects = {
        "emby-id": {"Name": "/embyserver", "State": {"Status": "running", "Health": {"Status": "healthy"}}, "HostConfig": {"NanoCpus": 600_000_000}},
        "tesee-id": {"Name": "/Tesee", "State": {"Status": "running", "Health": {"Status": "unhealthy"}}, "HostConfig": {"NanoCpus": 30_000_000}},
        "bad-id": {"Name": "/badsvc", "State": {"Status": "running"}, "HostConfig": {"NanoCpus": 370_000_000}},
        "stop-id": {"Name": "/tgto123", "State": {"Status": "exited"}, "HostConfig": {"NanoCpus": 0}},
    }

    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/containers/json":
            return httpx.Response(200, json=summaries)
        cid = request.url.path.split("/")[2]
        return httpx.Response(200, json=inspects[cid])

    return httpx.AsyncClient(
        transport=httpx.MockTransport(handler), base_url="http://docker"
    )


def test_system_status_endpoint_and_dashboard(tmp_path):
    proc = tmp_path / "proc"
    hostvol1 = tmp_path / "hostvol1"
    _write_proc(proc)
    _write_progress(hostvol1)
    app = create_app(tmp_path / "data", start_watcher=False)
    app.state.system_status_proc_root = proc
    app.state.system_status_hostvol1 = hostvol1
    app.state.system_status_docker_client = _docker_client()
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
        for key in ("host", "storage", "containers", "app"):
            assert key in payload
        assert payload["containers"]["cpu_limit_constraint_pct"] == 29
        page = client.get("/")
        assert page.status_code == 200
        assert "当前系统情况" in page.text
        assert "embyserver" in page.text
        assert "Emby 提取" not in page.text
        assert "data-system-section=\"tunnel\"" not in page.text
        assert page.text.count("data-system-single-card") == 1
        assert page.text.index("当前系统情况") < page.text.index("业务概览")


def test_known_stopped_overrides_stale_unhealthy():
    from app.system_status import _container_view
    summary = {"Names": ["/moviepilot-v3"], "State": "exited", "Id": "x"}
    inspect = {"Name": "/moviepilot-v3",
               "State": {"Status": "exited", "Health": {"Status": "unhealthy"}},
               "HostConfig": {}}
    view = _container_view(summary, inspect, 6, {"moviepilot-v3"})
    assert view["level"] == "ok"
    view2 = _container_view(summary, inspect, 6, set())
    assert view2["level"] == "error"


def test_storage_auto_discovers_multiple_volumes_and_dedups(tmp_path):
    from app.system_status import build_storage_status
    root = tmp_path / "root"
    (root / "hostvol1").mkdir(parents=True)
    (root / "hostvol2").mkdir()
    hostroot = tmp_path / "hostroot"
    (hostroot / "vol1").mkdir(parents=True)  # 与 hostvol1 同卷，去重
    (hostroot / "vol3").mkdir()
    status = build_storage_status(
        root / "hostvol1", system_path=hostroot, discovery_root=root)
    labels = [v["label"] for v in status["volumes"]]
    assert labels == ["/vol1", "/vol2", "/vol3"]
    assert all(v["available"] for v in status["volumes"])
    assert status["available"] is True
    assert status["vol1"]["label"] == "/vol1"


def test_storage_fallback_without_host_mounts(tmp_path):
    from app.system_status import build_storage_status
    root = tmp_path / "root"
    (root / "vol2").mkdir(parents=True)
    status = build_storage_status(
        root / "hostvol1", system_path=tmp_path / "nohostroot",
        discovery_root=root)
    assert [v["label"] for v in status["volumes"]] == ["/vol2"]
    assert status["volumes"][0]["available"] is True
    # 连 /vol* 都没有时回退根文件系统，不显示不可用
    empty = tmp_path / "empty"
    empty.mkdir()
    status2 = build_storage_status(
        empty / "hostvol1", system_path=tmp_path / "nohostroot",
        discovery_root=empty)
    assert [v["label"] for v in status2["volumes"]] == ["根文件系统"]
    assert status2["volumes"][0]["available"] is True
    assert status2["system"]["available"] is False
