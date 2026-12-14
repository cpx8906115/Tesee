"""媒体服务端网页端与设置中心集成测试（v1.2.0）。

覆盖：设置中心「媒体服务端（自建）」分组保存、媒体库/媒体用户 CRUD、
扫描触发、Emby 数据迁移预检/导入报告、/media 首页/库/详情/播放页、
字幕 WebVTT 转发、侧边栏入口与静态版本号。

数据经核心契约 db.ms_* 造数（ms_create_library/ms_create_user/
ms_upsert_item/ms_upsert_playstate/ms_replace_subtitles）；Emby 导入
端点用假 runtime（按契约签名）+ 迷你 Emby library.db 夹具验证报告渲染，
核心 runtime 落盘后其自身导入逻辑由核心测试覆盖。
"""
from __future__ import annotations

import re
import sqlite3
import sys
import time
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.settings_center import verify_password  # noqa: E402

PASSWORD = "password123"
STATIC_VERSION = "20261214-4"
TICKS = 10_000_000


@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD, "confirm": PASSWORD},
            follow_redirects=False,
        )
        assert resp.status_code == 303, resp.text
        yield c


def raw_setting(app, key: str) -> str:
    row = app.state.db.query_one("SELECT value FROM settings WHERE key=?", (key,))
    return "" if row is None or row["value"] is None else str(row["value"])


def make_library(app, name: str = "电影", path: str = "/media/电影",
                 lib_type: str = "movies") -> int:
    return int(app.state.db.ms_create_library(
        {"name": name, "path": path, "lib_type": lib_type}))


def make_user(app, name: str = "davide", password: str = "secret123") -> int:
    from app.settings_center import hash_password

    return int(app.state.db.ms_create_user(
        {"name": name, "password_hash": hash_password(password)}))


def make_item(app, library_id: int, name: str, item_type: str = "movie",
              **extra) -> int:
    data = {
        "library_id": library_id,
        "type": item_type,
        "name": name,
        "path": f"/media/电影/{name}.strm" if item_type in ("movie", "episode")
        else f"/media/电影/{name}",
        "added_at": "2026-12-10 00:00:00",
    }
    data.update(extra)
    return int(app.state.db.ms_upsert_item(data))


class FakeMediaRuntime:
    """按核心契约签名的假 runtime：扫描/Emby 导入报告。"""

    port = 8140

    def __init__(self) -> None:
        self.scanned: list[int] = []
        self.import_calls: list[dict] = []

    def scan_library_async(self, library_id):
        self.scanned.append(int(library_id))
        return {"state": "running", "library_id": int(library_id)}

    def scan_status(self):
        return {"state": "idle"}

    def _report(self, emby_db_path, dry_run: bool) -> dict:
        conn = sqlite3.connect(str(emby_db_path))
        try:
            count = conn.execute(
                "SELECT COUNT(*) FROM TypedBaseItems").fetchone()[0]
        finally:
            conn.close()
        return {
            "dry_run": dry_run,
            "libraries": [{"name": "电影", "items": count,
                           "play_states": 2, "images": count}],
            "totals": {"items": count, "play_states": 2,
                       "image_hit_rate": "100%"},
            "unmapped": [{"name": "孤儿条目", "reason": "路径不存在"}],
            "warnings": ["示例警告"],
        }

    def emby_import_report(self, emby_db_path, metadata_dir=None):
        return self._report(emby_db_path, dry_run=True)

    def import_emby(self, emby_db_path, metadata_dir=None,
                    target_user=None, dry_run=False):
        self.import_calls.append({
            "path": str(emby_db_path), "metadata_dir": metadata_dir,
            "target_user": target_user, "dry_run": dry_run})
        return self._report(emby_db_path, dry_run=dry_run)


def make_mini_emby_db(path: Path, items: int = 3) -> Path:
    """迷你 Emby library.db 夹具：TypedBaseItems + VirtualFolders。"""
    conn = sqlite3.connect(str(path))
    conn.execute(
        "CREATE TABLE TypedBaseItems (Id INTEGER PRIMARY KEY, Name TEXT, "
        "Type TEXT, Path TEXT, ProductionYear INTEGER, Overview TEXT)")
    conn.execute(
        "CREATE TABLE VirtualFolders (Name TEXT, CollectionType TEXT, "
        "Locations TEXT)")
    conn.execute(
        "INSERT INTO VirtualFolders VALUES ('电影', 'movies', '[\"/emby\"]')")
    for i in range(items):
        conn.execute(
            "INSERT INTO TypedBaseItems (Name, Type, Path, ProductionYear, "
            "Overview) VALUES (?, ?, ?, ?, ?)",
            (f"Emby 电影 {i}", "Movie", f"/emby/{i}.mkv", 2020 + i, "简介"))
    conn.commit()
    conn.close()
    return path


