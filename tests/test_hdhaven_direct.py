"""HDHaven 直达转存测试：识别、选资源、解锁门控、TG 确认流程、网页确认。"""

from __future__ import annotations

from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import Database
from app.hdhaven_direct import (
    DirectCandidate, HDHavenDirectService, select_candidate,
)
from app.main import create_app
from app.tesee.engine.links import HDHavenTarget, parse_hdhaven_targets
from app.tg_link_bot import TgLinkBotService

PASSWORD = "password123"
ADMIN_ID = 123456789
GY_SLUG = "59e827f7-a44d-43cb-aa82-8ba550e56f1d"

POST_TEXT = """[欧美电影 · 光鸭网盘]《自由之声》 (2023)
2160p · REMUX · HEVC · DTS 字幕：简中
简介：联邦探员蒂姆·巴拉德在把一个小男孩从残忍的儿童拐卖犯罪中解救出来之后，得知男孩的姐姐同样被拐。

👤 分享人：kiritowlz233 #9
🎬 TMDB：678512
📦 大小：53.47 GB
📝 字幕：简中

🔗 直达链接

🏷 标签：#欧美电影 #光鸭网盘 #自由之声 #2160p #蓝光原盘_REMUX #SDR #字幕简中"""


# ---------------------------------------------------------------------------
# 识别
# ---------------------------------------------------------------------------

def test_parse_post_text():
    targets = parse_hdhaven_targets(POST_TEXT)
    assert len(targets) == 1
    target = targets[0]
    assert target.tmdb_id == "678512"
    assert target.pan_pref == "guangya"
    assert target.title_hint == "自由之声"
    assert target.media_type_hint == "movie"
    assert "2160P" in target.quality_hints
    assert "REMUX" in target.quality_hints


def test_parse_hdhaven_url_and_bare_slug():
    targets = parse_hdhaven_targets(
        f"看这个 https://hdhaven.com/resources/{GY_SLUG} 好片")
    assert len(targets) == 1
    assert targets[0].slug == GY_SLUG
    targets = parse_hdhaven_targets("https://www.hdhaven.com/post/imp-3794ab8f2e8ab400d4a615c01bda?x=1")
    assert targets[0].slug == "imp-3794ab8f2e8ab400d4a615c01bda"
    targets = parse_hdhaven_targets(GY_SLUG)
    assert targets[0].slug == GY_SLUG
    # 非 HDHaven 链接不产出目标
    assert parse_hdhaven_targets("https://115.com/s/abc123") == []
    assert parse_hdhaven_targets("普通聊天文本") == []


def test_parse_115_post_pref():
    targets = parse_hdhaven_targets("《某剧》S01E01 TMDB: 12345 115网盘 1080p")
    assert targets[0].tmdb_id == "12345"
    assert targets[0].pan_pref == "p115"
    assert targets[0].media_type_hint == "tv"


# ---------------------------------------------------------------------------
# 选资源
# ---------------------------------------------------------------------------

def test_select_candidate_pan_pref_and_ed2k_skip():
    target = HDHavenTarget(tmdb_id="678512", pan_pref="guangya",
                           quality_hints=("2160P", "REMUX"))
    cands = [
        DirectCandidate(slug="imp-ed2k", pan="ed2k", res="2160p",
                        quality_text="2160p REMUX"),
        DirectCandidate(slug="p115-1080", pan="p115", res="1080p",
                        quality_text="1080p"),
        DirectCandidate(slug="gy-2160", pan="guangya", res="2160p",
                        quality_text="2160p REMUX", size_text="53.47 GB"),
        DirectCandidate(slug="gy-720", pan="guangya", res="720p",
                        quality_text="720p"),
    ]
    assert select_candidate(cands, target).slug == "gy-2160"
    # 只有 ed2k 时无可用资源
    assert select_candidate(cands[:1], target) is None
    # 无偏好时光鸭优先于 115
    no_pref = HDHavenTarget(tmdb_id="1")
    assert select_candidate(cands[1:3], no_pref).slug == "gy-2160"


