"""ENGINE + RADAR + TG + SCHEDULER 层单元测试。

覆盖：雷达 HTML 解析（id/链接+提取码/日期选择器陷阱）、规则匹配、
集数新旧判断、转存幂等（假客户端 + 临时 DB，core 未就绪时跳过）。
无 pytest 环境下可直接 `python tests/test_engine.py` 运行。
"""
from __future__ import annotations

import asyncio
import os
import sys
import tempfile
from types import SimpleNamespace

sys.path.insert(0, os.path.join(os.path.dirname(__file__), ".."))

try:
    import pytest
except ImportError:  # pragma: no cover
    pytest = None  # type: ignore


class _Skip(Exception):
    pass


def _require(module_name: str):
    if pytest is not None:
        return pytest.importorskip(module_name)
    try:
        __import__(module_name)
        return sys.modules[module_name]
    except ImportError:
        raise _Skip(f"{module_name} 未就绪")


FIXTURE = os.path.join(os.path.dirname(__file__), "fixtures", "radar_sample.html")


def _load_fixture() -> str:
    with open(FIXTURE, encoding="utf-8") as fh:
        return fh.read()


def _link_field(link, *names):
    for name in names:
        val = link.get(name) if isinstance(link, dict) else getattr(link, name, None)
        if val:
            return val
    return ""


# ---------------------------------------------------------------------------
# 雷达解析
# ---------------------------------------------------------------------------
def test_radar_parse_ids_and_dates():
    from app.tesee.clients.radar import parse_channel_html

    posts = parse_channel_html(_load_fixture(), "hdhavenpd")
    assert [p.post_id for p in posts] == [101, 102, 103]
    assert posts[0].date == "2026-12-07T01:02:03+00:00"
    assert posts[0].views == "3.21K"
    assert posts[0].url == "https://t.me/hdhavenpd/101"


def test_radar_parse_115_link_with_code():
    from app.tesee.clients.radar import parse_channel_html

    posts = parse_channel_html(_load_fixture(), "hdhavenpd")
    links = posts[0].links
    assert links, "应解析出 115 链接"
    link = links[0]
    assert _link_field(link, "pan", "pan_type") in ("p115", "115")
    assert "115.com/s/swnd82q3zx1" in _link_field(link, "url", "href", "link")
    assert _link_field(link, "code", "password") == "ua89"
    assert "沧元图" in posts[0].title_candidate
    assert "更新至42集" in posts[0].text.replace(" ", "")


def test_radar_parse_anchor_href_and_123_code():
    from app.tesee.clients.radar import parse_channel_html

    posts = parse_channel_html(_load_fixture(), "hdhavenpd")
    post = posts[1]
    assert "https://www.guangyapan.com/s/gAbc123Xy" in post.hrefs
    pans = [_link_field(l, "pan", "pan_type") for l in post.links]
    assert "guangya" in pans, f"应从 href 解析出光鸭链接，实际 {pans}"
    p123 = [l for l in post.links if _link_field(l, "pan", "pan_type") in ("p123", "123")]
    assert p123, "应解析出 123 链接"
    assert _link_field(p123[0], "code", "password") == "x7k2"
    assert "长安的荔枝" in post.title_candidate


def test_radar_video_duration_time_trap_and_edited():
    from app.tesee.clients.radar import parse_channel_html

    posts = parse_channel_html(_load_fixture(), "hdhavenpd")
    post = posts[2]
    # 日期必须来自 .tgme_widget_message_date time[datetime]，不是视频时长 02:47
    assert post.date == "2026-12-07T03:04:05+00:00"
    assert post.edited is True
    pans = [_link_field(l, "pan", "pan_type") for l in post.links]
    assert "magnet" in pans


