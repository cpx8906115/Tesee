"""Tesee Web 同步任务层测试：FastAPI TestClient + create_app(tmp_path, start_watcher=False)。

沿用 test_web.py 的 do_setup 模式；手动同步为后台线程，经 app.state.db
轮询 list_sync_runs 等待完成。
"""
from __future__ import annotations

import re
import sys
import time
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.db import list_sync_runs  # noqa: E402
from app.main import create_app  # noqa: E402

PASSWORD = "test-password-123"


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        yield c


def do_setup(client: TestClient, username: str = "admin", password: str = PASSWORD):
    resp = client.post(
        "/setup",
        data={"username": username, "password": password, "confirm": password},
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text
    return resp


def sync_form(name: str, media: Path, strm: Path, **overrides) -> dict:
    data = {
        "name": name,
        "media_dir": str(media),
        "strm_dir": str(strm),
        "strm_exts": "mkv;mp4",
        "metadata_exts": "nfo",
        "exclude_words": "",
        "interval_minutes": "0",
        "flags_present": "1",
        "remove_orphans": "1",
        "copy_metadata": "1",
        # 不带 dry_run 表示关演练（实跑）
    }
    data.update(overrides)
    return data


def create_sync_task(client: TestClient, name: str, media: Path, strm: Path) -> int:
    resp = client.post("/sync", data=sync_form(name, media, strm), follow_redirects=False)
    assert resp.status_code == 303, resp.text
    listing = client.get("/sync")
    assert listing.status_code == 200, listing.text
    assert name in listing.text
    m = re.search(r"/sync/(\d+)/edit", listing.text)
    assert m, listing.text
    return int(m.group(1))


def wait_sync_done(app, task_id: int, timeout: float = 15.0) -> dict:
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        runs = list_sync_runs(app.state.db, task_id)
        if runs:
            last = runs[0]
            if last["status"] in ("done", "failed"):
                return last
        time.sleep(0.1)
    raise AssertionError(f"同步运行未在 {timeout}s 内完成，最后状态：{last}")


@pytest.fixture()
def media_strm(tmp_path):
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    strm.mkdir()
    return media, strm


# ---------------------------------------------------------------------------
# 登录守卫
# ---------------------------------------------------------------------------

def test_sync_redirects_to_login_when_unauthenticated(app, client):
    do_setup(client)
    fresh = TestClient(app)
    resp = fresh.get("/sync", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/login")


# ---------------------------------------------------------------------------
# 新建表单 / 创建 / 列表
# ---------------------------------------------------------------------------

def test_sync_new_page_has_templates(client):
    do_setup(client)
    resp = client.get("/sync/new")
    assert resp.status_code == 200, resp.text
    assert "视频模板" in resp.text
    assert "音频模板" in resp.text


def test_sync_create_and_list(client, media_strm):
    do_setup(client)
    media, strm = media_strm
    task_id = create_sync_task(client, "我的同步", media, strm)
    assert task_id > 0
    listing = client.get("/sync")
    assert listing.status_code == 200
    assert "我的同步" in listing.text


# ---------------------------------------------------------------------------
# 手动同步 + 运行记录页
# ---------------------------------------------------------------------------

def test_sync_manual_run_and_run_pages(app, client, media_strm):
    do_setup(client)
    media, strm = media_strm
    (media / "a.mkv").write_bytes(b"fake-video")
    task_id = create_sync_task(client, "手动同步任务", media, strm)

    resp = client.post(f"/sync/{task_id}/run", follow_redirects=False)
    assert resp.status_code == 303, resp.text

    run = wait_sync_done(app, task_id, timeout=15.0)
    assert run["status"] == "done", run

    strm_file = strm / "a.strm"
    assert strm_file.is_file()
    content = strm_file.read_text(encoding="utf-8")
    assert "a.mkv" in content
    assert str(media.resolve()) in content

    detail = client.get(f"/sync/{task_id}/runs/{run['id']}")
    assert detail.status_code == 200, detail.text
    assert "新建 STRM" in detail.text or "1" in detail.text

    runs_page = client.get(f"/sync/{task_id}/runs")
    assert runs_page.status_code == 200, runs_page.text


# ---------------------------------------------------------------------------
# 仪表盘入口
# ---------------------------------------------------------------------------

def test_dashboard_shows_sync_section(client):
    do_setup(client)
    resp = client.get("/")
    assert resp.status_code == 200
    assert "同步任务" in resp.text


# ---------------------------------------------------------------------------
# 编辑与删除
# ---------------------------------------------------------------------------

def test_sync_update_and_delete(client, media_strm):
    do_setup(client)
    media, strm = media_strm
    task_id = create_sync_task(client, "旧名字", media, strm)

    resp = client.post(
        f"/sync/{task_id}",
        data=sync_form("新名字", media, strm),
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text
    listing = client.get("/sync")
    assert "新名字" in listing.text

    resp = client.post(f"/sync/{task_id}/delete", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    listing = client.get("/sync")
    assert "新名字" not in listing.text


def test_run_detail_shows_reused_count(app, client, media_strm):
    """运行详情页单列「沿用现有 STRM」：预置正确 STRM 后同步应显示沿用计数。"""
    do_setup(client)
    media, strm = media_strm
    src = media / "a.mkv"
    src.write_bytes(b"fake-video")
    strm.mkdir(parents=True, exist_ok=True)
    (strm / "a.strm").write_text(str(src.resolve()), encoding="utf-8")
    task_id = create_sync_task(client, "沿用测试", media, strm)

    resp = client.post(f"/sync/{task_id}/run", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    run = wait_sync_done(app, task_id, timeout=15.0)
    assert run["status"] == "done", run

    detail = client.get(f"/sync/{task_id}/runs/{run['id']}")
    assert detail.status_code == 200, detail.text
    assert "沿用现有 STRM" in detail.text
    import json as _json
    stats = _json.loads(run["stats_json"])
    assert stats["strm_reused"] == 1
    assert stats["strm_created"] == 0