# ---------------------------------------------------------------------------
# 服务流程（mock HDHaven + 转存引擎）
# ---------------------------------------------------------------------------

class FakeHDHaven:
    def __init__(self, *, detail=None, search_items=None, points=322,
                 unlock_points_after=None):
        self.detail = detail or {}
        self.search_items = search_items or []
        self.points = points
        self.unlock_points_after = unlock_points_after
        self.unlock_calls: list = []
        self.detail_calls: list = []

    async def resource_detail(self, slug):
        self.detail_calls.append(slug)
        return self.detail

    async def search(self, sub, media_type="", include_unlocked=False):
        return list(self.search_items)

    async def profile(self, fresh=False):
        return {"points": self.points}

    async def unlock(self, candidate, max_points=None):
        self.unlock_calls.append((candidate.slug, max_points))
        after = self.unlock_points_after
        if after is None:
            after = self.points - int(getattr(candidate, "points", 0) or 0)
        return SimpleNamespace(
            link="https://www.guangyapan.com/s/gyfree123",
            pan_type="guangya", points_before=self.points,
            points_after=after, status="ok")


class FakeEngine:
    def __init__(self, ok=True):
        self.calls: list = []
        self.ok = ok

    async def transfer_link(self, link, target_pan=None, source="",
                            unlock_id=None, notify=True, **kw):
        self.calls.append((link, target_pan, source, unlock_id))
        return SimpleNamespace(
            ok=self.ok, status="ok" if self.ok else "failed",
            detail="转存成功" if self.ok else "网络错误",
            error="" if self.ok else "网络错误")


@pytest.fixture()
def svc_db(tmp_path):
    database = Database(tmp_path / "test.db")
    yield database
    database.close()


@pytest.fixture()
def svc_settings(svc_db, tmp_path):
    store = SettingsStore(svc_db, CredentialCipher(tmp_path))
    store.seed_defaults()
    return store


def make_service(svc_db, svc_settings, hdhaven, engine=None):
    return HDHavenDirectService(
        svc_db, svc_settings, hdhaven_client=hdhaven,
        transfer_engine=engine or FakeEngine())


async def test_free_direct_transfer_by_slug(svc_db, svc_settings):
    hd = FakeHDHaven(detail={
        "slug": GY_SLUG, "title": "自由之声", "pan_type": "guangya",
        "unlock_points": 0, "share_size": "53.47 GB",
        "video_resolution": ["2160p"]})
    engine = FakeEngine()
    service = make_service(svc_db, svc_settings, hd, engine)
    result = await service.execute(HDHavenTarget(slug=GY_SLUG))
    assert result.status == "ok"
    assert result.pan == "guangya"
    assert result.points_cost == 0
    assert len(hd.unlock_calls) == 1
    assert engine.calls[0][1] == "guangya"
    # 台账：unlock_log 与 transfers 均落库，detail 含 slug 与积分
    unlocks = svc_db.query_all("SELECT * FROM tesee_unlock_log")
    assert len(unlocks) == 1
    assert unlocks[0]["slug"] == GY_SLUG
    transfers = svc_db.query_all("SELECT * FROM tesee_transfers")
    assert len(transfers) == 1
    assert transfers[0]["pan"] == "guangya"
    assert GY_SLUG in transfers[0]["detail"]
    assert "积分消耗 0" in transfers[0]["detail"]


async def test_tmdb_post_selects_guangya(svc_db, svc_settings):
    items = [
        SimpleNamespace(slug="imp-ed2k1", title="自由之声", pan_type="ed2k",
                        points=0, res="2160p", size_text="", raw={}),
        SimpleNamespace(slug=GY_SLUG, title="自由之声", pan_type="guangya",
                        points=0, res="2160p", size_text="53.47 GB", raw={}),
    ]
    hd = FakeHDHaven(search_items=items)
    service = make_service(svc_db, svc_settings, hd)
    target = parse_hdhaven_targets(POST_TEXT)[0]
    result = await service.execute(target)
    assert result.status == "ok"
    assert result.slug == GY_SLUG
    assert hd.unlock_calls[0][0] == GY_SLUG