def test_radar_fetch_new_backfill_logic():
    from app.tesee.clients.radar import RadarClient, RadarPost

    def make_posts(ids):
        return [RadarPost(channel="c", post_id=i) for i in ids]

    class FakeClient(RadarClient):
        def __init__(self):
            super().__init__(None, client=object())
            self.calls = []

        async def fetch_page(self, channel, before=None):
            self.calls.append(before)
            if before is None:
                return make_posts(range(90, 110))       # 90..109
            if before == 90:
                return make_posts(range(70, 90))        # 70..89
            return make_posts(range(50, 70))

    client = FakeClient()
    posts, max_id = asyncio.run(client.fetch_new("c", last_id=75))
    assert max_id == 109
    assert [p.post_id for p in posts] == list(range(76, 110))
    assert client.calls == [None, 90]  # 第二页已出现 <=75，停止翻页

    fresh, fresh_max = asyncio.run(FakeClient().fetch_new("c", last_id=0))
    assert fresh_max == 109
    assert len(fresh) == 20  # 首次只取第一页


# ---------------------------------------------------------------------------
# 规则匹配
# ---------------------------------------------------------------------------
def _rule(**overrides):
    base = dict(
        media_type="tv", include_words="", exclude_words="", resolution="",
        uploader="", sources="", min_size=None, max_size=None, max_points=0,
        free_only=0, pans="guangya", min_eps=0, auto_unlock=1, auto_transfer=1,
        wait_upgrade=0, target_res="1080p", enabled=1,
    )
    base.update(overrides)
    return SimpleNamespace(**base)


def _sub(**overrides):
    base = dict(id=1, media_type="tv", title="沧元图", enabled=1, rule_id=1,
                pan_pref="guangya", wait_upgrade=0, target_res="1080p")
    base.update(overrides)
    return SimpleNamespace(**base)


def _cand(**overrides):
    base = dict(
        title="沧元图 更新至42集 1080P", source="jying", slug="abc",
        link=None, pan_type="guangya", episode_range="第1-42集", res="1080p",
        size_bytes=int(18.6e9), size_text="18.6G", points=5, uploader="",
        needs_unlock=True, raw_text="", media_type="tv",
    )
    base.update(overrides)
    return SimpleNamespace(**base)


def test_match_rule_basic_pass():
    from app.tesee.engine.subs import match_rule

    ok, _ = match_rule(_cand(), _rule(), _sub())
    assert ok


def test_match_rule_include_exclude():
    from app.tesee.engine.subs import match_rule

    ok, reason = match_rule(_cand(title="沧元图 枪版"), _rule(exclude_words="枪版"), _sub())
    assert not ok and "排除词" in reason
    ok, reason = match_rule(_cand(), _rule(include_words="中字"), _sub())
    assert not ok and "包含词" in reason
    ok, _ = match_rule(_cand(title="沧元图 中字 1080P"), _rule(include_words="中字"), _sub())
    assert ok


def test_match_rule_resolution_and_wait_upgrade():
    from app.tesee.engine.subs import match_rule

    ok, _ = match_rule(_cand(res="720p"), _rule(resolution="1080p"), _sub())
    assert not ok
    ok, reason = match_rule(
        _cand(res="720p"), _rule(wait_upgrade=1, target_res="1080p"), _sub()
    )
    assert not ok and reason == "等待更高分辨率"
    ok, _ = match_rule(_cand(res="2160p"), _rule(wait_upgrade=1, target_res="1080p"), _sub())
    assert ok


def test_match_rule_size_points_pans():
    from app.tesee.engine.subs import match_rule

    ok, _ = match_rule(_cand(size_bytes=int(2e9)), _rule(min_size=5), _sub())
    assert not ok
    ok, _ = match_rule(_cand(size_bytes=None, size_text=""), _rule(min_size=5), _sub())
    assert ok  # 大小未知放行
    ok, _ = match_rule(_cand(points=30), _rule(max_points=10), _sub())
    assert not ok
    ok, _ = match_rule(_cand(points=30), _rule(max_points=0), _sub())
    assert ok  # 0 = 不限
    ok, _ = match_rule(_cand(points=1), _rule(free_only=1), _sub())
    assert not ok
    ok, _ = match_rule(_cand(pan_type="p123", needs_unlock=False), _rule(pans="guangya"), _sub())
    assert not ok
    ok, _ = match_rule(_cand(pan_type="", needs_unlock=True), _rule(pans="guangya"), _sub())
    assert ok  # 需解锁且网盘未知放行


