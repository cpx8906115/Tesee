"""MyMedia Web 秒传层测试：FastAPI TestClient + create_app(tmp_path, start_watcher=False)。

全 mock：p115 的 qr_* 与 rapid 引擎 run_* 经 monkeypatch 注入假实现，
不连真实 115；db 层用真实临时 DB（db 秒传 CRUD 未就位时 main 使用兜底，
两者均可跑通本文件；协调者集成后应补跑）。
"""
from __future__ import annotations

import re
import sys
import time
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app import main  # noqa: E402
from app.main import create_app  # noqa: E402

if not hasattr(main, "create_rapid_task"):
    pytest.skip("db 秒传 CRUD 与 Web 兜底均未就绪", allow_module_level=True)

PASSWORD = "testpass123"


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


def wait_until(predicate, timeout: float = 5.0, desc: str = "条件"):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if predicate():
            return
        time.sleep(0.05)
    raise AssertionError(f"{desc} 未在 {timeout}s 内满足")


class FakeP115Client:
    """假 115 客户端：登录有效，目录含 2 个目录 + 1 个文件。"""

    def __init__(self, cookie: str = ""):
        self.cookie = cookie

    def check_login(self):
        return {"ok": True, "userid": "10001", "errno": 0, "msg": ""}

    def list_dir(self, cid, offset: int = 0, limit: int = 1000):
        return {
            "count": 3,
            "items": [
                {"fid": "11", "name": "媒体", "is_dir": 1, "size": 0, "pid": "0",
                 "pickcode": "", "sha1": ""},
                {"fid": "99", "name": "a.mkv", "is_dir": 0, "size": 123, "pid": "0",
                 "pickcode": "pc1", "sha1": "ABC"},
                {"fid": "12", "name": "下载", "is_dir": 1, "size": 0, "pid": "0",
                 "pickcode": "", "sha1": ""},
            ],
        }


@pytest.fixture()
def fake_115(app, monkeypatch):
    """注入假 p115/rapid 客户端层，并把引擎标记为就绪。"""
    monkeypatch.setattr(main, "RAPID_READY", True)
    monkeypatch.setattr(main, "P115_READY", True)
    monkeypatch.setattr(main, "rapid_make_client", lambda settings: FakeP115Client())
    monkeypatch.setattr(main, "P115Client", FakeP115Client)
    return app


def rapid_form(name: str = "秒传任务甲", **overrides) -> dict:
    data = {
        "id": "",
        "name": name,
        "source_dir": "/tmp/downloads",
        "target_cid": "11",
        "target_path": "/媒体",
        "interval_minutes": "30",
        "flags_present": "1",
        "dry_run": "1",
        "upload_fallback": "1",
    }
    data.update(overrides)
    return data