async def test_over_cap_needs_confirm_then_confirm_executes(svc_db, svc_settings):
    hd = FakeHDHaven(detail={
        "slug": "paid-slug", "title": "付费片", "pan_type": "guangya",
        "unlock_points": 30}, points=322)
    engine = FakeEngine()
    service = make_service(svc_db, svc_settings, hd, engine)
    result = await service.execute(HDHavenTarget(slug="paid-slug"))
    assert result.status == "needs_confirm"
    assert result.points_cost == 30
    assert result.points_balance == 322
    assert hd.unlock_calls == []  # 未确认不解锁
    assert engine.calls == []
    result = await service.execute(
        HDHavenTarget(slug="paid-slug"), confirm=True)
    assert result.status == "ok"
    assert result.points_cost == 30
    assert len(hd.unlock_calls) == 1


async def test_within_cap_auto_unlocks(svc_db, svc_settings):
    svc_settings.set("hdhaven_direct_max_points", "50")
    hd = FakeHDHaven(detail={
        "slug": "paid-slug", "title": "付费片", "pan_type": "p115",
        "unlock_points": 30})
    service = make_service(svc_db, svc_settings, hd)
    result = await service.execute(HDHavenTarget(slug="paid-slug"))
    assert result.status == "ok"
    assert result.pan == "p115"


async def test_no_resource_error(svc_db, svc_settings):
    hd = FakeHDHaven(search_items=[
        SimpleNamespace(slug="imp-ed2k1", title="自由之声", pan_type="ed2k",
                        points=0, res="", size_text="", raw={})])
    service = make_service(svc_db, svc_settings, hd)
    result = await service.execute(HDHavenTarget(tmdb_id="678512"))
    assert result.status == "no_resource"
    transfers = svc_db.query_all("SELECT * FROM tesee_transfers")
    assert transfers and transfers[0]["status"] == "failed"
    assert "没有可转存" in transfers[0]["error"]


async def test_reuse_existing_unlock_no_double_charge(svc_db, svc_settings):
    hd = FakeHDHaven(detail={
        "slug": GY_SLUG, "title": "自由之声", "pan_type": "guangya",
        "unlock_points": 0})
    service = make_service(svc_db, svc_settings, hd)
    first = await service.execute(HDHavenTarget(slug=GY_SLUG))
    assert first.status == "ok"
    second = await service.execute(HDHavenTarget(slug=GY_SLUG))
    assert second.status == "ok"
    assert len(hd.unlock_calls) == 1  # 第二次复用已解锁链接


# ---------------------------------------------------------------------------
# TG 机器人确认流程
# ---------------------------------------------------------------------------

class FakeCoordinator:
    def __init__(self):
        self.calls: list = []

    async def trigger(self, task_id, source="", wait=False):
        self.calls.append((task_id, source, wait))
        return {"status": "done", "results": [{
            "status": "success", "file_name": "自由之声.mkv",
            "target_path": "/CloudNAS/光鸭云盘/电影/自由之声.mkv"}]}


class ReplyCollector:
    def __init__(self):
        self.replies: list[tuple] = []

    async def __call__(self, chat_id, text, buttons=None):
        self.replies.append((chat_id, text))

    @property
    def texts(self) -> list[str]:
        return [t for _c, t in self.replies]


def private_msg(text, user_id=ADMIN_ID):
    return {"message_id": 1, "from": {"id": user_id},
            "chat": {"id": user_id, "type": "private"}, "text": text}


@pytest.fixture()
def bot_env(svc_db, svc_settings):
    svc_settings.set("tg_link_bot_enabled", "1")
    svc_settings.set("tg_admin_ids", str(ADMIN_ID))
    svc_settings.set_secret("tg_bot_token", "test-token")
    svc_db.create_task({
        "name": "GY", "watch_dir": "/CloudNAS/光鸭云盘/来自：分享",
        "target_root": "/CloudNAS/光鸭云盘/电影", "enabled": 1, "dry_run": 0})
    return svc_db, svc_settings