def test_match_rule_min_eps_and_uploader():
    from app.tesee.engine.subs import match_rule

    ok, _ = match_rule(_cand(episode_range="第1-3集"), _rule(min_eps=10), _sub())
    assert not ok
    ok, _ = match_rule(_cand(episode_range="第1-42集"), _rule(min_eps=10), _sub())
    assert ok
    ok, _ = match_rule(_cand(uploader="张三"), _rule(uploader="李四"), _sub())
    assert not ok
    ok, _ = match_rule(_cand(uploader=""), _rule(uploader="李四"), _sub())
    assert ok  # 发布者未知放行


# ---------------------------------------------------------------------------
# 集数新旧判断
# ---------------------------------------------------------------------------
def test_candidate_is_new_episodes():
    from app.tesee.engine.subs import candidate_is_new

    seen = [SimpleNamespace(episode_range="第1-40集", res="1080p")]
    is_new, reason = candidate_is_new(_cand(episode_range="第1-42集"), seen)
    assert is_new and "41" in reason
    is_new, _ = candidate_is_new(_cand(episode_range="第1-40集"), seen)
    assert not is_new


def test_candidate_is_new_upgrade():
    from app.tesee.engine.subs import candidate_is_new

    seen = [SimpleNamespace(episode_range="第1-40集", res="720p")]
    is_new, reason = candidate_is_new(_cand(episode_range="第1-40集", res="2160p"), seen)
    assert is_new and "升级" in reason
    # 目标分辨率已达成时不再算升级
    seen1080 = [SimpleNamespace(episode_range="第1-40集", res="1080p")]
    is_new, _ = candidate_is_new(
        _cand(episode_range="第1-40集", res="2160p"), seen1080, wait_target_rank=3
    )
    assert not is_new


def test_candidate_is_new_movie():
    from app.tesee.engine.subs import candidate_is_new

    movie = _cand(media_type="movie", episode_range="", title="长安的荔枝 2160P", res="2160p")
    is_new, _ = candidate_is_new(movie, [])
    assert is_new
    seen = [SimpleNamespace(episode_range="", res="2160p")]
    is_new, _ = candidate_is_new(movie, seen)
    assert not is_new


# ---------------------------------------------------------------------------
def test_p115_target_dir_legacy_mapping():
    """115 转存目标：遗留 MyHaven 映射 sylink，未配置默认 sylink。"""
    from app.tesee.engine.transfer import TransferEngine

    class FakeSettings:
        def __init__(self, values):
            self.values = values

        def get(self, key, default=None):
            return self.values.get(key, default)

    legacy = TransferEngine(None, FakeSettings({"p115_target_dir": "MyHaven"}), {})
    assert legacy._target_dir("115", None) == "sylink"
    legacy_off = TransferEngine(
        None, FakeSettings({"p115_offline_dir": "MyHaven/离线"}), {})
    assert legacy_off._target_dir("115", None, offline=True) == "sylink"
    empty = TransferEngine(None, FakeSettings({}), {})
    assert empty._target_dir("115", None) == "sylink"
    custom = TransferEngine(None, FakeSettings({"p115_target_dir": "我的目录"}), {})
    assert custom._target_dir("115", None) == "我的目录"
    assert custom._target_dir("115", "显式目录") == "显式目录"
    # 其他网盘不受影响
    assert empty._target_dir("guangya", None) == ""


