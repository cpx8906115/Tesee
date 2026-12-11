"""设置中心重构测试：分组渲染 / 旧路由跳转 / 分组保存往返 / 门控语义。

口径：
- /settings 单页多分组（锚点导航），网盘登录入口在设置页内；
- 旧入口 GET 303 跳转到对应分组锚点；
- 保存走同一 SettingsStore、键名不变，敏感键加密落库且页面不回显；
- 门控语义不变：auto_unlock=0 或上限 0 时引擎 unlock_gate_status 拒绝解锁。
"""
from __future__ import annotations

import re
import sys
from pathlib import Path

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.tesee.engine.subs import SubsEngine  # noqa: E402

PASSWORD = "test-pass-123"

GROUP_ANCHORS = (
    "security", "pan-accounts", "media", "downloader",
    "notify", "playback", "system",
)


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


def checkbox_checked(html: str, field: str) -> bool:
    m = re.search(rf'<input[^>]*name="{field}"[^>]*>', html)
    assert m, f"未找到字段 {field}"
    return "checked" in m.group(0)


# ---------------------------------------------------------------------------
# 分组渲染
# ---------------------------------------------------------------------------

def test_settings_center_renders_all_groups(client):
    resp = client.get("/settings")
    assert resp.status_code == 200
    html = resp.text
    for anchor in GROUP_ANCHORS:
        assert f'id="{anchor}"' in html, f"缺少分组锚点 {anchor}"
    # 顶层分组导航（2026-12-11 整合：5 组，订阅/PT 已迁出设置中心）
    for group in ("group-common", "group-notify", "group-media",
                  "group-transfer", "group-system"):
        assert f'id="{group}"' in html, f"缺少顶层分组 {group}"
        assert f'href="#{group}"' in html, f"缺少分组导航 {group}"
    # 各分组关键字段
    for field in (
        "new_username", "current_password", "new_password",          # 账户与安全
        "tmdb_api_key", "emby_url", "emby_api_key", "ai_base_url",   # 媒体服务
        "ai_model", "ai_api_key", "opensubtitles_api_key",
        "qb_url", "qb_username", "qb_password", "qb_archive_enabled",  # 下载器
        "tg_bot_token", "tg_chat_id", "tg_notify_enabled",           # 通知
        "tg_notify_archive", "tg_notify_fail_302",
        "ua_strategy", "url_cache_expire", "drive_min_interval_sec",  # 播放
        "tesee_scheduler_enabled", "poll_interval_sec", "log_level",  # 系统
        "hdhaven_app_id", "jying_username", "p123_username",         # 网盘账号
    ):
        assert f'name="{field}"' in html, f"设置页缺少字段 {field}"
    # 分组保存端点
    for action in ("/settings/security", "/settings/media", "/settings/downloader",
                   "/settings/notify", "/settings/playback",
                   "/settings/system"):
        assert f'action="{action}"' in html, f"缺少分组保存表单 {action}"
    # 订阅设置已迁到追更「追更设置」页，设置中心不再含订阅/PT 节
    assert 'id="subs"' not in html and 'id="pt-sites"' not in html
    assert 'action="/settings/subs"' not in html
    subs_html = client.get("/tesee/subs/settings").text
    for field in ("auto_unlock", "unlock_daily_max", "unlock_max_per_run",
                  "daily_briefing_time", "tg_notify_daily_briefing"):
        assert f'name="{field}"' in subs_html, f"追更设置页缺少字段 {field}"
    assert 'action="/settings/subs"' in subs_html