# ---------------------------------------------------------------------------
# 设置中心：媒体服务端分组
# ---------------------------------------------------------------------------

def test_settings_media_server_group_renders(client):
    html = client.get("/settings").text
    assert 'id="media-server"' in html
    # 顶层导航指向「常用」组，媒体服务端节锚点保留在组内
    assert 'href="#group-common"' in html
    assert "媒体服务端（自建）" in html
    # 设置中心只保留服务配置 + 面板入口（2026-12-11 整合）
    assert 'action="/settings/media-server/save"' in html
    for field in ("media_server_enabled", "media_server_port",
                  "media_server_name"):
        assert f'name="{field}"' in html, field
    assert 'href="/media-server"' in html
    for gone in ("/settings/media-server/libraries",
                 "/settings/media-server/users",
                 "/settings/media-server/import/dry-run",
                 "/settings/media-server/api-keys"):
        assert f'action="{gone}"' not in html, gone
    # 管理块统一在媒体服务端面板
    panel = client.get("/media-server").text
    for action in ("/settings/media-server/libraries",
                   "/settings/media-server/import/dry-run"):
        assert f'action="{action}"' in panel or f'formaction="{action}"' in panel, action
    for field in ("emby_db_path", "metadata_dir", "target_user"):
        assert f'name="{field}"' in panel, field
    assert "/data/emby-import/library.db" in panel
    assert "Emby 数据迁移" in panel
    assert "预检（dry-run）" in panel and "正式导入" in panel