# 转存幂等
# ---------------------------------------------------------------------------
def test_transfer_idempotency():
    db_mod = _require("app.db")
    Database = db_mod.Database

    from app.tesee.engine.transfer import TransferEngine

    class FakeGuangya:
        def __init__(self):
            self.calls = 0

        async def transfer_share(self, link, target_dir=""):
            self.calls += 1
            return SimpleNamespace(ok=True, status="ok", message="转存成功")

    class FakeSettings:
        def get(self, key, default=None):
            return {"guangya_target_dir": "/来自：分享"}.get(key, default)

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db_path = os.path.join(tmp, "test.db")
            try:
                db = Database(db_path)
            except TypeError:
                db = Database(path=db_path)
            init = getattr(db, "init", None)
            if callable(init):
                result = init()
                if asyncio.iscoroutine(result):
                    await result
            fake = FakeGuangya()
            engine = TransferEngine(db, FakeSettings(), {"guangya": fake})
            link = "https://www.guangyapan.com/s/gAbc123Xy"
            first = await engine.transfer_link(link)
            assert getattr(first, "ok", None) is True or first.get("ok") is True
            assert fake.calls == 1
            second = await engine.transfer_link(link)
            assert fake.calls == 1, "幂等命中后不应重复调用网盘"
            msg = (
                getattr(second, "message", "")
                or getattr(second, "detail", "")
                or (second.get("detail") if isinstance(second, dict) else "")
            )
            assert "已转存过" in str(msg)
            assert getattr(second, "status", "") in ("ok", "exists")

    asyncio.run(_run())


def test_classify_error():
    from app.tesee.engine.transfer import classify_error

    class FakeErr(Exception):
        def __init__(self, kind, msg):
            super().__init__(msg)
            self.kind = kind

    assert classify_error(FakeErr("auth", "登录过期")) == "auth"
    assert classify_error(FakeErr("network", "需要验证码")) == "manual"
    assert classify_error(FakeErr("throttle", "429")) == "throttle"
    assert classify_error(FakeErr("invalid", "链接已失效")) == "invalid"
    assert classify_error(FakeErr("not_implemented", "x")) == "not_implemented"

    from app.tesee.engine.transfer import transfer_status

    assert transfer_status("auth") == "needs_login"
    assert transfer_status("manual") == "needs_manual"
    assert transfer_status("invalid") == "invalid_link"
    assert transfer_status("throttle") == "failed"


# ---------------------------------------------------------------------------
# TG 工具
# ---------------------------------------------------------------------------
def test_tg_escape_and_chunk():
    from app.tesee.clients.tg import _chunk_text, escape_html

    assert escape_html("<b>&") == "&lt;b&gt;&amp;"
    chunks = _chunk_text("行\n" * 3000, limit=1000)
    assert all(len(c) <= 1000 for c in chunks)
    assert len(chunks) > 1


def test_tg_whitelist_and_pending_flow():
    from app.tesee.clients.tg import BotRunner, TelegramClient

    class FakeSettings:
        def get(self, key, default=None):
            return {
                "tg_bot_token": "TESTTOKEN",
                "tg_chat_id": "123456789",
                "tg_allowed_users": "123456789",
            }.get(key, default)

        def get_secret(self, key, default=None):
            return self.get(key, default)

    class FakeTG(TelegramClient):
        def __init__(self, settings):
            super().__init__(settings, client=object())
            self.sent = []

        async def send_message(self, text, chat_id=None, buttons=None, **kwargs):
            self.sent.append((text, chat_id, buttons))
            return {"message_id": len(self.sent)}

    class FakeDB:
        def __init__(self):
            self.kv = {}

        def query_one(self, sql, params=()):
            val = self.kv.get(params[0]) if params else None
            return {"value": val} if val is not None else None

        def execute(self, sql, params=()):
            self.kv[params[0]] = params[1]

    async def _run():
        db = FakeDB()
        tg = FakeTG(FakeSettings())
        runner = BotRunner(FakeSettings(), db, tg_client=tg)
        # 非白名单静默忽略
        await runner.handle_update({
            "update_id": 1,
            "message": {"from": {"id": 999}, "chat": {"id": 999}, "text": "/status"},
        })
        assert tg.sent == []
        # 白名单转发链接 → 按钮回复 + pending 落库 + offset 推进
        await runner.handle_update({
            "update_id": 2,
            "message": {
                "from": {"id": 123456789}, "chat": {"id": 123456789},
                "text": "沧元图 https://115.com/s/swnd82q3zx1 访问码：ua89",
            },
        })
        assert tg.sent, "应回复转存按钮"
        assert tg.sent[0][2], "回复应带内联按钮"
        assert db.kv.get("last_update_id") == "3"

    asyncio.run(_run())