async def test_tg_post_text_free_transfer(bot_env):
    db, settings = bot_env
    hd = FakeHDHaven(search_items=[
        SimpleNamespace(slug=GY_SLUG, title="自由之声", pan_type="guangya",
                        points=0, res="2160p", size_text="53.47 GB", raw={})])
    direct = make_service(db, settings, hd)
    coordinator = FakeCoordinator()
    bot = TgLinkBotService(db, settings, transfer_engine=FakeEngine(),
                           archive_trigger=coordinator,
                           archive_settle_sec=0, hdhaven_direct=direct)
    replies = ReplyCollector()
    await bot.handle_message(private_msg(POST_TEXT), replies)
    joined = "\n".join(replies.texts)
    assert "已转存到光鸭" in joined
    assert "积分消耗 0" in joined
    assert "已归档" in joined
    assert coordinator.calls


async def test_tg_needs_confirm_flow(bot_env):
    db, settings = bot_env
    hd = FakeHDHaven(detail={
        "slug": "paid-slug", "title": "付费片", "pan_type": "guangya",
        "unlock_points": 30}, points=322)
    direct = make_service(db, settings, hd)
    bot = TgLinkBotService(db, settings, transfer_engine=FakeEngine(),
                           archive_trigger=FakeCoordinator(),
                           archive_settle_sec=0, hdhaven_direct=direct)
    replies = ReplyCollector()
    await bot.handle_message(
        private_msg("https://hdhaven.com/resources/paid-slug"), replies)
    joined = "\n".join(replies.texts)
    assert "解锁需 30 积分（余额 322）" in joined
    assert "回复「确认」" in joined
    assert hd.unlock_calls == []
    replies2 = ReplyCollector()
    await bot.handle_message(private_msg("确认"), replies2)
    assert len(hd.unlock_calls) == 1
    assert "已转存到光鸭" in "\n".join(replies2.texts)


async def test_tg_confirm_expires(bot_env):
    db, settings = bot_env
    hd = FakeHDHaven(detail={
        "slug": "paid-slug", "title": "付费片", "pan_type": "guangya",
        "unlock_points": 30})
    direct = make_service(db, settings, hd)
    bot = TgLinkBotService(db, settings, transfer_engine=FakeEngine(),
                           archive_trigger=FakeCoordinator(),
                           archive_settle_sec=0, hdhaven_direct=direct)
    replies = ReplyCollector()
    await bot.handle_message(private_msg("确认"), replies)  # 无 pending
    assert hd.unlock_calls == []
    assert "收链接转存" in replies.texts[0]


# ---------------------------------------------------------------------------
# 网页转存页确认 + 设置中心字段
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