def test_settings_center_pan_login_entries(client):
    html = client.get("/settings").text
    # 115 二维码入口
    assert 'id="p115-qr-start"' in html
    assert "扫码登录" in html
    assert 'href="/p115"' in html
    # 光鸭短信四步：手机号 -> 发送验证码 -> 验证码 -> 短信登录
    for element_id in ("guangya-phone", "guangya-sms-code",
                       "guangya-sms-send", "guangya-sms-login"):
        assert f'id="{element_id}"' in html, f"缺少光鸭短信元素 {element_id}"
    # 123 短信 + 账号密码
    for element_id in ("p123-sms-phone", "p123-sms-code", "p123-sms-send",
                       "p123-sms-login", "p123-password-login"):
        assert f'id="{element_id}"' in html, f"缺少 123 登录元素 {element_id}"
    # 光鸭 / 123 扫码与 HDHaven 绑定、聚影登录
    assert 'data-qr-box="guangya"' in html
    assert 'data-qr-box="p123"' in html
    assert 'href="/oauth/hdhaven/start"' in html
    assert 'action="/settings/pan/jying/login"' in html
    # 网盘状态文案
    for text in ("115 网盘", "光鸭云盘", "123 云盘", "积分资源站", "聚影"):
        assert text in html


def test_nav_single_settings_entry(client):
    html = client.get("/settings").text
    assert "设置中心" in html
    # 设置页内有分组锚点条；侧边栏不再重复挂分区锚点（瘦身，
    # 顶栏网盘状态点的 /settings#pan-accounts 深链除外）
    assert 'href="#group-common"' in html
    assert 'href="/settings#media"' not in html
    assert 'href="/settings#security"' not in html
    # 导航不再保留旧设置页入口（测试端点 data-mp-test 不算导航链接）
    assert 'href="/mp/settings"' not in html
    assert 'href="/playback/settings"' not in html
    assert 'href="/tesee/settings"' not in html
    assert 'href="/tesee/accounts"' not in html
    assert 'href="/accounts"' not in html


# ---------------------------------------------------------------------------
# 旧路由跳转
# ---------------------------------------------------------------------------

@pytest.mark.parametrize("path,expected", [
    ("/accounts", "/settings#pan-accounts"),
    ("/playback/settings", "/settings#playback"),
    ("/mp/settings", "/settings#media"),
    ("/tesee/accounts", "/settings#pan-accounts"),
    ("/tesee/settings", "/tesee/subs/settings"),
])
def test_legacy_settings_routes_redirect(client, path, expected):
    resp = client.get(path, follow_redirects=False)
    assert resp.status_code == 303, (path, resp.status_code)
    location = resp.headers["location"]
    assert location.endswith(expected), (path, location)


def test_legacy_redirect_preserves_msg(client):
    resp = client.get("/accounts?msg=hello", follow_redirects=False)
    assert resp.status_code == 303
    assert "msg=hello" in resp.headers["location"]
    assert resp.headers["location"].endswith("#pan-accounts")


# ---------------------------------------------------------------------------
# 分组保存往返
# ---------------------------------------------------------------------------

