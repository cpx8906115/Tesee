"""Tesee 订阅追更完善测试：集数跟踪/候选管理/重试队列/简报/规则增强。

全部 mock（TMDB/Emby/资源站/网盘均假客户端），不联网、不碰真实账号。
含本地冒烟：TMDB 选片建订阅 → 轮询命中候选 → 详情页缺集与候选列表 →
门控关闭手动解锁被拒 → 开启门控解锁+转存 → 完成判定。
"""
from __future__ import annotations

import asyncio
import os
import sqlite3
import sys
import tempfile
from pathlib import Path
from types import SimpleNamespace

import pytest
from fastapi.testclient import TestClient

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.main import create_app  # noqa: E402
from app.tesee import models  # noqa: E402

PASSWORD = "testpass123"


# ---------------------------------------------------------------------------
# 假客户端 / 设置
# ---------------------------------------------------------------------------
class FakeSettings:
    def __init__(self, extra=None):
        self.values = {
            "search_interval_sec": "0",
            "guangya_target_dir": "来自：分享",
            "auto_unlock": "1",
            "unlock_max_per_run": "3",
            "unlock_daily_max": "20",
            "unlock_max_points_per_item": "0",
            "unlock_min_balance_reserve": "0",
            "tg_notify_enabled": "1",
            "transfer_retry_max": "3",
            "transfer_retry_base_sec": "60",
        }
        if extra:
            self.values.update(extra)

    def get(self, key, default=""):
        return self.values.get(key, default)

    def get_secret(self, key, default=""):
        return self.get(key, default)


def _make_db(tmp):
    from app.db import Database

    db = Database(os.path.join(tmp, "enhanced.db"))
    db.init()
    return db


class FakeJying:
    def __init__(self, candidates=None):
        self.candidates = candidates or []
        self.unlocks = 0
        self.points = 100

    async def search(self, keyword, media_type=""):
        return list(self.candidates)

    async def profile(self):
        return {"points": self.points}

    async def unlock(self, candidate):
        from app.tesee.clients.common import UnlockResult

        self.unlocks += 1
        self.points -= 5
        return UnlockResult(
            link="https://www.guangyapan.com/s/gAbc123Xy", pan_type="guangya",
            points_before=self.points + 5, points_after=self.points,
        )


class FakeGuangya:
    def __init__(self, fail_times=0):
        self.calls = 0
        self.fail_times = fail_times

    async def transfer_share(self, link, target_dir=""):
        from app.tesee.clients.common import TransferResult
        from app.tesee.errors import ClientError

        self.calls += 1
        if self.calls <= self.fail_times:
            raise ClientError("网络超时", kind="network")
        return TransferResult(ok=True, status="ok", detail="转存成功", target_dir=target_dir)


def _cand(**overrides):
    from app.tesee.clients.common import ResourceCandidate

    base = dict(
        source="jying", slug="a", title="沧元图 全42集 1080P 中字",
        media_type="tv", episode_range="全42集", res="1080p",
        size_bytes=int(40e9), size_text="40G", pan_type="guangya",
        points=5, needs_unlock=True,
    )
    base.update(overrides)
    return ResourceCandidate(**base)


def _engine(db, settings, jying, guangya, notes, extra_clients=None):
    from app.tesee.engine.subs import SubsEngine
    from app.tesee.engine.transfer import TransferEngine

    clients = {"jying": jying, "guangya": guangya}
    if extra_clients:
        clients.update(extra_clients)
    transfer = TransferEngine(db, settings, clients, notify=notes.append)
    return SubsEngine(db, settings, clients, transfer, notify=notes.append)


# ---------------------------------------------------------------------------
# 纯函数：缺集 / 完成 / 评分 / 退避 / 规则解释 / 简报
# ---------------------------------------------------------------------------
def test_compute_missing_and_completion():
    from app.tesee.engine.tracking import compute_missing, evaluate_completion

    owned = {(1, e) for e in range(1, 41)}
    missing = compute_missing(owned, 42, season=1)
    assert missing == {(1, 41), (1, 42)}
    assert compute_missing(set(), 0) == set()
    # 总集数优先于候选最新集数
    assert compute_missing(owned, 42, total_eps=40) == set()

    result = evaluate_completion(owned, 42, pending_new_count=1)
    assert result["completed"] is False and len(result["missing"]) == 2
    full = {(1, e) for e in range(1, 43)}
    result = evaluate_completion(full, 42, pending_new_count=1)
    assert result["completed"] is False  # 仍有新候选待处理
    result = evaluate_completion(full, 42, pending_new_count=0)
    assert result["completed"] is True and result["finished"] is False  # 追平连载
    result = evaluate_completion(full, 42, total_eps=42, pending_new_count=0)
    assert result["completed"] is True and result["finished"] is False  # 总集数已知但未完结=追平
    result = evaluate_completion(full, 42, total_eps=42, series_ended=True, pending_new_count=0)
    assert result["completed"] is True and result["finished"] is True
    result = evaluate_completion(full, 42, seen_complete_candidate=True, pending_new_count=0)
    assert result["finished"] is True