# ---------------------------------------------------------------------------
# 调度器
# ---------------------------------------------------------------------------
def test_scheduler_next_checkin_and_autostart_off():
    from app.tesee.scheduler import Scheduler

    class FakeSettings:
        def get(self, key, default=None):
            return {
                "checkin_time": "06:13",
                "scheduler_autostart": "false",
                "subs_interval_sec": "1800",
                "radar_interval_sec": "1200",
            }.get(key, default)

    class FakeEngine:
        async def run_once(self, **kwargs):
            return {"ok": True}

        async def run_radar_once(self):
            return {"ok": True}

    async def _run():
        sched = Scheduler(None, FakeSettings(), FakeEngine(), FakeEngine())
        nxt = sched._next_checkin()
        assert (nxt.hour, nxt.minute) == (6, 13)
        await sched.start()  # autostart=false → 不启动循环
        assert sched._tasks == []
        result = await sched.run_job_now("tesee_subs")  # 融入后作业名 subs -> tesee_subs
        assert result == {"ok": True}
        await sched.stop()

    asyncio.run(_run())


# ---------------------------------------------------------------------------
# 端到端（真实 DB + models + 假客户端）
# ---------------------------------------------------------------------------
def _make_db(tmp):
    db_mod = _require("app.db")
    db = db_mod.Database(os.path.join(tmp, "e2e.db"))
    db.init()
    return db


class _E2ESettings:
    def __init__(self, extra=None):
        self.values = {
            "search_interval_sec": "0",
            "guangya_target_dir": "来自：分享",
            "radar_channels": "hdhavenpd",
            "unlock_max_per_run": "12",
            "unlock_daily_max": "50",
        }
        if extra:
            self.values.update(extra)

    def get(self, key, default=""):
        return self.values.get(key, default)

    def get_secret(self, key, default=""):
        return self.get(key, default)


def test_subs_engine_end_to_end():
    from app.tesee import models
    from app.tesee.clients.common import ResourceCandidate, UnlockResult
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine

    class FakeJying:
        def __init__(self):
            self.unlocks = 0

        async def search(self, keyword, media_type=""):
            return [ResourceCandidate(
                source="jying", slug="m42", title="沧元图 更新至42集 1080P",
                media_type="tv", episode_range="第1-42集", res="1080p",
                size_bytes=int(18e9), size_text="18G", pan_type="guangya",
                points=5, needs_unlock=True,
            )]

        async def profile(self):
            return {"points": 100}

        async def unlock(self, candidate):
            self.unlocks += 1
            return UnlockResult(
                link="https://www.guangyapan.com/s/gAbc123Xy", pan_type="guangya",
                points_before=100, points_after=95,
            )

    class FakeGuangya:
        def __init__(self):
            self.calls = 0

        async def transfer_share(self, link, target_dir=""):
            self.calls += 1
            from app.tesee.clients.common import TransferResult

            return TransferResult(ok=True, status="ok", detail="转存成功", target_dir=target_dir)

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(
                db, name="剧集规则", media_type="tv", pans="guangya",
                auto_unlock=True, auto_transfer=True, target_res="1080p",
            )
            sub_id = models.create_sub(
                db, title="沧元图", media_type="tv", rule_id=rule_id, pan_pref="guangya",
            )
            notes = []
            jying, guangya = FakeJying(), FakeGuangya()
            settings = _E2ESettings()
            transfer = TransferEngine(db, settings, {"guangya": guangya}, notify=notes.append)
            engine = SubsEngine(
                db, settings, {"jying": jying, "guangya": guangya}, transfer, notify=notes.append
            )
            summary = await engine.run_once()
            assert summary["transferred"] == 1, summary
            assert jying.unlocks == 1 and guangya.calls == 1
            sub = models.get_sub(db, sub_id)
            assert "42" in sub.state_reason, sub.state_reason
            assert len(models.list_unlock_logs(db)) == 1
            assert len(models.list_transfers(db)) == 1
            # 第二轮：台账去重，不再解锁/转存
            summary2 = await engine.run_once()
            assert summary2["transferred"] == 0
            assert jying.unlocks == 1 and guangya.calls == 1

    asyncio.run(_run())


