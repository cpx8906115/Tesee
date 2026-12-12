"""TG 收链接转存机器人测试：链接解析、非管理员/群聊忽略、重复链接
去重、成功/死链/限流回复、offset 持久化、归档触发、设置面板。"""

from __future__ import annotations

import json
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.main import create_app
from app.tesee.clients.tg import BotRunner, TelegramClient, tg_state_get
from app.tesee.engine.links import parse_share_links
from app.tg_link_bot import TgLinkBotService, humanize_failure

PASSWORD = "password123"
ADMIN_ID = 123456789


class FakeEngine:
    def __init__(self, results=None):
        self.calls: list = []
        self.results = results or {}

    async def transfer_link(self, link, source="", notify=True, **kw):
        self.calls.append((link, source, notify))
        outcome = self.results.get(link.pan, ("ok", "ok", "转存成功"))
        ok = outcome[0] == "ok"
        return SimpleNamespace(
            ok=ok, status=outcome[1], detail=outcome[2],
            error="" if ok else outcome[2], landed_names=[])


class FakeCoordinator:
    def __init__(self, results=None):
        self.calls: list = []
        self.results = results if results is not None else [{
            "status": "success", "file_name": "新片.mkv",
            "target_path": "/CloudNAS/光鸭云盘/电影/新片.mkv",
        }]

    async def trigger(self, task_id, source="", wait=False):
        self.calls.append((task_id, source, wait))
        return {"status": "done", "results": list(self.results)}