def test_candidate_scoring_prefers_better():
    from app.tesee.engine.tracking import score_candidate, sort_by_score

    good = _cand(slug="good", res="2160p", title="沧元图 第42集 2160P 中字",
                 episode_range="第42集", size_bytes=int(3e9), points=9)
    bad = _cand(slug="bad", res="720p", title="沧元图 第42集 720P 生肉",
                episode_range="第42集", size_bytes=int(300e6), points=1)
    good_score, breakdown = score_candidate(good, source="hdhaven")
    bad_score, _ = score_candidate(bad, source="jying")
    assert good_score > bad_score
    assert breakdown["resolution"] == 1.0 and breakdown["subtitle"] == 1.0
    ordered = sort_by_score([(bad, "jying"), (good, "hdhaven")])
    assert ordered[0][0].slug == "good"
    # 权重可配：来源权重拉满时积分资源站优先
    ordered = sort_by_score(
        [(bad, "hdhaven"), (good, "radar")],
        weights={"resolution": 0, "subtitle": 0, "size": 0, "source": 100},
    )
    assert ordered[0][0].slug == "bad"


def test_retry_backoff():
    from app.tesee.engine.transfer import retry_backoff_seconds

    assert retry_backoff_seconds(0, 60, 3600) == 60
    assert retry_backoff_seconds(1, 60, 3600) == 120
    assert retry_backoff_seconds(2, 60, 3600) == 240
    assert retry_backoff_seconds(10, 60, 3600) == 3600  # 封顶


def test_rule_explanation_new_conditions():
    from app.tesee.engine.subs import explain_rule_match, match_rule

    def rule(**kw):
        base = dict(id=7, name="剧集规则", media_type="tv", include_words="",
                    exclude_words="", resolution="", uploader="", sources="",
                    min_size=None, max_size=None, max_points=0, free_only=0,
                    pans="guangya", min_eps=0, auto_unlock=1, auto_transfer=1,
                    wait_upgrade=0, target_res="")
        base.update(kw)
        return SimpleNamespace(**base)

    sub = SimpleNamespace(media_type="tv", season=1)
    # 画质下限
    exp = explain_rule_match(_cand(res="720p"), rule(min_resolution="1080p"), sub)
    assert not exp["matched"] and "画质不足" in exp["text"] and "剧集规则" in exp["text"]
    # 积分超上限 + 单集积分上限
    exp = explain_rule_match(_cand(points=50), rule(max_points=10), sub)
    assert "积分超上限" in exp["text"]
    exp = explain_rule_match(
        _cand(points=50, episode_range="第1-5集", title="沧元图 第1-5集"),
        rule(max_points_per_ep=5), sub)
    assert "单集积分超上限" in exp["text"]
    # 字幕要求
    exp = explain_rule_match(
        _cand(title="沧元图 全42集 1080P 生肉"), rule(subtitle_req="zh"), sub)
    assert "字幕不满足" in exp["text"]
    # 集数范围
    exp = explain_rule_match(
        _cand(episode_range="第50集", title="沧元图 第50集"),
        rule(ep_min=1, ep_max=42), sub)
    assert "集数不在范围" in exp["text"]
    # 非缺集
    exp = explain_rule_match(_cand(), rule(), sub, missing_pairs=set())
    assert "非缺集" in exp["text"]
    exp = explain_rule_match(_cand(), rule(), sub, missing_pairs={(1, 42)})
    assert exp["matched"] and "命中规则" in exp["text"]
    # 旧规则（无新字段）兼容：新条件为空=不限
    old_rule = SimpleNamespace(
        id=1, name="旧规则", media_type="tv", include_words="", exclude_words="",
        resolution="", uploader="", sources="", min_size=None, max_size=None,
        max_points=0, free_only=0, pans="guangya", min_eps=0, auto_unlock=1,
        auto_transfer=1, wait_upgrade=0, target_res="")
    ok, _ = match_rule(_cand(), old_rule, sub)
    assert ok


def test_daily_briefing_build_and_collect():
    from app.tesee.engine.briefing import build_daily_briefing, collect_briefing_stats

    text = build_daily_briefing({
        "day": "2026-12-08", "new_candidates": 3, "pending_candidates": 2,
        "unlocked": 1, "points_spent": 5, "transferred": 1, "eps_filled": 2,
        "missing_total": 4, "missing_subs": [{"title": "沧元图", "missing": 4}],
        "completed_subs": ["长安的荔枝"], "points": 312,
    })
    assert "新候选 3 条" in text and "已解锁 1 条" in text and "花费 5 积分" in text
    assert "补齐 2 集" in text and "缺 4 集" in text and "积分余额：312" in text
    assert "今日完成：《长安的荔枝》" in text

    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv")
            models.update_sub(db, sub_id, missing_eps_json='["S01E41","S01E42"]',
                              owned_eps_count=40)
            models.upsert_candidate(db, sub_id, source="jying", slug="a",
                                    title="沧元图 第41集", status="pending")
            uid = models.add_unlock_log(db, source="jying", sub_id=sub_id, slug="a",
                                        points_before=317, points_after=312,
                                        episode_range="第41集", status="ok")
            models.add_transfer(db, unlock_id=uid, pan="guangya",
                                share_url="https://example.invalid/s/a", status="ok")
            stats = collect_briefing_stats(db, points=312)
            assert stats["new_candidates"] == 1
            assert stats["unlocked"] == 1 and stats["points_spent"] == 5
            assert stats["transferred"] == 1 and stats["eps_filled"] == 1
            assert stats["missing_total"] == 2
            assert "沧元图" in build_daily_briefing(stats)

    asyncio.run(_run())