def test_radar_engine_end_to_end():
    from app.tesee import models
    from app.tesee.clients.radar import parse_channel_html
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine

    class FakeRadar:
        async def fetch_new(self, channel, last_id):
            posts = parse_channel_html(_load_fixture(), channel)
            return [p for p in posts if p.post_id > (last_id or 0)], 103

    class Fake115:
        def __init__(self):
            self.calls = 0

        async def transfer_share(self, link, target_dir=""):
            self.calls += 1
            from app.tesee.clients.common import TransferResult

            return TransferResult(ok=True, status="ok", detail="ok")

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集", media_type="tv", pans="115,guangya,p123")
            models.create_sub(db, title="沧元图", media_type="tv", rule_id=rule_id, pan_pref="p115")
            notes = []
            p115 = Fake115()
            settings = _E2ESettings()
            transfer = TransferEngine(db, settings, {"p115": p115}, notify=notes.append)
            engine = SubsEngine(
                db, settings, {"radar": FakeRadar(), "p115": p115}, transfer, notify=notes.append
            )
            summary = await engine.run_radar_once()
            assert summary["posts"] == 3, summary
            assert summary["transferred"] >= 1, summary
            assert p115.calls >= 1
            assert models.get_radar_last_id(db, "hdhavenpd") == 103
            # 第二轮无新帖
            summary2 = await engine.run_radar_once()
            assert summary2["posts"] == 0

    asyncio.run(_run())


def test_radar_dead_channel_logs_once_per_day():
    """无公开预览频道：当日只记一条警告，后续轮次直接跳过不抓取。"""
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine
    from app.tesee.errors import ClientError

    class DeadRadar:
        def __init__(self):
            self.calls = 0

        async def fetch_new(self, channel, last_id):
            self.calls += 1
            raise ClientError(f"频道 {channel} 无公开预览", kind="invalid")

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            notes = []
            radar = DeadRadar()
            settings = _E2ESettings()
            transfer = TransferEngine(db, settings, {}, notify=notes.append)
            engine = SubsEngine(db, settings, {"radar": radar}, transfer,
                                notify=notes.append)
            logs = []
            engine._log = lambda level, msg: logs.append((level, msg))
            s1 = await engine.run_radar_once()
            assert radar.calls == 1, radar.calls
            assert len([1 for lv, m in logs if "雷达频道不可用" in m]) == 1, logs
            assert not [1 for lv, m in logs if lv == "error"], logs
            # 第二、三轮：当日 dead 标记生效，不再抓取、不再记日志
            await engine.run_radar_once()
            await engine.run_radar_once()
            assert radar.calls == 1, radar.calls
            assert len(logs) == 1, logs

    asyncio.run(_run())


def test_radar_network_error_logs_once_per_day():
    """同一频道同一错误状态每天至多一条 ERROR。"""
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine
    from app.tesee.errors import ClientError

    class FlakyRadar:
        async def fetch_new(self, channel, last_id):
            raise ClientError("连接超时", kind="network")

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            notes = []
            settings = _E2ESettings()
            transfer = TransferEngine(db, settings, {}, notify=notes.append)
            engine = SubsEngine(db, settings, {"radar": FlakyRadar()}, transfer,
                                notify=notes.append)
            logs = []
            engine._log = lambda level, msg: logs.append((level, msg))
            await engine.run_radar_once()
            await engine.run_radar_once()
            errors = [m for lv, m in logs if lv == "error" and "雷达抓取失败" in m]
            assert len(errors) == 1, logs

    asyncio.run(_run())