@pytest.fixture()
def bot_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def bot_settings(bot_db, tmp_path):
    store = SettingsStore(bot_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    store.set("tg_link_bot_enabled", "1")
    store.set("tg_admin_ids", str(ADMIN_ID))
    store.set_secret("tg_bot_token", "test-token")
    return store


def make_service(bot_db, bot_settings, engine=None, coordinator=None):
    bot_db.create_task({
        "name": "GY", "watch_dir": "/CloudNAS/光鸭云盘/来自：分享",
        "target_root": "/CloudNAS/光鸭云盘/电影", "enabled": 1,
        "dry_run": 0})
    bot_db.create_task({
        "name": "115open", "watch_dir": "/CloudNAS/115open/sylink",
        "target_root": "/CloudNAS/115open/电影", "enabled": 1,
        "dry_run": 0})
    return TgLinkBotService(
        bot_db, bot_settings,
        transfer_engine=engine or FakeEngine(),
        archive_trigger=coordinator or FakeCoordinator(),
        archive_settle_sec=0)


def private_msg(text, user_id=ADMIN_ID, chat_type="private"):
    return {
        "message_id": 1,
        "from": {"id": user_id},
        "chat": {"id": user_id, "type": chat_type},
        "text": text,
    }


class ReplyCollector:
    def __init__(self):
        self.replies: list[tuple] = []

    async def __call__(self, chat_id, text, buttons=None):
        self.replies.append((chat_id, text))

    @property
    def texts(self) -> list[str]:
        return [t for _c, t in self.replies]


# ---------------------------------------------------------------------------
# 链接解析
# ---------------------------------------------------------------------------

def test_parse_share_links_variants():
    links = parse_share_links(
        "看这个 https://115.com/s/swabc123?password=xy12 好片")
    assert len(links) == 1
    assert links[0].pan == "115"
    assert links[0].code == "xy12"
    links = parse_share_links("https://115.com/s/swabc123")
    assert links[0].pan == "115" and links[0].code == ""
    links = parse_share_links(
        "光鸭 https://www.guangyapan.com/s/abc123 还有 "
        "123 https://www.123pan.com/s/xyz789 提取码 abcd")
    pans = [link.pan for link in links]
    assert "guangya" in pans and "123" in pans
    links = parse_share_links("混排：https://115.com/s/a1 和 "
                              "https://www.guangyapan.com/s/b2 结束")
    assert len(links) == 2
    assert parse_share_links("没有链接的文本") == []


# ---------------------------------------------------------------------------
# 权限与消息处理
# ---------------------------------------------------------------------------

async def test_non_admin_and_group_ignored(bot_db, bot_settings):
    engine = FakeEngine()
    service = make_service(bot_db, bot_settings, engine=engine)
    replies = ReplyCollector()
    handled = await service.handle_message(
        private_msg("https://115.com/s/abc", user_id=111), replies)
    assert handled is True
    assert replies.texts == []
    handled = await service.handle_message(
        private_msg("https://115.com/s/abc", chat_type="group"), replies)
    assert handled is True
    assert replies.texts == []
    assert engine.calls == []


async def test_no_link_replies_help(bot_db, bot_settings):
    service = make_service(bot_db, bot_settings)
    replies = ReplyCollector()
    await service.handle_message(private_msg("你好"), replies)
    assert len(replies.texts) == 1
    assert "收链接转存" in replies.texts[0]
    replies2 = ReplyCollector()
    await service.handle_message(private_msg("/start"), replies2)
    assert "收链接转存" in replies2.texts[0]


async def test_transfer_success_triggers_archive(bot_db, bot_settings):
    engine = FakeEngine()
    coordinator = FakeCoordinator()
    service = make_service(
        bot_db, bot_settings, engine=engine, coordinator=coordinator)
    replies = ReplyCollector()
    await service.handle_message(
        private_msg("https://www.guangyapan.com/s/gy123"), replies)
    assert replies.texts[0].startswith("收到 1 条链接，转存中")
    assert "转存成功" in replies.texts[1]
    assert "已归档" in replies.texts[1]
    assert "/CloudNAS/光鸭云盘/电影/新片.mkv" in replies.texts[1]
    assert len(engine.calls) == 1
    assert engine.calls[0][2] is False  # 引擎通知被抑制，机器人自带回复
    assert len(coordinator.calls) == 1
    assert coordinator.calls[0][1] == "tg"
    recent = json.loads(bot_settings.get("tg_link_bot_recent"))
    assert recent[0]["status"] == "ok"


async def test_multi_link_processed_each(bot_db, bot_settings):
    engine = FakeEngine()
    service = make_service(bot_db, bot_settings, engine=engine)
    replies = ReplyCollector()
    await service.handle_message(
        private_msg("https://115.com/s/a1?password=zz "
                    "https://www.guangyapan.com/s/b2"), replies)
    assert "收到 2 条链接" in replies.texts[0]
    assert len(engine.calls) == 2
    assert len(replies.texts) == 3


async def test_exists_dedupe_reply(bot_db, bot_settings):
    engine = FakeEngine(results={"115": ("ok", "exists", "已转存过")})
    service = make_service(bot_db, bot_settings, engine=engine)
    replies = ReplyCollector()
    await service.handle_message(
        private_msg("https://115.com/s/dup1"), replies)
    assert "已转存过" in replies.texts[1]


async def test_dead_link_and_throttle_replies(bot_db, bot_settings):
    engine = FakeEngine(results={
        "115": ("fail", "invalid_link", "分享已失效"),
        "guangya": ("fail", "failed", "请求过于频繁 429"),
    })
    service = make_service(bot_db, bot_settings, engine=engine)
    replies = ReplyCollector()
    await service.handle_message(
        private_msg("https://115.com/s/dead1"), replies)
    assert "链接已失效或提取码错误" in replies.texts[1]
    replies2 = ReplyCollector()
    await service.handle_message(
        private_msg("https://www.guangyapan.com/s/gy9"), replies2)
    assert "网盘限流" in replies2.texts[1]
    assert humanize_failure("needs_login", "") .startswith("网盘未登录")


async def test_archive_dry_run_reply(bot_db, bot_settings):
    coordinator = FakeCoordinator(results=[{
        "status": "dry_run", "file_name": "新片.mkv",
        "target_path": "/CloudNAS/光鸭云盘/电影/新片.mkv",
    }])
    service = make_service(
        bot_db, bot_settings, coordinator=coordinator)
    replies = ReplyCollector()
    await service.handle_message(
        private_msg("https://www.guangyapan.com/s/gy123"), replies)
    assert "预演模式仅计划" in replies.texts[1]


async def test_enabled_requires_admins(bot_db, bot_settings):
    service = make_service(bot_db, bot_settings)
    assert service.enabled() is True
    bot_settings.set("tg_admin_ids", "")
    bot_settings.set("tg_allowed_user_ids", "")
    assert service.enabled() is False
    bot_settings.set("tg_allowed_user_ids", str(ADMIN_ID))
    assert service.enabled() is True  # 回落命令白名单
    bot_settings.set("tg_link_bot_enabled", "0")
    assert service.enabled() is False


# ---------------------------------------------------------------------------
# BotRunner 集成：offset 持久化防重复
# ---------------------------------------------------------------------------

class FakeTgClient(TelegramClient):
    def __init__(self, settings, updates):
        super().__init__(settings)
        self._updates = updates
        self.sent: list[tuple] = []
        self.offsets_seen: list = []

    async def get_updates(self, offset=None, timeout=25):
        self.offsets_seen.append(offset)
        batch, self._updates = self._updates, []
        return batch

    async def send_message(self, text, chat_id=None, buttons=None,
                           disable_notification=False):
        self.sent.append((chat_id, text))
        return {"message_id": len(self.sent)}


async def test_botrunner_offset_persistence(bot_db, bot_settings):
    service = make_service(bot_db, bot_settings)
    update = {"update_id": 41, "message": private_msg("你好")}
    tg = FakeTgClient(bot_settings, [update])
    runner = BotRunner(
        settings=bot_settings, db=bot_db, tg_client=tg,
        link_bot=service)
    assert await runner.poll_once(timeout=1) == 1
    assert int(tg_state_get(bot_db, "last_update_id", 0)) == 42
    assert tg.sent and "收链接转存" in tg.sent[0][1]
    # 第二轮轮询带上持久化 offset，不重复处理
    assert await runner.poll_once(timeout=1) == 0
    assert tg.offsets_seen[-1] == 42
    assert bot_settings.get("tg_link_bot_last_poll_at")


async def test_botrunner_disabled_falls_back(bot_db, bot_settings):
    bot_settings.set("tg_link_bot_enabled", "0")
    bot_settings.set("tg_chat_id", str(ADMIN_ID))  # 旧流程白名单回落
    service = make_service(bot_db, bot_settings)
    tg = FakeTgClient(bot_settings, [])
    runner = BotRunner(
        settings=bot_settings, db=bot_db, tg_client=tg,
        link_bot=service)
    await runner.handle_update(
        {"update_id": 7, "message": private_msg("/start")})
    assert tg.sent and "Tesee 机器人" in tg.sent[0][1]  # 旧帮助文案


# ---------------------------------------------------------------------------
# 设置面板
# ---------------------------------------------------------------------------

@pytest.fixture()
def app(tmp_path):
    return create_app(tmp_path / "data", start_watcher=False)


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        resp = c.post(
            "/setup",
            data={"username": "admin", "password": PASSWORD,
                  "confirm": PASSWORD},
            follow_redirects=False)
        assert resp.status_code == 303, resp.text
        yield c


def test_settings_link_bot_panel(app, client):
    html = client.get("/settings").text
    assert 'name="tg_link_bot_enabled"' in html
    assert 'name="tg_admin_ids"' in html
    assert "收链接转存机器人" in html
    resp = client.post(
        "/settings/notify",
        data={
            "tg_bot_token": "", "tg_chat_id": str(ADMIN_ID),
            "tg_allowed_user_ids": "",
            "tg_link_bot_present": "1",
            "tg_link_bot_enabled": "1",
            "tg_admin_ids": str(ADMIN_ID),
            "tg_notify_enabled": "1",
        }, follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert app.state.settings.get("tg_link_bot_enabled") == "1"
    assert app.state.settings.get("tg_admin_ids") == str(ADMIN_ID)
    # 非数字管理员 ID 被拒绝
    resp = client.post(
        "/settings/notify",
        data={
            "tg_link_bot_present": "1", "tg_admin_ids": "abc",
        }, follow_redirects=False)
    assert "err=" in resp.headers["location"]


def test_settings_tg_recent_clear_and_time_format(app, client):
    import json as _json

    app.state.settings.set("tg_link_bot_recent", _json.dumps([
        {"at": "2026-12-10T16:12:47+08:00", "pan": "guangya",
         "status": "failed", "text": "光鸭转存失败示例"},
        {"at": "2026-12-10T15:55:19+08:00", "pan": "115",
         "status": "ok", "text": "115 转存成功示例"},
    ], ensure_ascii=False))
    app.state.settings.set(
        "tg_link_bot_last_poll_at", "2026-12-12T10:30:00+08:00")
    html = client.get("/settings").text
    # 时间本地格式 MM-DD HH:MM:SS，不输出 ISO 原串
    from datetime import datetime

    expect = datetime.fromisoformat(
        "2026-12-10T16:12:47+08:00").astimezone().strftime("%m-%d %H:%M:%S")
    assert expect in html
    # TG 转存区块不输出 ISO 原串（审计区展示原始 JSON 值不在此列）
    tg_block = html[html.index("最近 TG 转存"):html.index("启用 Telegram 通知")]
    assert "2026-12-10T16:12:47" not in tg_block
    expect_poll = datetime.fromisoformat(
        "2026-12-12T10:30:00+08:00").astimezone().strftime("%m-%d %H:%M:%S")
    assert expect_poll in html
    # 一键清理按钮带条数
    assert "一键清理（2）" in html
    assert "/settings/notify/tg-recent/clear" in html
    resp = client.post("/settings/notify/tg-recent/clear",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get("tg_link_bot_recent") == "[]"
    html = client.get("/settings").text
    assert "最近 TG 转存" not in html