def test_emby_parse_functions():
    from app.tesee.clients.emby import parse_episode_items, parse_series_items

    series = parse_series_items({"Items": [{
        "Id": "emby-1", "Name": "沧元图", "ProductionYear": 2023,
        "ProviderIds": {"Tmdb": "229192"}, "ImageTags": {"Primary": "tag1"},
        "Overview": "少年孟川",
    }, {"Id": "", "Name": "无ID"}]})
    assert len(series) == 1 and series[0]["tmdb_id"] == "229192" and series[0]["year"] == "2023"
    pairs = parse_episode_items({"Items": [
        {"ParentIndexNumber": 1, "IndexNumber": 1},
        {"ParentIndexNumber": 1, "IndexNumber": 2},
        {"ParentIndexNumber": 0, "IndexNumber": 5},
        {"IndexNumber": 0},
    ]})
    assert pairs == {(1, 1), (1, 2), (1, 5)}


def test_migration_adds_columns_idempotent():
    from app.db import Database

    with tempfile.TemporaryDirectory() as tmp:
        path = os.path.join(tmp, "old.db")
        conn = sqlite3.connect(path)
        # 旧版表结构（完善前的列集合），验证 ALTER 幂等加列
        conn.executescript("""
            CREATE TABLE tesee_sub_rules (
                id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL,
                sort INTEGER NOT NULL DEFAULT 0, enabled INTEGER NOT NULL DEFAULT 1,
                media_type TEXT NOT NULL DEFAULT '', include_words TEXT NOT NULL DEFAULT '',
                exclude_words TEXT NOT NULL DEFAULT '', resolution TEXT NOT NULL DEFAULT '',
                uploader TEXT NOT NULL DEFAULT '', sources TEXT NOT NULL DEFAULT '',
                min_size TEXT NOT NULL DEFAULT '', max_size TEXT NOT NULL DEFAULT '',
                max_points INTEGER NOT NULL DEFAULT 0, free_only INTEGER NOT NULL DEFAULT 0,
                pans TEXT NOT NULL DEFAULT 'guangya', min_eps INTEGER NOT NULL DEFAULT 0,
                auto_unlock INTEGER NOT NULL DEFAULT 1,
                auto_transfer INTEGER NOT NULL DEFAULT 1,
                wait_upgrade INTEGER NOT NULL DEFAULT 0, target_res TEXT NOT NULL DEFAULT ''
            );
            CREATE TABLE tesee_subs (
                id INTEGER PRIMARY KEY AUTOINCREMENT, media_type TEXT NOT NULL DEFAULT 'tv',
                tmdb_id TEXT NOT NULL DEFAULT '', title TEXT NOT NULL,
                year TEXT NOT NULL DEFAULT '', poster_path TEXT NOT NULL DEFAULT '',
                enabled INTEGER NOT NULL DEFAULT 1, rule_id INTEGER,
                pan_pref TEXT NOT NULL DEFAULT 'guangya',
                wait_upgrade INTEGER NOT NULL DEFAULT 0, target_res TEXT NOT NULL DEFAULT '',
                state TEXT NOT NULL DEFAULT 'following',
                state_reason TEXT NOT NULL DEFAULT '', last_check TEXT NOT NULL DEFAULT '',
                created TEXT NOT NULL DEFAULT ''
            );
            CREATE TABLE tesee_transfers (
                id INTEGER PRIMARY KEY AUTOINCREMENT, ts TEXT NOT NULL DEFAULT '',
                unlock_id INTEGER, pan TEXT NOT NULL DEFAULT '',
                share_url TEXT NOT NULL DEFAULT '', target_dir TEXT NOT NULL DEFAULT '',
                status TEXT NOT NULL DEFAULT '', error TEXT NOT NULL DEFAULT '',
                detail TEXT NOT NULL DEFAULT ''
            );
            INSERT INTO tesee_subs (id, title, state) VALUES (1, '旧订阅', 'following');
        """)
        conn.commit()
        conn.close()
        db = Database(path)
        db.init()
        db.init()  # 幂等：重复执行不报错
        cols = {r["name"] for r in db.query_all("PRAGMA table_info(tesee_subs)")}
        assert {"owned_eps_count", "candidate_max_ep", "missing_eps_json",
                "completed", "emby_item_id"} <= cols
        rule_cols = {r["name"] for r in db.query_all("PRAGMA table_info(tesee_sub_rules)")}
        assert {"ep_min", "ep_max", "min_resolution", "subtitle_req",
                "max_points_per_ep"} <= rule_cols
        tr_cols = {r["name"] for r in db.query_all("PRAGMA table_info(tesee_transfers)")}
        assert {"retry_count", "next_retry_at"} <= tr_cols
        assert db.query_one("SELECT title FROM tesee_subs WHERE id=1")["title"] == "旧订阅"
        tables = {r["name"] for r in db.query_all(
            "SELECT name FROM sqlite_master WHERE type='table'")}
        assert "tesee_candidates" in tables