def create_rapid_task(client: TestClient, name: str = "秒传任务甲", **overrides) -> int:
    resp = client.post("/rapid/save", data=rapid_form(name, **overrides),
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    listing = client.get("/rapid")
    assert listing.status_code == 200, listing.text
    assert name in listing.text
    m = re.search(r"/rapid/(\d+)/edit", listing.text)
    assert m, listing.text
    return int(m.group(1))


def clean_form(name: str = "清理任务甲", **overrides) -> dict:
    data = {
        "id": "",
        "name": name,
        "root_cid": "0",
        "root_path": "/",
        "daily_time": "03:00",
        "max_items": "50",
        "flags_present": "1",
        "clean_recycle": "1",
        "clear_dirs": "1",
    }
    data.update(overrides)
    return data


def create_clean_task(client: TestClient, name: str = "清理任务甲", **overrides) -> int:
    resp = client.post("/clean/save", data=clean_form(name, **overrides),
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    listing = client.get("/clean")
    assert listing.status_code == 200, listing.text
    assert name in listing.text
    m = re.search(r"/clean/(\d+)/edit", listing.text)
    assert m, listing.text
    return int(m.group(1))


# ---------------------------------------------------------------------------
# 登录守卫
# ---------------------------------------------------------------------------

def test_rapid_pages_redirect_to_login_when_unauthenticated(app, client):
    do_setup(client)
    fresh = TestClient(app)
    for path in ("/p115", "/rapid", "/rapid/codes", "/clean"):
        resp = fresh.get(path, follow_redirects=False)
        assert resp.status_code == 303, path
        assert resp.headers["location"].startswith("/login"), path


# ---------------------------------------------------------------------------
# 115 账号页与扫码登录
# ---------------------------------------------------------------------------

def test_p115_page_shows_logged_out(client, fake_115):
    do_setup(client)
    resp = client.get("/p115")
    assert resp.status_code == 200, resp.text
    assert "115" in resp.text
    assert "未登录" in resp.text
    assert "扫码登录" in resp.text


def test_p115_qr_login_flow(app, client, fake_115, monkeypatch):
    do_setup(client)
    monkeypatch.setattr(
        main, "p115_qr_token",
        lambda transport=None: {"uid": "u1", "sign": "s1", "time": 1700000000,
                                "qrcode": "https://115.com/qr/u1"},
    )
    status_calls = {"n": 0}

    def fake_status(uid, time_, sign, transport=None):
        assert (uid, time_, sign) == ("u1", 1700000000, "s1")
        status_calls["n"] += 1
        return {"status": 0 if status_calls["n"] == 1 else 2, "msg": ""}

    monkeypatch.setattr(main, "p115_qr_status", fake_status)
    monkeypatch.setattr(main, "p115_qr_login", lambda uid, transport=None: "UID=10001;CID=x")

    start = client.post("/p115/qr/start")
    assert start.status_code == 200, start.text
    payload = start.json()
    assert payload["token"]
    assert payload["qrcode_url"] == "https://115.com/qr/u1"
    assert "<svg" in payload["svg"]

    waiting = client.get("/p115/qr/status", params={"token": payload["token"]})
    assert waiting.json()["status"] == "waiting"

    done = client.get("/p115/qr/status", params={"token": payload["token"]})
    assert done.json()["status"] == "done"
    assert app.state.settings.get_secret("p115_cookie") == "UID=10001;CID=x"
    assert app.state.settings.get("p115_userid") == "10001"
    assert app.state.settings.get("p115_login_at")

    page = client.get("/p115")
    assert "已登录" in page.text
    assert "10001" in page.text

    out = client.post("/p115/logout", follow_redirects=False)
    assert out.status_code == 303
    assert app.state.settings.get_secret("p115_cookie") == ""


def test_p115_qr_status_expired_token(client, fake_115):
    do_setup(client)
    resp = client.get("/p115/qr/status", params={"token": "no-such-token"})
    assert resp.json()["status"] == "expired"


def _start_p115_qr(client, monkeypatch):
    monkeypatch.setattr(
        main, "p115_qr_token",
        lambda transport=None: {"uid": "u1", "sign": "s1", "time": 1700000000,
                                "qrcode": "https://115.com/qr/u1"},
    )
    start = client.post("/p115/qr/start")
    assert start.status_code == 200, start.text
    return start.json()["token"]


def test_p115_qr_status_transient_failure_keeps_waiting(app, client, fake_115, monkeypatch):
    do_setup(client)
    token = _start_p115_qr(client, monkeypatch)
    calls = {"n": 0}

    def flaky_status(uid, time_, sign, transport=None):
        calls["n"] += 1
        if calls["n"] == 1:
            raise main.P115Error("115 二维码网络连接不稳定，请稍后重试", transient=True)
        if calls["n"] == 2:
            return {"status": 0, "msg": ""}
        return {"status": 2, "msg": ""}

    monkeypatch.setattr(main, "p115_qr_status", flaky_status)
    monkeypatch.setattr(main, "p115_qr_login", lambda uid, transport=None: "UID=10001;CID=x")

    transient = client.get("/p115/qr/status", params={"token": token}).json()
    assert transient["status"] == "waiting"
    assert transient["transient"] is True
    assert "网络抖动" in transient["msg"]

    waiting = client.get("/p115/qr/status", params={"token": token}).json()
    assert waiting["status"] == "waiting"
    assert waiting.get("transient") is not True

    done = client.get("/p115/qr/status", params={"token": token}).json()
    assert done["status"] == "done"
    assert app.state.settings.get_secret("p115_cookie") == "UID=10001;CID=x"


def test_p115_qr_status_transient_threshold_errors(client, fake_115, monkeypatch):
    do_setup(client)
    token = _start_p115_qr(client, monkeypatch)

    def always_timeout(uid, time_, sign, transport=None):
        raise main.P115Error("115 二维码网络连接不稳定，请稍后重试", transient=True)

    monkeypatch.setattr(main, "p115_qr_status", always_timeout)
    for _ in range(main._QR_TRANSIENT_FAILURE_LIMIT - 1):
        payload = client.get("/p115/qr/status", params={"token": token}).json()
        assert payload["status"] == "waiting"
        assert payload["transient"] is True

    payload = client.get("/p115/qr/status", params={"token": token}).json()
    assert payload["status"] == "error"
    assert payload["terminal"] is True
    assert "刷新二维码" in payload["msg"]

    payload = client.get("/p115/qr/status", params={"token": token}).json()
    assert payload["status"] == "expired"


def test_p115_qr_start_transient_error_is_friendly(client, fake_115, monkeypatch):
    do_setup(client)

    def broken_token(transport=None):
        raise main.P115Error("_ssl.c:994 handshake timed out", transient=True)

    monkeypatch.setattr(main, "p115_qr_token", broken_token)
    resp = client.post("/p115/qr/start")
    assert resp.status_code == 503
    payload = resp.json()
    assert payload["error"] == "115 网络连接不稳定，请稍后重试"
    assert payload["transient"] is True
    assert "_ssl" not in resp.text


def test_p115_qr_start_unexpected_error_is_sanitized(client, fake_115, monkeypatch):
    do_setup(client)

    def broken_token(transport=None):
        raise RuntimeError("internal detail xyz")

    monkeypatch.setattr(main, "p115_qr_token", broken_token)
    resp = client.post("/p115/qr/start")
    assert resp.status_code == 502
    assert resp.json()["error"] == "获取扫码链接失败，请稍后重试"
    assert "internal detail" not in resp.text


def test_p115_dirs_requires_login_and_lists_only_dirs(app, client, fake_115):
    do_setup(client)
    resp = client.get("/p115/dirs", params={"cid": "0"})
    assert resp.status_code == 400
    assert "未登录" in resp.json()["error"]

    app.state.settings.set_secret("p115_cookie", "UID=10001;CID=x")
    resp = client.get("/p115/dirs", params={"cid": "0"})
    assert resp.status_code == 200, resp.text
    dirs = resp.json()["dirs"]
    assert [d["name"] for d in dirs] == ["媒体", "下载"]
    assert [d["fid"] for d in dirs] == ["11", "12"]


# ---------------------------------------------------------------------------
# 秒传任务 CRUD / 立即运行 / 历史
# ---------------------------------------------------------------------------

def test_rapid_task_crud(client, fake_115):
    do_setup(client)
    task_id = create_rapid_task(client)

    edit = client.get(f"/rapid/{task_id}/edit")
    assert edit.status_code == 200, edit.text
    assert "秒传任务甲" in edit.text
    assert "/媒体" in edit.text

    resp = client.post(
        "/rapid/save",
        data=rapid_form("改名后的秒传", id=str(task_id), enabled="1"),
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text
    listing = client.get("/rapid")
    assert "改名后的秒传" in listing.text
    assert "秒传任务甲" not in listing.text

    resp = client.post(f"/rapid/{task_id}/delete", follow_redirects=False)
    assert resp.status_code == 303
    listing = client.get("/rapid")
    assert "改名后的秒传" not in listing.text


def test_rapid_run_now_calls_engine(client, fake_115, monkeypatch):
    do_setup(client)
    task_id = create_rapid_task(client)
    calls: list = []

    def fake_run(db, settings, tid, client_factory=None):
        calls.append(tid)
        return {"status": "completed"}

    monkeypatch.setattr(main, "rapid_run_task", fake_run)
    resp = client.post(f"/rapid/{task_id}/run", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    wait_until(lambda: calls == [task_id], desc="run_rapid_task 调用")


def test_rapid_history_page_with_labels(app, client, fake_115):
    do_setup(client)
    task_id = create_rapid_task(client)
    db = app.state.db
    # rapid 表由 db.init() 正式 schema 建好（兜底建表已删）
    db.execute(
        "INSERT INTO rapid_history (task_id, file_name, size, status, target_path, "
        "duration_ms, error, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
        (task_id, "Movie.2024.mkv", 2048, "rapid_ok", "/媒体/Movie.2024.mkv",
         1500, "", "2026-12-08T04:00:00+00:00"),
    )
    db.execute(
        "INSERT INTO rapid_history (task_id, file_name, size, status, target_path, "
        "duration_ms, error, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
        (task_id, "Other.mkv", 1024, "need_upload", "", 0, "", "2026-12-08T04:01:00+00:00"),
    )
    resp = client.get(f"/rapid/{task_id}/history")
    assert resp.status_code == 200, resp.text
    assert "运行记录" in resp.text
    assert "文件历史" in resp.text
    assert "Movie.2024.mkv" in resp.text
    assert "秒传成功" in resp.text
    assert "需普通上传" in resp.text


# ---------------------------------------------------------------------------
# 秒传码导出 / 导入
# ---------------------------------------------------------------------------

def test_codes_page_and_export(client, fake_115, monkeypatch):
    do_setup(client)
    create_rapid_task(client)
    monkeypatch.setattr(
        main, "rapid_export_codes",
        lambda db, task_id=None, limit=500: "Movie.2024.mkv|2048|ABCDEF\nOther.mkv|1024|123456",
    )
    page = client.get("/rapid/codes")
    assert page.status_code == 200, page.text
    assert "导出秒传码" in page.text
    assert "导入秒传码" in page.text

    view = client.get("/rapid/codes/export", params={"view": "1"})
    assert view.status_code == 200, view.text
    assert "Movie.2024.mkv|2048|ABCDEF" in view.text

    download = client.get("/rapid/codes/export")
    assert download.status_code == 200
    assert "Other.mkv|1024|123456" in download.text
    assert "attachment" in download.headers.get("content-disposition", "")


def test_codes_import_flow(app, client, fake_115, monkeypatch):
    do_setup(client)
    app.state.settings.set_secret("p115_cookie", "UID=10001;CID=x")
    calls: list = []

    def fake_import(db, settings, text, target_cid, target_path, client_factory=None):
        calls.append((text, target_cid, target_path))
        return {
            "results": [
                {"name": "Movie.2024.mkv", "size": 2048, "sha1": "ABCDEF",
                 "status": "rapid_ok", "pickcode": "pc9", "error": ""},
                {"name": "Other.mkv", "size": 1024, "sha1": "123456",
                 "status": "need_upload", "pickcode": "", "error": ""},
            ],
            "errors": [],
        }

    monkeypatch.setattr(main, "rapid_import_codes", fake_import)
    resp = client.post(
        "/rapid/codes/import",
        data={"codes_text": "Movie.2024.mkv|2048|ABCDEF", "target_cid": "11",
              "target_path": "/媒体"},
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text
    wait_until(lambda: app.state.rapid_import_result is not None, desc="导入结果")
    assert calls == [("Movie.2024.mkv|2048|ABCDEF", "11", "/媒体")]

    page = client.get("/rapid/codes")
    assert page.status_code == 200, page.text
    assert "导入完成" in page.text
    assert "秒传成功 1 条" in page.text
    assert "Movie.2024.mkv" in page.text


# ---------------------------------------------------------------------------
# 清理任务
# ---------------------------------------------------------------------------

def test_clean_task_crud_and_history(client, fake_115):
    do_setup(client)
    task_id = create_clean_task(client)

    edit = client.get(f"/clean/{task_id}/edit")
    assert edit.status_code == 200, edit.text
    assert "清理任务甲" in edit.text

    history = client.get(f"/clean/{task_id}/history")
    assert history.status_code == 200, history.text
    assert "运行记录" in history.text

    resp = client.post(f"/clean/{task_id}/delete", follow_redirects=False)
    assert resp.status_code == 303
    listing = client.get("/clean")
    assert "清理任务甲" not in listing.text


def test_clean_run_dry_and_enabled_guard(client, fake_115, monkeypatch):
    do_setup(client)
    task_id = create_clean_task(client)  # 默认停用
    calls: list = []

    def fake_clean(db, settings, tid, dry_run=False, client_factory=None):
        calls.append((tid, dry_run))
        return {"status": "completed"}

    monkeypatch.setattr(main, "rapid_run_clean", fake_clean)

    # 停用任务：预演可跑
    resp = client.post(f"/clean/{task_id}/run?dry=1", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    wait_until(lambda: calls == [(task_id, True)], desc="清理预演调用")

    # 停用任务：执行被拒绝
    resp = client.post(f"/clean/{task_id}/run?dry=0", follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    time.sleep(0.2)
    assert calls == [(task_id, True)]

    # 启用后执行可跑
    resp = client.post("/clean/save", data=clean_form(id=str(task_id), enabled="1"),
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    resp = client.post(f"/clean/{task_id}/run?dry=0", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    wait_until(lambda: calls == [(task_id, True), (task_id, False)], desc="清理执行调用")


# ---------------------------------------------------------------------------
# 仪表盘
# ---------------------------------------------------------------------------

def test_dashboard_shows_rapid_counts(client, fake_115):
    do_setup(client)
    resp = client.get("/")
    assert resp.status_code == 200, resp.text
    assert "115 秒传" in resp.text
    assert "115 登录状态" in resp.text
    assert "秒传成功总数" in resp.text
    assert "今日秒传" in resp.text
    assert "需普通上传" in resp.text


# ---------------------------------------------------------------------------
# 历史页模式标记（集成修复：rapid_runs 无 dry_run 列，靠 message 前缀识别预演）
# ---------------------------------------------------------------------------

def test_enrich_rapid_run_dry_from_message_prefix():
    from app import main

    dry = main._enrich_rapid_run({"status": "completed", "message": "预演：共 3 个文件"})
    assert dry["dry_run"] is True
    real = main._enrich_rapid_run({"status": "completed", "message": "共 3 个文件"})
    assert real["dry_run"] is False
    explicit = main._enrich_rapid_run({"status": "completed", "dry_run": 1, "message": ""})
    assert explicit["dry_run"] is True