def test_settings_media_server_save(app, client):
    resp = client.post(
        "/settings/media-server/save",
        data={"media_server_enabled": "1", "media_server_port": "8141",
              "media_server_name": "客厅影院"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert raw_setting(app, "media_server_enabled") == "1"
    assert raw_setting(app, "media_server_port") == "8141"
    assert raw_setting(app, "media_server_name") == "客厅影院"
    assert raw_setting(app, "media_server_id")  # 首次保存自动生成
    location = resp.headers["location"]
    assert "#media-server" in location
    from urllib.parse import unquote

    assert "重启" in unquote(location)  # 端口变更提示重启生效

    # 关闭开关：checkbox 未勾选即 0
    resp = client.post(
        "/settings/media-server/save",
        data={"media_server_port": "8141", "media_server_name": "客厅影院"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert raw_setting(app, "media_server_enabled") == "0"

    # 非法端口被拒绝且不落库
    resp = client.post(
        "/settings/media-server/save",
        data={"media_server_enabled": "1", "media_server_port": "99999",
              "media_server_name": "x"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    assert raw_setting(app, "media_server_port") == "8141"


def test_media_library_crud(app, client):
    resp = client.post(
        "/settings/media-server/libraries",
        data={"name": "电影", "path": "/media/电影", "lib_type": "movies"},
        follow_redirects=False)
    assert resp.status_code == 303
    libraries = app.state.db.ms_list_libraries()
    assert len(libraries) == 1
    lib_id = libraries[0]["id"]
    assert libraries[0]["name"] == "电影"
    assert libraries[0]["lib_type"] == "movies"

    html = client.get("/media-server").text
    assert f'action="/media-server/libraries/{lib_id}/scan"' in html
    assert f'action="/settings/media-server/libraries/{lib_id}/delete"' in html
    assert f'action="/settings/media-server/libraries/{lib_id}/update"' in html

    resp = client.post(
        f"/settings/media-server/libraries/{lib_id}/update",
        data={"name": "电影库", "path": "/media/电影2", "lib_type": "mixed"},
        follow_redirects=False)
    assert resp.status_code == 303
    updated = app.state.db.ms_get_library(lib_id)
    assert updated["name"] == "电影库" and updated["lib_type"] == "mixed"

    # 空名称被拒绝
    resp = client.post(
        "/settings/media-server/libraries",
        data={"name": "", "path": "/media/x", "lib_type": "movies"},
        follow_redirects=False)
    assert "err=" in resp.headers["location"]

    resp = client.post(
        f"/settings/media-server/libraries/{lib_id}/delete",
        follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.db.ms_list_libraries() == []


def test_media_user_crud_and_password(app, client):
    resp = client.post(
        "/media-server/users",
        data={"name": "davide", "password": "secret123"},
        follow_redirects=False)
    assert resp.status_code == 303
    users = app.state.db.ms_list_users()
    assert len(users) == 1
    user = users[0]
    assert user["name"] == "davide"
    assert verify_password("secret123", user["password_hash"])
    assert not verify_password("wrong-pass", user["password_hash"])

    html = client.get("/media-server").text
    assert "davide" in html
    assert "secret123" not in html
    assert user["password_hash"] not in html  # 页面不回显哈希

    resp = client.post(
        f"/media-server/users/{user['id']}/password",
        data={"password": "newpass456"}, follow_redirects=False)
    assert resp.status_code == 303
    updated = app.state.db.ms_get_user(user["id"])
    assert verify_password("newpass456", updated["password_hash"])
    assert not verify_password("secret123", updated["password_hash"])

    # 面板保护最后一个媒体用户：先建第二个再删第一个
    client.post("/media-server/users",
                data={"name": "second", "password": "secret456"},
                follow_redirects=False)
    resp = client.post(
        f"/media-server/users/{user['id']}/delete",
        follow_redirects=False)
    assert resp.status_code == 303
    assert [u["name"] for u in app.state.db.ms_list_users()] == ["second"]


def test_media_library_scan_uses_runtime(app, client):
    lib_id = make_library(app)
    fake = FakeMediaRuntime()
    app.state.mediaserver = fake
    resp = client.post(
        f"/settings/media-server/libraries/{lib_id}/scan",
        follow_redirects=False)
    assert resp.status_code == 303
    assert fake.scanned == [lib_id]
    assert "err=" not in resp.headers["location"]


def test_media_library_scan_without_runtime(app, client):
    lib_id = make_library(app)
    app.state.mediaserver = None
    resp = client.post(
        f"/settings/media-server/libraries/{lib_id}/scan",
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]


def test_settings_auto_scan_hours_save(app, client):
    html = client.get("/settings").text
    assert 'name="media_auto_scan_hours"' in html
    assert "自动扫描间隔" in html
    assert "上次自动扫描" in html
    resp = client.post(
        "/settings/media-server/save",
        data={"media_server_enabled": "1", "media_server_port": "8140",
              "media_server_name": "Tesee", "media_auto_scan_hours": "12"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert raw_setting(app, "media_auto_scan_hours") == "12"
    # 非可选间隔被拒绝且不落库
    resp = client.post(
        "/settings/media-server/save",
        data={"media_server_enabled": "1", "media_server_port": "8140",
              "media_server_name": "Tesee", "media_auto_scan_hours": "7"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    assert raw_setting(app, "media_auto_scan_hours") == "12"


def test_settings_image_size_mode_save(app, client):
    html = client.get("/settings").text
    assert 'name="media_image_size_mode"' in html
    assert "图片尺寸模式" in html
    resp = client.post(
        "/settings/media-server/save",
        data={"media_server_enabled": "1", "media_server_port": "8140",
              "media_server_name": "Tesee",
              "media_image_size_mode": "original"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert raw_setting(app, "media_image_size_mode") == "original"
    # 非可选模式被拒绝且不落库
    resp = client.post(
        "/settings/media-server/save",
        data={"media_server_enabled": "1", "media_server_port": "8140",
              "media_server_name": "Tesee",
              "media_image_size_mode": "huge"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    assert raw_setting(app, "media_image_size_mode") == "original"


def test_settings_api_key_lifecycle(app, client):
    html = client.get("/media-server").text
    assert "API Key" in html
    assert 'action="/media-server/api-keys"' in html

    resp = client.post(
        "/media-server/api-keys",
        data={"name": "下载整理工具"}, follow_redirects=False)
    assert resp.status_code == 303
    keys = app.state.db.ms_list_api_keys()
    assert len(keys) == 1 and keys[0]["name"] == "下载整理工具"
    key_id = keys[0]["id"]

    # 明文仅在生成后的首次页面显示一次
    html = client.get("/media-server").text
    match = re.search(r"明文（仅显示一次）：<code>([^<]+)</code>", html)
    assert match, "生成后应显示一次明文"
    raw_key = match.group(1)
    assert app.state.db.ms_api_key_valid(raw_key) is not None
    html2 = client.get("/media-server").text
    assert raw_key not in html2
    # 哈希也不回显
    stored = app.state.db.query_one(
        "SELECT key_hash FROM ms_api_keys WHERE id=?", (key_id,))
    assert stored["key_hash"] not in html2

    # 空名称被拒绝
    resp = client.post(
        "/media-server/api-keys",
        data={"name": ""}, follow_redirects=False)
    assert "err=" in resp.headers["location"]

    # 吊销后失效
    resp = client.post(
        f"/media-server/api-keys/{key_id}/revoke",
        follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.db.ms_api_key_valid(raw_key) is None
    html3 = client.get("/media-server").text
    # 吊销即删除：列表不再展示已吊销 Key
    assert "已吊销" not in html3
    assert app.state.db.ms_list_api_keys() == []


# ---------------------------------------------------------------------------
# Emby 数据迁移
# ---------------------------------------------------------------------------

def test_emby_import_dry_run_report(app, client, tmp_path):
    fake = FakeMediaRuntime()
    app.state.mediaserver = fake
    emby_db = make_mini_emby_db(tmp_path / "library.db", items=3)
    resp = client.post(
        "/settings/media-server/import/dry-run",
        data={"emby_db_path": str(emby_db), "metadata_dir": "",
              "target_user": ""},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    html = client.get("/media-server").text
    assert "预检报告" in html
    assert "孤儿条目" in html and "示例警告" in html
    assert re.search(r"条目</span>\s*<strong>3</strong>", html)
    assert fake.import_calls == []  # dry-run 不正式导入


def test_emby_import_runs_in_background(app, client, tmp_path):
    fake = FakeMediaRuntime()
    app.state.mediaserver = fake
    user_id = make_user(app)
    emby_db = make_mini_emby_db(tmp_path / "library.db", items=2)
    resp = client.post(
        "/settings/media-server/import",
        data={"emby_db_path": str(emby_db),
              "metadata_dir": str(tmp_path / "metadata"),
              "target_user": "davide"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    deadline = time.time() + 10
    status = {}
    while time.time() < deadline:
        status = client.get("/settings/media-server/import/status").json()
        if status.get("has_report") and not status.get("running"):
            break
        time.sleep(0.1)
    assert status.get("has_report") is True
    assert fake.import_calls and fake.import_calls[0]["dry_run"] is False
    assert fake.import_calls[0]["target_user"] == "davide"
    html = client.get("/media-server").text
    assert "导入结果报告" in html
    assert "导入的用户无密码" in html


def test_emby_import_dry_run_real_runtime(app, client, tmp_path):
    """真实 runtime 预检：核心迷你 Emby 夹具 -> 报告数字渲染到媒体面板。"""
    from tests.test_mediaserver_import import build_emby_fixture

    runtime = app.state.mediaserver
    assert runtime is not None and hasattr(runtime, "emby_import_report")
    config, emby_db = build_emby_fixture(tmp_path)
    resp = client.post(
        "/settings/media-server/import/dry-run",
        data={"emby_db_path": str(emby_db),
              "metadata_dir": str(config / "metadata"),
              "target_user": ""},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    html = client.get("/media-server").text
    assert "预检报告" in html
    assert re.search(r"电影</span>\s*<strong>1</strong>", html)
    assert re.search(r"剧集</span>\s*<strong>1</strong>", html)
    assert re.search(r"集</span>\s*<strong>2</strong>", html)
    assert re.search(r"播放状态</span>\s*<strong>2</strong>", html)
    assert re.search(r"图片命中率</span>\s*<strong>50%</strong>", html)
    # dry-run 不写数据
    assert app.state.db.ms_list_libraries() == []


def test_emby_import_real_runtime_end_to_end(app, client, tmp_path):
    """真实 runtime 正式导入：后台完成、库与用户落库、报告呈现。"""
    from tests.test_mediaserver_import import build_emby_fixture

    config, emby_db = build_emby_fixture(tmp_path)
    resp = client.post(
        "/settings/media-server/import",
        data={"emby_db_path": str(emby_db),
              "metadata_dir": str(config / "metadata"),
              "target_user": ""},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    deadline = time.time() + 30
    status = {}
    while time.time() < deadline:
        status = client.get("/settings/media-server/import/status").json()
        if status.get("has_report") and not status.get("running"):
            break
        time.sleep(0.2)
    assert status.get("has_report") is True, status
    assert not status.get("error")
    libraries = app.state.db.ms_list_libraries()
    assert {lib["name"] for lib in libraries} >= {"电影", "剧集"}
    users = app.state.db.ms_list_users()
    assert users and all(not u["password_hash"] for u in users)
    html = client.get("/media-server").text
    assert "导入结果报告" in html and "已导入" in html
    assert "未设密码" in html
    # 导入后媒体库首页可见
    home = client.get("/media").text
    assert "电影" in home


def test_emby_import_without_runtime(app, client, tmp_path):
    app.state.mediaserver = None
    emby_db = make_mini_emby_db(tmp_path / "library.db")
    resp = client.post(
        "/settings/media-server/import/dry-run",
        data={"emby_db_path": str(emby_db)},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]


# ---------------------------------------------------------------------------
# /media 网页端
# ---------------------------------------------------------------------------

@pytest.fixture()
def media_data(app):
    lib_id = make_library(app)
    user_id = make_user(app)
    movie_id = make_item(
        app, lib_id, "测试电影", year=2024, overview="电影简介文本",
        genres=["剧情", "科幻"], community_rating=8.6,
        runtime_ticks=7200 * TICKS)
    app.state.db.ms_upsert_playstate(
        user_id, movie_id, position_ticks=3600 * TICKS, played=False)
    series_id = make_item(
        app, lib_id, "测试剧集", item_type="series", year=2023,
        overview="剧集简介")
    season_id = make_item(
        app, lib_id, "第 1 季", item_type="season", parent_id=series_id,
        season_no=1)
    ep1 = make_item(
        app, lib_id, "第一集", item_type="episode", parent_id=season_id,
        season_no=1, episode_no=1, runtime_ticks=2400 * TICKS)
    ep2 = make_item(
        app, lib_id, "第二集", item_type="episode", parent_id=season_id,
        season_no=1, episode_no=2, runtime_ticks=2400 * TICKS)
    app.state.db.ms_upsert_playstate(user_id, ep1, played=True, play_count=1)
    return {"lib": lib_id, "user": user_id, "movie": movie_id,
            "series": series_id, "season": season_id, "ep1": ep1, "ep2": ep2}


def test_media_home_renders(app, client, media_data):
    resp = client.get("/media")
    assert resp.status_code == 200
    html = resp.text
    assert "电影" in html  # 库卡片
    assert "继续观看" in html and "测试电影" in html
    assert "最近添加" in html
    assert 'style="width:50%"' in html  # 继续观看进度条
    assert f'href="/media/libraries/{media_data["lib"]}"' in html


def test_media_library_search_and_pagination(app, client, media_data):
    lib_id = media_data["lib"]
    for i in range(70):
        make_item(app, lib_id, f"批量电影 {i:02d}", year=2000 + i)
    resp = client.get(f"/media/libraries/{lib_id}")
    assert resp.status_code == 200
    assert "共 72 个条目" in resp.text  # 70 批量 + 测试电影 + 测试剧集
    assert "page=2" in resp.text
    # 无限滚动：哨兵 + IntersectionObserver + 首屏已加载 60
    assert 'id="media-load-sentinel"' in resp.text
    assert 'data-start="60"' in resp.text
    assert 'data-total="72"' in resp.text
    assert "IntersectionObserver" in resp.text
    assert "/media/api/libraries/" in resp.text
    # JSON 接口第二页返回剩余 12 条
    api = client.get(
        f"/media/api/libraries/{lib_id}?start=60&limit=60").json()
    assert api["total"] == 72
    assert len(api["items"]) == 12
    assert "poster_url" in api["items"][0] and "playstate" in api["items"][0]
    resp = client.get(f"/media/libraries/{lib_id}?page=2")
    assert resp.status_code == 200
    assert "第 2 / 2 页" in resp.text
    resp = client.get(f"/media/libraries/{lib_id}?q=测试电")
    assert resp.status_code == 200
    assert "测试电影" in resp.text
    assert "批量电影" not in resp.text


def test_media_item_detail_movie(app, client, media_data):
    resp = client.get(f"/media/items/{media_data['movie']}")
    assert resp.status_code == 200
    html = resp.text
    assert "测试电影" in html and "电影简介文本" in html
    assert "2024" in html
    assert "科幻" in html and "剧情" in html  # 流派
    assert "8.6" in html  # 评分
    assert f'href="/media/play/{media_data["movie"]}"' in html
    assert "继续播放" in html


def test_media_item_detail_series(app, client, media_data):
    resp = client.get(f"/media/items/{media_data['series']}")
    assert resp.status_code == 200
    html = resp.text
    assert "第 1 季" in html
    assert "第一集" in html and "第二集" in html
    assert "已播" in html
    assert f'href="/media/play/{media_data["ep1"]}"' in html


def test_media_play_page(app, client, media_data, tmp_path):
    srt = tmp_path / "movie.zh.srt"
    srt.write_text("1\n00:00:01,000 --> 00:00:03,000\n你好世界\n",
                   encoding="utf-8")
    app.state.db.ms_replace_subtitles(media_data["movie"], [
        {"path": str(srt), "language": "zh-CN", "codec": "srt"}])
    resp = client.get(f"/media/play/{media_data['movie']}")
    assert resp.status_code == 200
    html = resp.text
    assert "<video" in html
    assert f'src="/media/stream/{media_data["movie"]}"' in html
    assert f'poster="/media/api/items/{media_data["movie"]}/image/Primary"' in html
    assert 'data-resume-seconds="3600' in html
    assert f'/media/api/items/" + encodeURIComponent(itemId) + "/progress' in html
    assert "<track" in html
    assert f'src="/media/subtitles/{media_data["movie"]}/0"' in html
    assert 'srclang="zh-CN"' in html

    resp = client.get(f"/media/subtitles/{media_data['movie']}/0")
    assert resp.status_code == 200
    assert resp.headers["content-type"].startswith("text/vtt")
    assert resp.text.startswith("WEBVTT")
    assert "00:00:01.000 --> 00:00:03.000" in resp.text
    assert "你好世界" in resp.text


def test_media_play_next_episode(app, client, media_data):
    resp = client.get(f"/media/play/{media_data['ep1']}")
    assert resp.status_code == 200
    assert f'href="/media/play/{media_data["ep2"]}"' in resp.text


def test_media_missing_item_redirects(app, client, media_data):
    resp = client.get("/media/items/999999", follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].startswith("/media")


def test_media_requires_login(app):
    with TestClient(app) as anon:
        resp = anon.get("/media", follow_redirects=False)
        assert resp.status_code == 303
        assert resp.headers["location"].startswith(("/setup", "/login"))


def test_sidebar_media_entries_and_static_version(client):
    html = client.get("/media").text
    assert 'href="/media"' in html
    assert 'href="/settings#media-server"' in html
    assert "媒体库" in html and "媒体服务端" in html
    assert f"/static/app.css?v={STATIC_VERSION}" in html
    assert f"/static/app.js?v={STATIC_VERSION}" in html
    from app import __version__ as _v
    assert f'data-app-version="{_v}"' in html


def test_media_genre_similar_version_ui(app, client, media_data):
    """第 1 批子任务 B 前端：流派 chips / 相似推荐 / 选版本 / 编码预判。"""
    lib_html = client.get(f"/media/libraries/{media_data['lib']}").text
    assert 'id="media-genre-bar"' in lib_html
    assert "按流派筛选" in lib_html
    assert "/genres" in lib_html  # facet 接口
    assert "media-genre-chip" in lib_html
    assert 'name="genre"' in lib_html  # 搜索时保留流派

    item_html = client.get(f"/media/items/{media_data['movie']}").text
    assert 'id="media-similar"' in item_html
    assert "相似推荐" in item_html
    assert 'id="media-detail-playability"' in item_html
    assert 'id="media-detail-versions"' in item_html
    assert "/media/api/items/" in item_html

    play_html = client.get(f"/media/play/{media_data['movie']}").text
    assert 'id="media-version-bar"' in play_html
    assert "选择播放版本" in play_html
    assert 'id="media-playability"' in play_html
    assert "media_source_id" in play_html or "source" in play_html
    assert "浏览器不可播" in play_html
    assert "canPlayType" in play_html