# ---------------------------------------------------------------------------
# 引擎：评分取优 / 门控 / 汇总 / 完成 / 重试幂等 / Emby 跟踪
# ---------------------------------------------------------------------------
def test_engine_picks_best_candidate_per_episode():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv",
                                         pans="guangya", auto_unlock=True,
                                         auto_transfer=True)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       rule_id=rule_id, pan_pref="guangya")
            notes = []
            jying = FakeJying([
                _cand(slug="bad", res="720p", title="沧元图 第42集 720P 生肉",
                      episode_range="第42集", size_bytes=int(300e6), points=1),
                _cand(slug="good", res="2160p", title="沧元图 第42集 2160P 中字",
                      episode_range="第42集", size_bytes=int(3e9), points=9),
            ])
            guangya = FakeGuangya()
            engine = _engine(db, FakeSettings(), jying, guangya, notes)
            summary = await engine.run_once()
            assert summary["transferred"] == 1, summary
            assert jying.unlocks == 1, "同集多候选只应解锁评分最高者"
            cands = {c.slug: c for c in models.list_candidates(db, sub_id)}
            assert cands["good"].status == "transferred"
            assert cands["bad"].status == "skipped"
            assert "非缺集" in cands["bad"].rule_explanation

    asyncio.run(_run())


def test_engine_gate_closed_collects_candidates_and_summary():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv",
                                         pans="guangya", auto_unlock=True,
                                         auto_transfer=True)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       rule_id=rule_id, pan_pref="guangya")
            notes = []
            settings = FakeSettings({"auto_unlock": "0", "unlock_daily_max": "0"})
            jying = FakeJying([
                _cand(slug="a", episode_range="第41集", title="沧元图 第41集 1080P 中字"),
                _cand(slug="b", episode_range="第42集", title="沧元图 第42集 1080P 中字"),
            ])
            engine = _engine(db, settings, jying, FakeGuangya(), notes)
            summary = await engine.run_once()
            assert jying.unlocks == 0
            assert summary["new_candidates"] == 2, summary
            cands = models.list_candidates(db, sub_id)
            assert len(cands) == 2 and all(c.status == "pending" for c in cands)
            summaries = [n for n in notes if "新候选汇总" in n]
            assert len(summaries) == 1, notes  # 同轮多条合并一条
            assert "第41集" in summaries[0] and "第42集" in summaries[0]
            # 缺集已落库
            sub = models.get_sub(db, sub_id)
            assert sub.candidate_max_ep == 42
            assert "S01E42" in sub.missing_eps_json
            # 手动解锁被门控拦截
            result = await engine.manual_unlock_candidate(cands[0].id)
            assert result["ok"] is False and "门控关闭，不可解锁" in result["reason"]
            assert jying.unlocks == 0
            # 忽略后不再处理
            assert engine.ignore_candidate(cands[0].id)
            summary2 = await engine.run_once()
            assert summary2["new_candidates"] == 0
            assert models.get_candidate(db, cands[0].id).status == "ignored"

    asyncio.run(_run())


def test_engine_new_candidate_summary_switch_off():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv", pans="guangya")
            models.create_sub(db, title="沧元图", media_type="tv", rule_id=rule_id)
            notes = []
            settings = FakeSettings({"auto_unlock": "0", "unlock_daily_max": "0",
                                     "tg_notify_new_candidate": "0"})
            engine = _engine(db, settings, FakeJying([_cand()]), FakeGuangya(), notes)
            await engine.run_once()
            assert not [n for n in notes if "新候选汇总" in n]

    asyncio.run(_run())


def test_engine_completion_marks_done_and_notifies():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv",
                                         pans="guangya", auto_unlock=True,
                                         auto_transfer=True)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       rule_id=rule_id, pan_pref="guangya")
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying([_cand()]), FakeGuangya(), notes)
            summary = await engine.run_once()
            assert summary["transferred"] == 1, summary
            sub = models.get_sub(db, sub_id)
            assert sub.completed is True
            assert sub.state == "done", sub.state_reason
            assert sub.owned_eps_count == 42 and sub.missing_eps_json == "[]"
            assert any("已完结" in n for n in notes), notes

    asyncio.run(_run())