def test_media_save_roundtrip_and_secret_encrypted(app, client):
    secret = "TMDB-SECRET-XYZ"
    resp = client.post("/settings/media", data={
        "tmdb_api_key": secret,
        "ai_base_url": "https://example.invalid/v1",
        "ai_model": "fake-model",
        "ai_api_key": "AI-SECRET-1",
        "emby_url": "http://127.0.0.1:8096",
        "emby_api_key": "EMBY-SECRET-1",
        "opensubtitles_api_key": "OS-SECRET-1",
        "opensubtitles_username": "os-user",
        "subtitle_provider": "opensubtitles",
        "subtitle_daily_max": "15",
        "subtitle_languages": "zh-CN,en",
        "subtitle_interval_sec": "3",
        "subtitle_auto_hour": "4",
        "mp_discover_douban_enabled": "1",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].endswith("#media")
    settings = app.state.settings
    assert settings.get_secret("tmdb_api_key") == secret
    assert settings.get("ai_model") == "fake-model"
    assert settings.get("subtitle_daily_max") == "15"
    # 敏感键加密落库：原始值是 enc: 密文且不含明文
    for key, plain in (("tmdb_api_key", secret), ("ai_api_key", "AI-SECRET-1"),
                       ("emby_api_key", "EMBY-SECRET-1"),
                       ("opensubtitles_api_key", "OS-SECRET-1")):
        raw = raw_setting(app, key)
        assert raw.startswith("enc:"), key
        assert plain not in raw, key
    # 页面不回显明文，但显示已设置
    page = client.get("/settings")
    assert secret not in page.text and "OS-SECRET-1" not in page.text
    assert "已设置" in page.text
    assert "fake-model" in page.text
    # 留空不修改已有密钥
    client.post("/settings/media", data={"tmdb_api_key": "", "ai_model": "m2"},
                follow_redirects=False)
    assert settings.get_secret("tmdb_api_key") == secret
    assert settings.get("ai_model") == "m2"


def test_downloader_save_roundtrip(app, client):
    resp = client.post("/settings/downloader", data={
        "qb_url": "http://127.0.0.1:9090",
        "qb_username": "qbuser",
        "qb_password": "QB-SECRET-1",
        "qb_download_dir": "/tmp/dl",
        "qb_archive_enabled": "1",
        "qb_archive_task_id": "0",
        "qb_poll_interval_sec": "45",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].endswith("#downloader")
    settings = app.state.settings
    assert settings.get("qb_username") == "qbuser"
    assert settings.get_secret("qb_password") == "QB-SECRET-1"
    assert raw_setting(app, "qb_password").startswith("enc:")
    assert settings.get("qb_archive_enabled") == "1"
    assert settings.get("qb_poll_interval_sec") == "45"
    assert "QB-SECRET-1" not in client.get("/settings").text


def test_notify_save_roundtrip(app, client):
    resp = client.post("/settings/notify", data={
        "tg_bot_token": "TG-SECRET-1",
        "tg_chat_id": "123456789",
        "tg_allowed_user_ids": "123456789",
        "tg_notify_enabled": "1",
        "tg_notify_archive": "1",
        "tg_notify_fail_302": "1",
        # tg_notify_unlock 不传 = 关
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].endswith("#notify")
    settings = app.state.settings
    assert settings.get_secret("tg_bot_token") == "TG-SECRET-1"
    assert raw_setting(app, "tg_bot_token").startswith("enc:")
    assert settings.get("tg_chat_id") == "123456789"
    assert settings.get("tg_notify_archive") == "1"
    assert settings.get("tg_notify_unlock") == "0"
    page = client.get("/settings")
    assert checkbox_checked(page.text, "tg_notify_archive")
    assert not checkbox_checked(page.text, "tg_notify_unlock")
    assert "TG-SECRET-1" not in page.text


def test_playback_save_roundtrip(app, client):
    resp = client.post("/settings/playback", data={
        "url_cache_expire": "900", "ua_strategy": "fixed", "ua_fixed": "FixedUA",
        "drive_min_interval_sec": "0.5", "tg_notify_fail_302": "1",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].endswith("#playback")
    settings = app.state.settings
    assert settings.get("url_cache_expire") == "900"
    assert settings.get("ua_strategy") == "fixed"
    assert settings.get("ua_fixed") == "FixedUA"
    assert settings.get("drive_min_interval_sec") == "0.5"
    assert settings.get("tg_notify_fail_302") == "1"
    # 运行时缓存时长同步（与旧播放设置保存一致）
    assert app.state.redia.url_cache.default_expire == 900


def test_system_save_roundtrip(app, client):
    resp = client.post("/settings/system", data={
        "tesee_scheduler_enabled": "1",
        "poll_interval_sec": "120",
        "max_files_per_run": "30",
        "log_level": "DEBUG",
        "log_retention_days": "14",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].endswith("#system")
    settings = app.state.settings
    assert settings.get("tesee_scheduler_enabled") == "1"
    assert settings.get("poll_interval_sec") == "120"
    assert settings.get("max_files_per_run") == "30"
    assert settings.get("log_level") == "DEBUG"
    assert settings.get("log_retention_days") == "14"
    # 非法轮询间隔被拒绝
    bad = client.post("/settings/system", data={
        "poll_interval_sec": "5", "max_files_per_run": "30",
        "log_level": "INFO", "log_retention_days": "14",
    }, follow_redirects=False)
    assert "err=" in bad.headers["location"]
    assert settings.get("poll_interval_sec") == "120"


def test_pan_account_saves_encrypted(app, client):
    resp = client.post("/settings/pan/hdhaven/save", data={
        "hdhaven_app_id": "app-1", "hdhaven_app_key": "HDH-SECRET-1",
        "hdhaven_api_base": "https://hdhaven.com/api/openapi/v1",
        "hdhaven_daily_max": "200",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].endswith("#pan-accounts")
    assert app.state.settings.get_secret("hdhaven_app_key") == "HDH-SECRET-1"
    assert raw_setting(app, "hdhaven_app_key").startswith("enc:")

    client.post("/settings/pan/jying/save", data={
        "jying_username": "user1", "jying_password": "JY-SECRET-1",
    }, follow_redirects=False)
    assert app.state.settings.get_secret("jying_password") == "JY-SECRET-1"

    client.post("/settings/pan/p123/save", data={
        "p123_username": "p123user", "p123_password": "P123-SECRET-1",
    }, follow_redirects=False)
    assert app.state.settings.get("p123_username") == "p123user"
    assert app.state.settings.get_secret("p123_password") == "P123-SECRET-1"

    client.post("/settings/pan/guangya/token", data={
        "guangya_refresh_token": "GY-SECRET-1",
    }, follow_redirects=False)
    assert app.state.settings.get_secret("guangya_refresh_token") == "GY-SECRET-1"

    page = client.get("/settings")
    for secret in ("HDH-SECRET-1", "JY-SECRET-1", "P123-SECRET-1", "GY-SECRET-1"):
        assert secret not in page.text


# ---------------------------------------------------------------------------
# 门控语义不变
# ---------------------------------------------------------------------------

def test_subs_gate_semantics_unchanged(app, client):
    settings = app.state.settings
    engine = SubsEngine(app.state.db, settings)

    # auto_unlock 未勾选 + 每日上限 0：保存后引擎仍拒绝解锁
    resp = client.post("/settings/subs", data={
        "unlock_daily_max": "0", "unlock_max_per_run": "3",
        "unlock_max_points_per_item": "5", "unlock_min_balance_reserve": "20",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "checkin_enabled": "1",
        "daily_briefing_time": "08:30", "tg_notify_daily_briefing": "1",
        # auto_unlock 不传 = 未勾选
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert resp.headers["location"].split("?")[0] == "/tesee/subs/settings"
    assert settings.get("auto_unlock") == "0"
    assert settings.get("unlock_daily_max") == "0"
    assert settings.get("daily_briefing_time") == "08:30"
    gate_open, reason = engine.unlock_gate_status()
    assert gate_open is False
    assert reason
    page = client.get("/tesee/subs/settings")
    assert "暂停" in page.text

    # 开启自动解锁并设置上限：门控打开
    resp = client.post("/settings/subs", data={
        "auto_unlock": "1", "unlock_daily_max": "20", "unlock_max_per_run": "3",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "daily_briefing_time": "09:00",
    }, follow_redirects=False)
    assert resp.status_code == 303
    gate_open, _ = engine.unlock_gate_status()
    assert gate_open is True

    # 单轮上限 0 同样暂停
    client.post("/settings/subs", data={
        "auto_unlock": "1", "unlock_daily_max": "20", "unlock_max_per_run": "0",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "daily_briefing_time": "09:00",
    }, follow_redirects=False)
    gate_open, reason = engine.unlock_gate_status()
    assert gate_open is False
    assert "单轮" in reason


# ---------------------------------------------------------------------------
# 账户与安全 + 旧端点兼容
# ---------------------------------------------------------------------------

def test_security_change_username_and_password(app, client):
    bad = client.post("/settings/security", data={
        "new_username": "alice", "current_password": "wrong-pass",
    }, follow_redirects=False)
    assert "err=" in bad.headers["location"]
    assert app.state.settings.get("web_username") == "admin"

    ok = client.post("/settings/security", data={
        "new_username": "alice", "current_password": PASSWORD,
        "new_password": "newpass456", "confirm_password": "newpass456",
    }, follow_redirects=False)
    assert ok.status_code == 303
    assert "err=" not in ok.headers["location"]
    assert app.state.settings.get("web_username") == "alice"

    client.post("/logout", follow_redirects=False)
    fresh = TestClient(app)
    login = fresh.post("/login", data={
        "username": "alice", "password": "newpass456", "next": "/",
    }, follow_redirects=False)
    assert login.status_code == 303
    assert fresh.get("/settings").status_code == 200


def test_legacy_settings_endpoints_still_work(app, client):
    resp = client.post("/settings", data={
        "tmdb_api_key": "LEGACY-SECRET-1", "ai_model": "legacy-model",
        "poll_interval_sec": "120", "max_files_per_run": "20",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get_secret("tmdb_api_key") == "LEGACY-SECRET-1"
    assert app.state.settings.get("ai_model") == "legacy-model"

    bad = client.post("/settings/password", data={
        "current_password": "nope-nope", "new_password": "newpass456",
        "confirm_password": "newpass456",
    }, follow_redirects=False)
    assert bad.status_code == 303
    assert "err=" in bad.headers["location"]

    ok = client.post("/settings/password", data={
        "current_password": PASSWORD, "new_password": "newpass456",
        "confirm_password": "newpass456",
    }, follow_redirects=False)
    assert ok.status_code == 303
    assert "err=" not in ok.headers["location"]


def test_legacy_post_endpoints_still_save(app, client):
    """旧 POST 保存端点保留兼容（键名与语义不变），保存后落到设置中心。"""
    resp = client.post("/mp/settings", data={
        "opensubtitles_api_key": "OS-LEGACY-1", "qb_password": "QB-LEGACY-1",
        "qb_url": "http://127.0.0.1:9090", "subtitle_provider": "opensubtitles",
        "subtitle_daily_max": "20", "tg_notify_subtitle": "1",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get_secret("opensubtitles_api_key") == "OS-LEGACY-1"

    resp = client.post("/playback/settings", data={
        "url_cache_expire": "700", "ua_strategy": "client",
        "drive_min_interval_sec": "0.4",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get("url_cache_expire") == "700"

    resp = client.post("/tesee/settings", data={
        "unlock_daily_max": "0", "unlock_max_per_run": "3",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13",
    }, follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get("auto_unlock") == "0"


# ---------------------------------------------------------------------------
# 字幕 / 下载页只读状态
# ---------------------------------------------------------------------------

def test_subtitles_and_downloads_pages_readonly_config(client):
    subs = client.get("/mp/subtitles")
    assert subs.status_code == 200
    assert 'name="opensubtitles_api_key"' not in subs.text
    assert 'name="opensubtitles_password"' not in subs.text
    assert 'href="/settings#media"' in subs.text

    downloads = client.get("/mp/downloads")
    assert downloads.status_code == 200
    assert 'name="qb_password"' not in downloads.text
    assert 'name="qb_username"' not in downloads.text
    assert 'href="/settings#downloader"' in downloads.text


def test_settings_requires_login(app):
    fresh = TestClient(app)
    resp = fresh.get("/settings", follow_redirects=False)
    assert resp.status_code in (303, 307)
    assert "/login" in resp.headers["location"] or "/setup" in resp.headers["location"]


def test_spawn_background_holds_strong_reference():
    import asyncio

    from app.settings_center import _BACKGROUND_TASKS, _spawn_background

    async def main():
        done = []

        async def job():
            await asyncio.sleep(0.01)
            done.append(True)

        task = _spawn_background(job())
        assert task in _BACKGROUND_TASKS
        await task
        assert done == [True]
        assert task not in _BACKGROUND_TASKS

    asyncio.run(main())