def test_web_hdhaven_confirm_flow(app, client):
    hd = FakeHDHaven(detail={
        "slug": "paid-slug", "title": "付费片", "pan_type": "guangya",
        "unlock_points": 30}, points=322)
    rt = app.state.tesee
    rt.hdhaven_direct = HDHavenDirectService(
        app.state.db, app.state.settings, hdhaven_client=hd,
        transfer_engine=FakeEngine())
    resp = client.post(
        "/tesee/transfers/manual",
        data={"url": "https://hdhaven.com/resources/paid-slug",
              "pan": "guangya", "target_dir": ""},
        follow_redirects=False)
    assert resp.status_code == 200
    assert "HDHaven 解锁确认" in resp.text
    assert "需 30 积分" in resp.text
    assert "当前余额 322" in resp.text
    assert hd.unlock_calls == []
    resp = client.post(
        "/tesee/transfers/manual",
        data={"url": "https://hdhaven.com/resources/paid-slug",
              "pan": "guangya", "target_dir": "", "hdhaven_confirm": "1"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" not in resp.headers["location"]
    assert len(hd.unlock_calls) == 1


def test_settings_hdhaven_direct_field(app, client):
    html = client.get("/settings").text
    assert 'name="hdhaven_direct_max_points"' in html
    resp = client.post(
        "/settings/pan/hdhaven/save",
        data={"hdhaven_direct_max_points": "50"},
        follow_redirects=False)
    assert resp.status_code == 303
    assert app.state.settings.get("hdhaven_direct_max_points") == "50"


# ---------------------------------------------------------------------------
# slug 形式核实：解析失败不误报失效（2026-12-12《五行刺客》回归）
# ---------------------------------------------------------------------------

COMPACT_SLUG = GY_SLUG.replace("-", "")


def test_parse_compact_slug_canonicalized():
    for text in (f"https://hdhaven.com/resources/{COMPACT_SLUG}",
                 f"https://hdhaven.com/resources/{GY_SLUG}",
                 COMPACT_SLUG):
        targets = parse_hdhaven_targets(text)
        assert len(targets) == 1
        assert targets[0].slug == GY_SLUG
    # 同一消息两种形式只产出一个目标
    targets = parse_hdhaven_targets(
        f"https://hdhaven.com/resources/{COMPACT_SLUG} {GY_SLUG}")
    assert len(targets) == 1


class FlakySlugHDHaven(FakeHDHaven):
    """紧凑形式查不到、规范形式可查（复现上游行为）。"""

    async def resource_detail(self, slug):
        self.detail_calls.append(slug)
        if slug == COMPACT_SLUG:
            from app.tesee.errors import ClientError
            raise ClientError("资源不存在或已下架", kind="invalid",
                              provider_code="RESOURCE_NOT_FOUND")
        return {"slug": GY_SLUG, "title": "五行刺客 (2019)",
                "pan_type": "guangya", "unlock_points": 0}


async def test_compact_slug_recovers_no_false_invalid(svc_db, svc_settings):
    hd = FlakySlugHDHaven()
    service = make_service(svc_db, svc_settings, hd)
    result = await service.execute(HDHavenTarget(slug=COMPACT_SLUG))
    assert result.status == "ok"
    assert result.slug == GY_SLUG
    assert len(hd.unlock_calls) == 1
    # 再次执行复用已解锁记录，不重复解锁/扣分
    again = await service.execute(HDHavenTarget(slug=COMPACT_SLUG))
    assert again.status == "ok"
    assert len(hd.unlock_calls) == 1


async def test_truly_gone_link_reported_invalid(svc_db, svc_settings):
    class GoneHDHaven(FakeHDHaven):
        async def resource_detail(self, slug):
            self.detail_calls.append(slug)
            from app.tesee.errors import ClientError
            raise ClientError("资源不存在或已下架", kind="invalid",
                              provider_code="RESOURCE_NOT_FOUND")

    hd = GoneHDHaven()
    service = make_service(svc_db, svc_settings, hd)
    result = await service.execute(HDHavenTarget(slug=COMPACT_SLUG))
    assert result.status == "invalid_link"
    assert "已失效" in result.message and "已核实" in result.message
    assert hd.unlock_calls == []
    assert len(hd.detail_calls) <= 3  # 有界核实


async def test_parse_failure_not_reported_as_invalid(svc_db, svc_settings):
    class DownHDHaven(FakeHDHaven):
        async def resource_detail(self, slug):
            self.detail_calls.append(slug)
            from app.tesee.errors import ClientError
            raise ClientError("积分资源站网络错误：ConnectTimeout", kind="network")

    hd = DownHDHaven()
    service = make_service(svc_db, svc_settings, hd)
    result = await service.execute(HDHavenTarget(slug=GY_SLUG))
    assert result.status == "failed"
    assert "解析失败" in result.message and "未确认失效" in result.message
    assert hd.unlock_calls == []
    from app.tg_link_bot import humanize_failure
    assert "已失效或提取码错误" not in humanize_failure(
        result.status, result.message)