def test_transfer_retry_queue_idempotent_unlock():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv",
                                         pans="guangya", auto_unlock=True,
                                         auto_transfer=True)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       rule_id=rule_id, pan_pref="guangya")
            notes = []
            jying = FakeJying([_cand()])
            guangya = FakeGuangya(fail_times=1)  # 首转网络失败进重试队列
            engine = _engine(db, FakeSettings(), jying, guangya, notes)
            summary = await engine.run_once()
            assert summary["transferred"] == 0 and jying.unlocks == 1
            cand = models.list_candidates(db, sub_id)[0]
            assert cand.status == "unlocked" and cand.unlock_id
            transfers = models.list_transfers(db)
            assert transfers[0].status == "failed"
            assert transfers[0].next_retry_at, "失败应排定下次重试"
            assert transfers[0].retry_count == 0
            # 把重试时刻拨到过去后处理队列：成功且不重复解锁
            models.update_transfer(db, transfers[0].id,
                                   next_retry_at="2000-01-01T00:00:00+00:00")
            result = await engine.transfer_engine.process_retry_queue()
            assert result["succeeded"] == 1, result
            assert jying.unlocks == 1, "重试转存不得重复解锁扣分"
            assert guangya.calls == 2
            row = models.list_transfers(db)[0]
            assert row.status == "ok" and row.retry_count == 1 and row.next_retry_at == ""
            assert len(models.list_unlock_logs(db)) == 1

    asyncio.run(_run())


def test_engine_tracking_from_local_library():
    """已入库集数来自本地 ms_items（2026-12-11 起替代旧 Emby 查询）。"""
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       tmdb_id="229192")
            lib_id = db.ms_create_library({"name": "国漫", "type": "tv"})
            series_id = db.ms_upsert_item({
                "library_id": lib_id, "type": "series", "tmdb_id": 229192,
                "title": "沧元图", "path": "/media/国漫/沧元图",
            })
            season_id = db.ms_upsert_item({
                "library_id": lib_id, "type": "season", "parent_id": series_id,
                "season_no": 1, "title": "Season 1",
                "path": "/media/国漫/沧元图/Season 1",
            })
            for ep in range(1, 41):
                db.ms_upsert_item({
                    "library_id": lib_id, "type": "episode",
                    "parent_id": season_id, "season_no": 1, "episode_no": ep,
                    "title": f"E{ep}",
                    "path": f"/media/国漫/沧元图/Season 1/E{ep}.strm",
                })
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            sub = models.get_sub(db, sub_id)
            tracking = await engine.refresh_tracking(sub, candidate_max_ep=42)
            assert tracking["missing"] == {(1, 41), (1, 42)}
            sub = models.get_sub(db, sub_id)
            assert sub.owned_eps_count == 40
            assert "S01E41" in sub.missing_eps_json

    asyncio.run(_run())


def test_scheduler_briefing_and_retry_jobs():
    from app.tesee.scheduler import Scheduler

    class FakeSubs:
        transfer_engine = SimpleNamespace(
            process_retry_queue=lambda: {"checked": 1, "succeeded": 1, "failed": 0})

        async def send_daily_briefing(self):
            return {"text": "简报", "sent": True}

        async def run_once(self):
            return {"ok": True}

        async def run_radar_once(self):
            return {"ok": True}

    async def _run():
        sched = Scheduler(None, FakeSettings({"daily_briefing_time": "09:30"}),
                          FakeSubs(), SimpleNamespace(run_once=lambda force=True: {}))
        assert sched._briefing_time() == (9, 30)
        nxt = sched._next_briefing()
        assert (nxt.hour, nxt.minute) == (9, 30)
        result = await sched.run_job_now("daily_briefing")
        assert result["sent"] is True
        result = await sched.run_job_now("transfer_retry")
        assert result["checked"] == 1

    asyncio.run(_run())


def test_unlocked_candidate_retry_bypasses_gate_without_reunlock():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv",
                                         pans="guangya", auto_unlock=True,
                                         auto_transfer=True)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       rule_id=rule_id, pan_pref="guangya")
            notes = []
            jying = FakeJying([_cand()])
            guangya = FakeGuangya(fail_times=1)
            settings = FakeSettings()
            engine = _engine(db, settings, jying, guangya, notes)
            await engine.run_once()
            cand = models.list_candidates(db, sub_id)[0]
            assert cand.status == "unlocked" and jying.unlocks == 1
            # 关门控后重试转存：不花积分，不受门控拦截，且不重复解锁
            settings.values["auto_unlock"] = "0"
            settings.values["unlock_daily_max"] = "0"
            result = await engine.manual_unlock_candidate(cand.id)
            assert result["ok"] is True, result
            assert jying.unlocks == 1
            assert models.get_candidate(db, cand.id).status == "transferred"

    asyncio.run(_run())


class FakeGuangyaDeadLink:
    """转存恒抛 invalid（分享已失效）——复现死链接转存死循环场景。"""

    def __init__(self):
        self.calls = 0

    async def transfer_share(self, link, target_dir=""):
        from app.tesee.errors import ClientError

        self.calls += 1
        raise ClientError("分享已失效", kind="invalid")


