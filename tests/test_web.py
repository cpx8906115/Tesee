"""MyMedia Web 层测试：FastAPI TestClient + create_app(tmp_path, start_watcher=False)。

核心层未就绪时 app.main 使用内置兜底实现，测试可独立运行；
识别测试通过 monkeypatch 注入假的 TMDB/AI 客户端与 recognize，不依赖网络。
"""
from __future__ import annotations

import json
import re
import sys
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app import main  # noqa: E402
from app.main import create_app  # noqa: E402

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


def do_login(client: TestClient, username: str = "admin", password: str = PASSWORD):
    resp = client.post(
        "/login",
        data={"username": username, "password": password, "next": "/"},
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text
    return resp


def create_task(client: TestClient, name: str = "测试任务", **overrides) -> int:
    data = {
        "name": name,
        "watch_dir": "/tmp/watch",
        "target_root": "/tmp/media",
        "strm_root": "",
        "category_rules": "",
    }
    data.update(overrides)
    resp = client.post("/tasks", data=data, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    listing = client.get("/tasks")
    assert listing.status_code == 200
    m = re.search(r"/tasks/(\d+)/edit", listing.text)
    assert m, listing.text
    return int(m.group(1))


def checkbox_checked(html: str, field: str) -> bool:
    m = re.search(rf'<input[^>]*name="{field}"[^>]*>', html)
    assert m, f"未找到字段 {field}"
    return "checked" in m.group(0)


# ---------------------------------------------------------------------------
# 健康检查 / 首次设置 / 登录守卫
# ---------------------------------------------------------------------------

def test_healthz(client):
    resp = client.get("/healthz")
    assert resp.status_code == 200
    assert resp.json() == {"ok": True}


def test_root_redirects_to_setup_when_no_password(client):
    resp = client.get("/", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/setup")


def test_tasks_redirects_to_setup_when_no_password(client):
    resp = client.get("/tasks", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/setup")


def test_setup_then_dashboard(client):
    do_setup(client)
    resp = client.get("/")
    assert resp.status_code == 200
    assert "仪表盘" in resp.text
    assert "归档任务" in resp.text


def test_dashboard_poster_wall_replaces_recent_activity(app, client):
    do_setup(client)
    db = app.state.db
    lib_id = db.ms_create_library(name="电影", lib_type="movie",
                                  root_paths=["/media/电影"])
    db.execute(
        "INSERT INTO ms_items (library_id, type, name, year, poster_path, path, added_at) "
        "VALUES (?, 'movie', '海报墙测试片', 2026, 'p.jpg', '/media/电影/a.strm', '2026-12-10T00:00:00')",
        (lib_id,))
    resp = client.get("/")
    assert resp.status_code == 200
    assert "媒体库海报墙" in resp.text
    assert "海报墙测试片" in resp.text
    assert "/media/api/items/" in resp.text
    assert "最近活动" not in resp.text
    # 首页三大区块为可折叠抽屉
    assert 'data-drawer="system"' in resp.text
    assert 'data-drawer="biz"' in resp.text
    assert 'data-drawer="media"' in resp.text
    assert "drawer-chevron" in resp.text


def test_setup_password_mismatch_rejected(client):
    resp = client.post(
        "/setup",
        data={"username": "admin", "password": "password1", "confirm": "password2"},
        follow_redirects=False,
    )
    assert resp.status_code == 400
    assert "不一致" in resp.text


def test_unauthenticated_tasks_redirects_to_login(app, client):
    do_setup(client)
    fresh = TestClient(app)
    resp = fresh.get("/tasks", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/login")


def test_login_wrong_password_then_correct(app, client):
    do_setup(client)
    fresh = TestClient(app)
    bad = fresh.post(
        "/login",
        data={"username": "admin", "password": "wrong-password", "next": "/"},
        follow_redirects=False,
    )
    assert bad.status_code == 401
    assert "用户名或密码错误" in bad.text
    do_login(fresh)
    resp = fresh.get("/")
    assert resp.status_code == 200


def test_logout_redirects_to_login(client):
    do_setup(client)
    resp = client.post("/logout", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/login")
    resp = client.get("/", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/login")


# ---------------------------------------------------------------------------
# 任务 CRUD
# ---------------------------------------------------------------------------

def test_task_create_defaults_dry_run_and_disabled(client):
    do_setup(client)
    task_id = create_task(client)
    listing = client.get("/tasks")
    assert "测试任务" in listing.text
    assert "已停用" in listing.text
    assert "演练" in listing.text

    edit = client.get(f"/tasks/{task_id}/edit")
    assert edit.status_code == 200
    assert checkbox_checked(edit.text, "dry_run") is True
    assert checkbox_checked(edit.text, "enabled") is False


def test_task_update_and_delete(client):
    do_setup(client)
    task_id = create_task(client)
    resp = client.post(
        f"/tasks/{task_id}",
        data={
            "name": "改名后的任务",
            "watch_dir": "/tmp/watch2",
            "target_root": "/tmp/media2",
            "strm_root": "/tmp/media2",
            "category_rules": '{"movie": "电影"}',
            "flags_present": "1",
            "enabled": "1",
            "use_ai": "1",
            "delete_empty_dir": "1",
        },
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text
    listing = client.get("/tasks")
    assert "改名后的任务" in listing.text
    assert "已停用" not in listing.text

    edit = client.get(f"/tasks/{task_id}/edit")
    assert checkbox_checked(edit.text, "enabled") is True
    assert checkbox_checked(edit.text, "dry_run") is False

    resp = client.post(f"/tasks/{task_id}/delete", follow_redirects=False)
    assert resp.status_code == 303
    listing = client.get("/tasks")
    assert "改名后的任务" not in listing.text


def test_task_create_invalid_rules_rejected(client):
    do_setup(client)
    resp = client.post(
        "/tasks",
        data={
            "name": "坏规则任务",
            "watch_dir": "/tmp/watch",
            "target_root": "/tmp/media",
            "category_rules": "not-json",
        },
        follow_redirects=False,
    )
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]


# ---------------------------------------------------------------------------
# 设置：密钥不回显 / 改密码
# ---------------------------------------------------------------------------

def test_settings_secret_not_echoed(app, client):
    do_setup(client)
    secret = "SECRET-TMDB-KEY-98765"
    resp = client.post(
        "/settings",
        data={
            "tmdb_api_key": secret,
            "ai_base_url": "https://example.invalid/v1",
            "ai_model": "fake-model",
            "poll_interval_sec": "120",
            "max_files_per_run": "20",
        },
        follow_redirects=False,
    )
    assert resp.status_code == 303, resp.text
    page = client.get("/settings")
    assert page.status_code == 200
    assert secret not in page.text
    assert "已设置" in page.text
    assert "fake-model" in page.text
    # 密钥确实已保存（经 SettingsStore 读取，不出现在页面中）
    assert app.state.settings.get_secret("tmdb_api_key") == secret


def test_settings_secret_blank_keeps_existing(app, client):
    do_setup(client)
    client.post("/settings", data={"tmdb_api_key": "KEEP-ME-123"}, follow_redirects=False)
    client.post("/settings", data={"tmdb_api_key": ""}, follow_redirects=False)
    assert app.state.settings.get_secret("tmdb_api_key") == "KEEP-ME-123"


def test_change_password(app, client):
    do_setup(client)
    bad = client.post(
        "/settings/password",
        data={"current_password": "nope-nope", "new_password": "newpass456",
              "confirm_password": "newpass456"},
        follow_redirects=False,
    )
    assert bad.status_code == 303
    assert "err=" in bad.headers["location"]

    ok = client.post(
        "/settings/password",
        data={"current_password": PASSWORD, "new_password": "newpass456",
              "confirm_password": "newpass456"},
        follow_redirects=False,
    )
    assert ok.status_code == 303
    assert "err=" not in ok.headers["location"]

    client.post("/logout", follow_redirects=False)
    fresh = TestClient(app)
    do_login(fresh, password="newpass456")
    assert fresh.get("/").status_code == 200


# ---------------------------------------------------------------------------
# 识别测试（假客户端 + 假 recognize）
# ---------------------------------------------------------------------------

def test_recognize_page_three_segments(app, client, monkeypatch):
    do_setup(client)

    parsed = SimpleNamespace(
        title="Test Movie", year=2024, season=None, episode=None,
        media_type_hint="movie", resolution="1080p", source="WEB-DL",
        release_group="GRP", raw="Test.Movie.2024.1080p.WEB-DL-GRP.mkv",
    )
    ai_result = {"title": "测试电影", "year": 2024, "media_type": "movie"}
    match = SimpleNamespace(
        id=12345, title="测试电影", original_title="Test Movie", year=2024,
        media_type="movie", genre_ids=[18], origin_country=["US"], popularity=10.5,
    )
    recognition = SimpleNamespace(
        parsed=parsed, ai_result=ai_result, match=match, confidence=0.92,
        used_ai=True, season=None, episode=None, note="假识别结果",
    )

    async def fake_recognize(file_name, folder_hint, tmdb, ai, use_ai=True):
        assert tmdb is not None
        assert ai is not None
        return recognition

    class FakeTMDB:
        def __init__(self, api_key):
            self.api_key = api_key

    class FakeAI:
        def __init__(self, base_url, model, api_key):
            self.base_url, self.model, self.api_key = base_url, model, api_key

    monkeypatch.setattr(main, "recognize", fake_recognize)
    monkeypatch.setattr(main, "TMDBClient", FakeTMDB)
    monkeypatch.setattr(main, "AIClient", FakeAI)
    monkeypatch.setattr(main, "parse_filename", lambda name, hint="": parsed)
    monkeypatch.setattr(main, "extract_tmdb_hint", lambda name, hint="": None)
    monkeypatch.setattr(main, "category_for", lambda match, rules: "电影")
    monkeypatch.setattr(
        main, "build_target_relpath",
        lambda match, season, episode, ext, subdir: "电影/测试电影 (2024)/Test.Movie.2024.1080p.mkv",
    )

    app.state.settings.set_secret("tmdb_api_key", "fake-tmdb-key")
    app.state.settings.set_secret("ai_api_key", "fake-ai-key")
    app.state.settings.set("ai_base_url", "https://example.invalid/v1")
    app.state.settings.set("ai_model", "fake-model")

    resp = client.post(
        "/recognize",
        data={"file_name": "Test.Movie.2024.1080p.WEB-DL-GRP.mkv",
              "folder_hint": "", "use_ai": "1"},
    )
    assert resp.status_code == 200, resp.text
    assert "规则解析结果" in resp.text
    assert "AI 解析结果" in resp.text
    assert "TMDB 匹配结果" in resp.text
    assert "Test Movie" in resp.text
    assert "测试电影" in resp.text
    assert "12345" in resp.text
    assert "92%" in resp.text
    assert "目标路径预览" in resp.text
    assert "电影/测试电影 (2024)/Test.Movie.2024.1080p.mkv" in resp.text


def test_recognize_page_without_tmdb_config_prompts_settings(client):
    do_setup(client)
    resp = client.post(
        "/recognize",
        data={"file_name": "Some.Movie.2023.720p.mkv", "folder_hint": ""},
    )
    assert resp.status_code == 200
    assert "规则解析结果" in resp.text
    assert "设置页" in resp.text


# ---------------------------------------------------------------------------
# 扫描 + 历史 + 重试（兜底 watcher / 核心 watcher 均应满足宽松断言）
# ---------------------------------------------------------------------------

def test_scan_creates_history_and_retry(client, tmp_path, monkeypatch):
    do_setup(client)
    # 核心 watcher 用真实 TMDB 客户端时注入空结果假实现，保持离线确定性
    try:
        import app.watcher as watcher_mod

        class EmptyTMDB:
            def __init__(self, api_key=""):
                self.api_key = api_key

            async def search_tv(self, title, year=None):
                return []

            async def search_movie(self, title, year=None):
                return []

            async def get_tv(self, tmdb_id):
                return None

            async def get_movie(self, tmdb_id):
                return None

        monkeypatch.setattr(watcher_mod, "TMDBClient", EmptyTMDB)
    except Exception:
        pass

    watch = tmp_path / "watch"
    watch.mkdir()
    (watch / "Unknown.Movie.2020.1080p.mkv").write_bytes(b"fake-video")
    target = tmp_path / "media"
    target.mkdir()

    task_id = create_task(
        client, name="扫描任务", watch_dir=str(watch), target_root=str(target),
    )
    # 核心稳定性门槛：首次扫描只记录文件状态，第二次扫描才处理
    first = client.post(f"/tasks/{task_id}/scan", follow_redirects=False)
    assert first.status_code == 303, first.text
    resp = client.post(f"/tasks/{task_id}/scan", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    assert "msg=" in resp.headers["location"]

    history = client.get("/history")
    assert history.status_code == 200
    assert "Unknown.Movie.2020.1080p.mkv" in history.text

    m = re.search(r"/history/(\d+)/retry", history.text)
    if m:
        retry = client.post(f"/history/{m.group(1)}/retry", follow_redirects=False)
        assert retry.status_code == 303, retry.text
        history2 = client.get("/history")
        assert "Unknown.Movie.2020.1080p.mkv" in history2.text


def test_history_delete_and_clear(app, client):
    do_setup(client)
    db = app.state.db
    hid1 = db.add_history(file_name="a.mkv", status="success", title="A")
    hid2 = db.add_history(file_name="b.mkv", status="failed", title="B")
    page = client.get("/history")
    assert page.status_code == 200
    assert "一键清空" in page.text
    assert f"/history/{hid1}/delete" in page.text
    resp = client.post(f"/history/{hid1}/delete", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    assert db.get_history(hid1) is None
    assert db.get_history(hid2) is not None
    resp = client.post("/history/clear", follow_redirects=False)
    assert resp.status_code == 303, resp.text
    assert db.count_history() == 0
    resp = client.post(f"/history/{hid2}/delete", follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]


def test_history_rename_preview_and_execute(app, client, tmp_path):
    do_setup(client)
    watch = tmp_path / "watch"
    media = tmp_path / "media"
    strm_root = tmp_path / "strm"
    watch.mkdir()
    task_id = create_task(
        client,
        name="重命名任务",
        watch_dir=str(watch),
        target_root=str(media),
        strm_root=str(strm_root),
        category_rules='[{"media_type":"tv","subdir":"动漫"}]',
    )

    old_target = (
        media / "动漫" / "沧元图 (2023) {tmdb-229192}"
        / "Season 1" / "沧元图.S01E107.mkv"
    )
    old_strm = (
        strm_root / "动漫" / "沧元图 (2023) {tmdb-229192}"
        / "Season 1" / "沧元图.S01E107.strm"
    )
    old_target.parent.mkdir(parents=True)
    old_strm.parent.mkdir(parents=True)
    old_target.write_bytes(b"fake-video")
    old_strm.write_text(str(old_target), encoding="utf-8")

    recognition = {
        "match": {
            "id": 229192,
            "title": "沧元图",
            "original_title": "Cang Yuan Tu",
            "year": 2023,
            "media_type": "tv",
            "genre_ids": [16],
            "origin_country": ["CN"],
            "popularity": 1.0,
        },
        "season": 1,
        "episode": 107,
        "note": "测试归档",
    }
    history_id = app.state.db.add_history(
        task_id=task_id,
        source_path=str(watch / "沧元图 第107集.mkv"),
        file_name="沧元图 第107集.mkv",
        status="success",
        recognition_json=json.dumps(recognition, ensure_ascii=False),
        tmdb_id=229192,
        title="沧元图",
        season=1,
        episode=107,
        target_path=str(old_target),
        strm_path=str(old_strm),
        used_ai=0,
        error="",
    )

    page = client.get(f"/history/{history_id}/rename")
    assert page.status_code == 200, page.text
    assert "归档重命名" in page.text
    assert "沧元图.S01E107.mkv" in page.text

    form = {
        "title": "沧元图修正",
        "year": "2023",
        "tmdb_id": "999001",
        "media_type": "tv",
        "season": "1",
        "episode": "108",
    }
    preview = client.post(
        f"/history/{history_id}/rename",
        data={**form, "action": "preview"},
    )
    assert preview.status_code == 200, preview.text
    assert "可执行" in preview.text
    assert "沧元图修正.S01E108.mkv" in preview.text
    assert old_target.exists()

    execute = client.post(
        f"/history/{history_id}/rename",
        data={**form, "action": "execute"},
        follow_redirects=False,
    )
    assert execute.status_code == 303, execute.text
    assert execute.headers["location"].startswith("/history?msg=")

    new_target = (
        media / "动漫" / "沧元图修正 (2023) {tmdb-999001}"
        / "Season 1" / "沧元图修正.S01E108.mkv"
    )
    new_strm = (
        strm_root / "动漫" / "沧元图修正 (2023) {tmdb-999001}"
        / "Season 1" / "沧元图修正.S01E108.strm"
    )
    assert not old_target.exists()
    assert not old_strm.exists()
    assert new_target.read_bytes() == b"fake-video"
    assert new_strm.read_text(encoding="utf-8") == str(new_target)

    updated = app.state.db.get_history(history_id)
    assert updated["title"] == "沧元图修正"
    assert updated["tmdb_id"] == 999001
    assert updated["episode"] == 108
    assert updated["target_path"] == str(new_target)
    assert updated["strm_path"] == str(new_strm)


def test_dashboard_shows_watcher_state(client):
    do_setup(client)
    resp = client.get("/")
    assert resp.status_code == 200
    assert "守卫状态" in resp.text
    assert "已关闭" in resp.text  # 测试以 start_watcher=False 启动


def test_history_page_compact_cards(app, client):
    do_setup(client)
    db = app.state.db
    task_id = db.create_task({"name": "t", "watch_dir": "/w", "target_root": "/t",
                              "strm_root": "/s", "enabled": 1})
    db.add_history(task_id=task_id, file_name="a.mkv", status="success",
                   title="测试片", season=1, episode=2,
                   target_path="/CloudNAS/媒体/测试片 (2026)/Season 1/a.mkv")
    page = client.get("/history")
    assert page.status_code == 200
    assert 'class="rec-list"' in page.text
    assert "测试片 · S01E02" in page.text or "S01E02" in page.text