def test_checkin_engine_end_to_end():
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine

    class FakeJying:
        async def checkin(self):
            return {"points": 5, "message": "签到成功", "total": 105}

    class FakeHDHaven:
        async def checkin(self):
            from app.tesee.errors import ClientError

            raise ClientError("HDHaven 接口待映射", kind="not_implemented")

    class FakeP115:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            return {"ok": True, "status": "ok", "points": 1, "total": 42,
                    "continuous_day": 3, "message": "签到成功，连续 3 天"}

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            notes = []
            p115 = FakeP115()
            engine = CheckinEngine(
                db, _E2ESettings(),
                {"jying": FakeJying(), "hdhaven": FakeHDHaven(), "p115": p115},
                notify=notes.append,
            )
            summary = await engine.run_once()
            assert summary["jying"]["ok"] is True
            assert summary["hdhaven"]["message"] == "待接口映射"
            assert summary["p115"]["ok"] is True
            assert summary["p115"]["points"] == 1
            assert summary["p115"]["total"] == 42
            assert p115.calls == 1
            assert "115" in summary["text"] and "枫叶" in summary["text"]
            rows = models.list_checkins(db)
            assert len(rows) == 3
            p115_rows = [r for r in rows if r.site == "p115"]
            assert len(p115_rows) == 1 and p115_rows[0].ok and p115_rows[0].points == 1
            # 第二轮：聚影与 115 已签到跳过，HDHaven 待映射不重复记
            summary2 = await engine.run_once()
            assert summary2["jying"]["skipped"] is True
            assert summary2["p115"]["skipped"] is True
            assert p115.calls == 1
            assert len(models.list_checkins(db)) == 3

    asyncio.run(_run())


def test_checkin_engine_p115_disabled_skips_without_record():
    from app.tesee import models
    from app.tesee.engine.checkin import CheckinEngine

    class FakeP115:
        def __init__(self):
            self.calls = 0

        async def checkin(self):
            self.calls += 1
            return {"ok": True, "status": "ok", "points": 1, "total": 42,
                    "message": "签到成功"}

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            notes = []
            p115 = FakeP115()
            settings = _E2ESettings({"p115_checkin_enabled": "0"})
            engine = CheckinEngine(db, settings, {"p115": p115}, notify=notes.append)
            summary = await engine.run_once()
            assert summary["p115"]["skipped"] is True
            assert p115.calls == 0
            assert "115" not in summary["text"]
            assert [r for r in models.list_checkins(db) if r.site == "p115"] == []
            outcome = await engine.checkin_site("p115", force=True)
            assert outcome["skipped"] is True and p115.calls == 0

    asyncio.run(_run())


if __name__ == "__main__":
    failures = 0
    for name, fn in sorted(list(globals().items())):
        if name.startswith("test_") and callable(fn):
            try:
                fn()
                print(f"PASS {name}")
            except _Skip as exc:
                print(f"SKIP {name}: {exc}")
            except Exception as exc:  # noqa: BLE001
                failures += 1
                print(f"FAIL {name}: {type(exc).__name__}: {exc}")
    sys.exit(1 if failures else 0)


def test_radar_invalid_channel_marked_dead_and_skipped():
    from app.tesee.clients.radar import make_error
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine

    class DeadRadar:
        def __init__(self):
            self.calls = 0

        async def fetch_new(self, channel, last_id):
            self.calls += 1
            raise make_error("invalid", f"频道 {channel} 无公开预览")

    class _Settings(_E2ESettings):
        def set(self, key, value):
            self.values[key] = value

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            notes = []
            radar = DeadRadar()
            settings = _Settings()
            transfer = TransferEngine(db, settings, {}, notify=notes.append)
            engine = SubsEngine(db, settings, {"radar": radar}, transfer, notify=notes.append)
            s1 = await engine.run_radar_once()
            assert radar.calls == 1
            assert any("当日跳过" in e for e in s1["errors"]), s1
            s2 = await engine.run_radar_once()
            assert radar.calls == 1, "当日已标记的死频道不应再请求"
            assert s2["errors"] == []

    asyncio.run(_run())