def test_invalid_link_transfer_marks_candidate_terminal():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv",
                                         pans="guangya", auto_unlock=True,
                                         auto_transfer=True)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       rule_id=rule_id, pan_pref="guangya")
            notes = []
            jying = FakeJying([_cand()])
            guangya = FakeGuangyaDeadLink()
            engine = _engine(db, FakeSettings(), jying, guangya, notes)
            await engine.run_once()
            cand = models.list_candidates(db, sub_id)[0]
            assert cand.status == "invalid", cand
            assert "转存终态" in cand.rule_explanation and "invalid_link" in cand.rule_explanation
            assert jying.unlocks == 1 and guangya.calls == 1
            unlock = models.get_unlock_log(db, cand.unlock_id)
            assert unlock is not None and unlock.status == "invalid_link", unlock
            failures = [n for n in notes if "转存失败" in n]
            assert len(failures) == 1, notes
            # 下一轮轮询：终态候选不再转存、不再解锁、不再刷通知
            await engine.run_once()
            assert guangya.calls == 1, "死链接不应被重复转存"
            assert jying.unlocks == 1, "不应重复解锁"
            assert len([n for n in notes if "转存失败" in n]) == 1, notes
            assert models.get_candidate(db, cand.id).status == "invalid"
            # 手动解锁也被拒（防凭失效记录重走解锁花积分）
            result = await engine.manual_unlock_candidate(cand.id)
            assert result["ok"] is False and result["action"] == "invalid", result
            assert jying.unlocks == 1 and guangya.calls == 1

    asyncio.run(_run())


def test_plain_transfer_failure_keeps_unlocked_and_retries():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(db, name="剧集规则", media_type="tv",
                                         pans="guangya", auto_unlock=True,
                                         auto_transfer=True)
            sub_id = models.create_sub(db, title="沧元图", media_type="tv",
                                       rule_id=rule_id, pan_pref="guangya")
            notes = []
            jying = FakeJying([_cand()])
            guangya = FakeGuangya(fail_times=1)  # 首次网络失败（failed，非终态）
            engine = _engine(db, FakeSettings(), jying, guangya, notes)
            await engine.run_once()
            cand = models.list_candidates(db, sub_id)[0]
            assert cand.status == "unlocked", cand
            unlock = models.get_unlock_log(db, cand.unlock_id)
            assert unlock is not None and unlock.status == "ok", unlock
            # 下一轮自动重试成功（凭既有解锁，不重复扣分）
            await engine.run_once()
            assert guangya.calls == 2
            assert jying.unlocks == 1
            assert models.get_candidate(db, cand.id).status == "transferred"

    asyncio.run(_run())


def test_transfer_failure_notify_dedup_per_link_and_status():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            notes = []
            guangya = FakeGuangyaDeadLink()
            from app.tesee.engine.transfer import TransferEngine

            engine = TransferEngine(db, FakeSettings(), {"guangya": guangya},
                                    notify=notes.append)
            link = "https://www.guangyapan.com/s/gDeadLink1"
            unlock1 = models.add_unlock_log(db, source="jying", title="沧元图",
                                            link=link, status="ok")
            first = await engine.transfer_link(link, unlock_id=unlock1)
            assert first.ok is False and first.status == "invalid_link"
            second = await engine.transfer_link(link, unlock_id=unlock1)
            assert second.ok is False and second.status == "invalid_link"
            failures = [n for n in notes if "转存失败" in n]
            assert len(failures) == 1, notes  # 同一死链接只通知一次
            # 换一条链接（新情况）仍通知
            link2 = "https://www.guangyapan.com/s/gDeadLink2"
            unlock2 = models.add_unlock_log(db, source="jying", title="沧元图",
                                            link=link2, status="ok")
            await engine.transfer_link(link2, unlock_id=unlock2)
            assert len([n for n in notes if "转存失败" in n]) == 2, notes

    asyncio.run(_run())


def test_send_daily_briefing_respects_switch():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            models.create_sub(db, title="沧元图", media_type="tv")
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            result = await engine.send_daily_briefing()
            assert result["sent"] is True
            assert any("追更简报" in n for n in notes)
            notes.clear()
            engine2 = _engine(db, FakeSettings({"tg_notify_daily_briefing": "0"}),
                              FakeJying(), FakeGuangya(), notes)
            result = await engine2.send_daily_briefing()
            assert result["sent"] is False and notes == []
            assert "追更简报" in result["text"]  # 组装仍可单测

    asyncio.run(_run())


# ---------------------------------------------------------------------------
# Web：TMDB 选片填充 / Emby 一键建 / 门控拦截 / 设置
# ---------------------------------------------------------------------------
class FakeTMDB:
    async def search(self, query, media_type=""):
        return [{
            "tmdb_id": "229192", "id": 229192, "title": "沧元图", "year": "2023",
            "media_type": "tv", "poster_path": "/poster.jpg",
            "overview": "少年孟川的故事", "vote_average": 8.5,
        }]

    async def details(self, tmdb_id, media_type):
        return {"status": "Returning Series", "number_of_episodes": 100}


class FakeEmbyWeb:
    def configured(self):
        return True

    async def list_series(self, limit=200):
        return [{"emby_id": "emby-1", "title": "沧元图", "year": "2023",
                 "tmdb_id": "229192", "media_type": "tv", "overview": "少年孟川"}]

    async def series_episodes(self, emby_id):
        return {(1, 1), (1, 2), (1, 3)}


class FakeTG:
    def __init__(self):
        self.sent = []

    async def send_message(self, text, chat_id=None, buttons=None):
        self.sent.append(text)
        return {"ok": True}


@pytest.fixture()
def app(tmp_path):
    application = create_app(tmp_path / "data", start_watcher=False)
    application.state.settings.set("tesee_scheduler_enabled", "0")
    return application


@pytest.fixture()
def client(app):
    with TestClient(app) as c:
        yield c


def do_setup(client: TestClient):
    resp = client.post("/setup", data={"username": "admin", "password": PASSWORD,
                                       "confirm": PASSWORD}, follow_redirects=False)
    assert resp.status_code == 303, resp.text


def _wire_runtime(app, jying, guangya, notes):
    settings = app.state.settings
    settings.set("search_interval_sec", "0")
    engine = _engine(app.state.db, settings, jying, guangya, notes,
                     extra_clients={"tmdb": FakeTMDB(), "emby": FakeEmbyWeb(),
                                    "tg": FakeTG()})
    runtime = SimpleNamespace(
        _loop=None,
        clients={"tmdb": FakeTMDB(), "emby": FakeEmbyWeb(), "tg": FakeTG(),
                 "jying": jying, "guangya": guangya},
        transfer_engine=engine.transfer_engine,
        subs_engine=engine,
        checkin_engine=SimpleNamespace(),
        scheduler=SimpleNamespace(),
    )
    runtime.run_job_now = lambda name: {"errors": []}
    runtime.run_coro = lambda coro: asyncio.run(coro)
    app.state.tesee = runtime
    return runtime, engine


def test_web_tmdb_pick_fills_form_and_creates(app, client):
    do_setup(client)
    app.state.settings.set_secret("tmdb_api_key", "fake-key")
    _wire_runtime(app, FakeJying(), FakeGuangya(), [])
    page = client.get("/tesee/subs/new", params={"q": "沧元图", "media_type": "tv"})
    assert page.status_code == 200
    assert "沧元图" in page.text and "2023" in page.text
    assert "poster.jpg" in page.text  # 海报
    assert "data-fill-tmdb" in page.text  # 选定自动填表单
    assert 'id="manual-tmdb-id"' in page.text  # 高级手填入口保留
    # 按选片结果提交：tmdb_id/media_type/标题/年份/海报自动填充落库
    resp = client.post("/tesee/subs", data={
        "title": "沧元图", "media_type": "tv", "tmdb_id": "229192",
        "year": "2023", "poster_path": "/poster.jpg", "pan_pref": "guangya",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    sub = models.list_subs(app.state.db)[0]
    assert (sub.tmdb_id, sub.media_type, sub.year, sub.poster_path) == \
        ("229192", "tv", "2023", "/poster.jpg")


def test_web_emby_one_click_subscribe(app, client):
    do_setup(client)
    app.state.settings.set_secret("emby_api_key", "fake-emby-key")
    _wire_runtime(app, FakeJying(), FakeGuangya(), [])
    page = client.get("/tesee/subs/new", params={"emby": "1"})
    assert page.status_code == 200
    assert "沧元图" in page.text and "已入库 3 集" in page.text
    resp = client.post("/tesee/subs/from-emby", data={"emby_id": "emby-1"},
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    sub = models.list_subs(app.state.db)[0]
    assert sub.emby_item_id == "emby-1"
    assert sub.tmdb_id == "229192"
    assert sub.owned_eps_count == 3  # 自动带已入库集数
    assert sub.candidate_max_ep == 3
    detail = client.get(f"/tesee/subs/{sub.id}")
    assert "已入库 3" in detail.text


def test_web_settings_new_switches_persist(app, client):
    do_setup(client)
    _wire_runtime(app, FakeJying(), FakeGuangya(), [])
    resp = client.post("/settings/subs", data={
        "unlock_daily_max": "0", "unlock_max_per_run": "3",
        "subs_interval_minutes": "30", "radar_interval_minutes": "20",
        "checkin_time": "06:13", "daily_briefing_time": "08:30",
        "transfer_retry_max": "5", "transfer_retry_base_sec": "120",
        "candidate_score_weight_resolution": "50",
        "candidate_source_priority": "jying,hdhaven",
        "tg_notify_new_candidate": "1",
        # tg_notify_daily_briefing 不传 = 关
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    settings = app.state.settings
    # TG 分事件开关在设置中心通知组保存
    client.post("/settings/notify", data={
        "tg_notify_enabled": "1", "tg_notify_new_candidate": "1",
    }, follow_redirects=False)
    assert settings.get("tg_notify_new_candidate") == "1"
    assert settings.get("tg_notify_daily_briefing") == "0"
    assert settings.get("daily_briefing_time") == "08:30"
    assert settings.get("transfer_retry_max") == "5"
    assert settings.get("candidate_score_weight_resolution") == "50.0"
    assert settings.get("candidate_source_priority") == "jying,hdhaven"
    page = client.get("/tesee/subs/settings")
    # 简报开关在追更设置页；TG 分事件开关在设置中心通知组
    assert "每日追更简报" in page.text
    assert "新候选汇总通知" in client.get("/settings").text


def test_web_rule_new_fields_persist(app, client):
    do_setup(client)
    _wire_runtime(app, FakeJying(), FakeGuangya(), [])
    resp = client.post("/tesee/rules", data={
        "name": "增强规则", "media_type": "tv", "pans": ["guangya"], "enabled": "1",
        "ep_min": "1", "ep_max": "42", "min_resolution": "1080p",
        "subtitle_req": "zh", "max_points_per_ep": "3",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    rule = [r for r in models.list_rules(app.state.db) if r.name == "增强规则"][0]
    assert (rule.ep_min, rule.ep_max, rule.min_resolution,
            rule.subtitle_req, rule.max_points_per_ep) == (1, 42, "1080p", "zh", 3)


# ---------------------------------------------------------------------------
# 本地冒烟：全流程
# ---------------------------------------------------------------------------
def test_smoke_full_flow(app, client):
    do_setup(client)
    settings = app.state.settings
    settings.set_secret("tmdb_api_key", "fake-key")
    notes: list[str] = []
    jying = FakeJying([
        _cand(slug="full", title="沧元图 全42集 1080P 中字", episode_range="全42集"),
        _cand(slug="ep42", title="沧元图 第42集 720P", episode_range="第42集",
              res="720p", size_bytes=int(300e6), points=2),
    ])
    guangya = FakeGuangya()
    _runtime, engine = _wire_runtime(app, jying, guangya, notes)
    db = app.state.db

    # 1) mock TMDB 选片建订阅
    page = client.get("/tesee/subs/new", params={"q": "沧元图", "media_type": "tv"})
    assert "229192" in page.text
    rule_id = models.create_rule(db, name="剧集规则", media_type="tv", pans="guangya",
                                 auto_unlock=True, auto_transfer=True)
    resp = client.post("/tesee/subs", data={
        "title": "沧元图", "media_type": "tv", "tmdb_id": "229192", "year": "2023",
        "poster_path": "/poster.jpg", "rule_id": str(rule_id), "pan_pref": "guangya",
    }, follow_redirects=False)
    assert resp.status_code == 303, resp.text
    sub_id = models.list_subs(db)[0].id

    # 2) 门控关闭（生产默认 auto_unlock=0/daily=0）下轮询命中候选
    assert settings.get("auto_unlock") == "0"
    summary = asyncio.run(engine.run_once())
    assert summary["new_candidates"] == 2, summary
    assert jying.unlocks == 0
    assert len([n for n in notes if "新候选汇总" in n]) == 1

    # 3) 详情页：缺集清单 + 候选列表 + 门控提示
    detail = client.get(f"/tesee/subs/{sub_id}")
    assert detail.status_code == 200
    assert "S01E42" in detail.text and "缺集" in detail.text
    assert "候选资源" in detail.text and "待处理" in detail.text
    assert "不可解锁" in detail.text
    # 候选来源为聚影（限定候选表区断言：全站顶部状态栏含「积分资源站积分」徽标）
    candidates_html = detail.text.split("候选资源", 1)[1].split("<h2>", 1)[0]
    assert "积分资源站" not in candidates_html
    assert "聚影" in candidates_html

    # 4) 门控关闭下手动解锁被拒
    cand_full = [c for c in models.list_candidates(db, sub_id) if c.slug == "full"][0]
    resp = client.post(f"/tesee/subs/{sub_id}/candidates/{cand_full.id}/unlock",
                       follow_redirects=False)
    assert resp.status_code == 303
    assert "err=" in resp.headers["location"]
    assert jying.unlocks == 0

    # 5) 开启门控后手动解锁 + 转存（评分最高的全集包）
    settings.set("auto_unlock", "1")
    settings.set("unlock_daily_max", "20")
    settings.set("unlock_max_per_run", "3")
    resp = client.post(f"/tesee/subs/{sub_id}/candidates/{cand_full.id}/unlock",
                       follow_redirects=False)
    assert resp.status_code == 303, resp.text
    assert "msg=" in resp.headers["location"], resp.headers["location"]
    assert jying.unlocks == 1 and guangya.calls == 1
    assert models.get_candidate(db, cand_full.id).status == "transferred"
    unlocks = models.list_unlock_logs(db)
    assert unlocks[0].points_before == 100 and unlocks[0].points_after == 95  # 积分审计

    # 6) 完成判定：已完结 + TG 完成通知
    sub = models.get_sub(db, sub_id)
    assert sub.completed is True and sub.state == "done"
    assert sub.owned_eps_count == 42 and sub.missing_eps_json == "[]"
    assert any("已完结" in n for n in notes), notes
    detail = client.get(f"/tesee/subs/{sub_id}")
    assert "已完结" in detail.text and "已转存" in detail.text
