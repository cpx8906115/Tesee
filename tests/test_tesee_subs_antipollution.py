"""订阅追更防污染测试：TMDB 总集数钳制 / 异名候选防护 / 存量自愈。

复现 2026-12-08《醉梦》幻影缺集：异名剧集（《攻略冷少主》20 集）资源被
关键词串扰记到《醉梦》（TMDB 共 18 集）名下，candidate_max_ep 被污染为
20 后误判缺 E19/E20。全部 mock，不联网。
"""
from __future__ import annotations

import asyncio
import sys
import tempfile
from pathlib import Path
from types import SimpleNamespace

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.tesee import models  # noqa: E402
from tests.test_tesee_subs_enhanced import (  # noqa: E402
    FakeGuangya,
    FakeJying,
    FakeSettings,
    _cand,
    _engine,
    _make_db,
)


class FakeTMDB:
    def __init__(self, detail=None, fail=False):
        self.detail = detail or {
            "status": "Ended",
            "number_of_episodes": 18,
            "seasons": [{"season_number": 1, "episode_count": 18}],
        }
        self.fail = fail
        self.calls = 0

    async def details(self, tmdb_id, media_type):
        self.calls += 1
        if self.fail:
            raise RuntimeError("TMDB 不可用")
        return dict(self.detail)


def seed_local_series(db, tmdb_id, owned, title="醉梦"):
    """把已入库集数种进本地 ms_items（2026-12-11 起引擎查本地库）。"""
    lib_id = db.ms_create_library({"name": "剧集", "type": "tv"})
    series_id = db.ms_upsert_item({
        "library_id": lib_id, "type": "series", "tmdb_id": int(tmdb_id),
        "title": title, "path": f"/media/剧集/{title}",
    })
    season_id = db.ms_upsert_item({
        "library_id": lib_id, "type": "season", "parent_id": series_id,
        "season_no": 1, "title": "Season 1",
        "path": f"/media/剧集/{title}/Season 1",
    })
    for _season, ep in sorted(owned):
        db.ms_upsert_item({
            "library_id": lib_id, "type": "episode", "parent_id": season_id,
            "season_no": 1, "episode_no": ep, "title": f"E{ep}",
            "path": f"/media/剧集/{title}/Season 1/E{ep}.strm",
        })
    return series_id


def test_clamp_and_episode_target():
    from app.tesee.engine.tracking import clamp_candidate_max, episode_target

    assert clamp_candidate_max(20, 18) == 18
    assert clamp_candidate_max(12, 18) == 12
    assert clamp_candidate_max(20, 0) == 20
    assert episode_target(20, 18) == 18
    assert episode_target(12, 18) == 12
    assert episode_target(0, 18) == 18
    assert episode_target(12, 0) == 12
    assert episode_target(0, 0) == 0


def test_missing_bounded_by_total_eps():
    from app.tesee.engine.tracking import compute_missing, evaluate_completion

    owned = {(1, e) for e in range(1, 19)}
    assert compute_missing(owned, 20, total_eps=18) == set()
    assert compute_missing(owned | {(1, 19), (1, 20)}, 20, total_eps=18) == set()
    owned10 = {(1, e) for e in range(1, 11)}
    assert compute_missing(owned10, 12, total_eps=20) == {(1, 11), (1, 12)}
    result = evaluate_completion(owned, 20, total_eps=18)
    assert result["completed"] is True and result["finished"] is False
    result = evaluate_completion(owned, 20, total_eps=18, series_ended=True)
    assert result["completed"] is True and result["finished"] is True
    assert result["target_eps"] == 18


def test_candidate_title_trusted():
    from app.tesee.engine.tracking import candidate_title_trusted

    sub = SimpleNamespace(title="醉梦", year="2026", tmdb_id="279923")
    polluted = _cand(title="攻略冷少主 全20集 2160P", episode_range="全20集")
    trusted, reason = candidate_title_trusted(sub, polluted)
    assert trusted is False and "异名" in reason
    mismatched = _cand(title="醉梦 全20集", tmdb_id="123456")
    trusted, reason = candidate_title_trusted(sub, mismatched)
    assert trusted is False and "TMDB id 不一致" in reason
    english = _cand(title="Dream S01E19 1080P", tmdb_id="279923")
    trusted, _ = candidate_title_trusted(sub, english)
    assert trusted is True
    normal = _cand(title="醉梦 第18集 1080P 中字", episode_range="第18集")
    trusted, _ = candidate_title_trusted(sub, normal)
    assert trusted is True
    noisy = _cand(title="【醉梦】2026 更新至18集 WEB-DL", episode_range="更新至18集")
    trusted, _ = candidate_title_trusted(sub, noisy)
    assert trusted is True


def test_engine_pollution_scenario_no_phantom_missing():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(
                db, name="剧集规则", media_type="tv", pans="guangya",
                auto_unlock=True, auto_transfer=True,
            )
            sub_id = models.create_sub(
                db, title="醉梦", media_type="tv", tmdb_id="279923", year="2026",
                rule_id=rule_id, pan_pref="guangya",
                candidate_max_ep=20, total_eps=18, tmdb_status="Ended",
            )
            notes = []
            jying = FakeJying([
                _cand(slug="polluted", title="攻略冷少主 全20集 2160P 中字",
                      episode_range="全20集", res="2160p", tmdb_id="20453"),
                _cand(slug="real", title="醉梦 全18集 1080P 中字",
                      episode_range="全18集", tmdb_id="279923"),
            ])
            seed_local_series(db, 279923, {(1, e) for e in range(1, 19)})
            engine = _engine(db, FakeSettings(), jying, FakeGuangya(), notes)
            summary = await engine.run_once()
            sub = models.get_sub(db, sub_id)
            assert sub.candidate_max_ep == 18, sub
            assert sub.missing_eps_json == "[]", sub
            assert sub.completed is True and sub.state == "done", sub
            cands = {c.slug: c for c in models.list_candidates(db, sub_id)}
            assert cands["polluted"].status == "skipped"
            assert "异名" in cands["polluted"].rule_explanation
            assert summary["transferred"] == 0
            assert jying.unlocks == 0

    asyncio.run(_run())


def test_engine_tmdb_backfill_and_failure_nonblocking():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id = models.create_sub(
                db, title="醉梦", media_type="tv", tmdb_id="279923",
                candidate_max_ep=20,
            )
            notes = []
            seed_local_series(db, 279923, {(1, e) for e in range(1, 19)})
            engine = _engine(
                db, FakeSettings(), FakeJying(), FakeGuangya(), notes,
                extra_clients={"tmdb": FakeTMDB()},
            )
            await engine.run_once()
            sub = models.get_sub(db, sub_id)
            assert sub.total_eps == 18 and sub.tmdb_status == "Ended", sub
            assert sub.candidate_max_ep == 18 and sub.completed is True, sub

    asyncio.run(_run())

    async def _run_fail():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id = models.create_sub(
                db, title="醉梦", media_type="tv", tmdb_id="279923",
            )
            notes = []
            engine = _engine(
                db, FakeSettings(), FakeJying(), FakeGuangya(), notes,
                extra_clients={"tmdb": FakeTMDB(fail=True)},
            )
            summary = await engine.run_once()
            assert summary["subs_checked"] == 1
            sub = models.get_sub(db, sub_id)
            assert sub.total_eps == 0

    asyncio.run(_run_fail())


def test_engine_self_heal_and_state_revert():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id = models.create_sub(
                db, title="醉梦", media_type="tv", tmdb_id="279923",
                candidate_max_ep=20, total_eps=18, tmdb_status="Ended",
                state="done",
                missing_eps_json='["S01E19", "S01E20"]',
            )
            models.update_sub(db, sub_id, completed=True, completed_at="2026-12-08T00:00:00+00:00")
            notes = []
            seed_local_series(db, 279923, {(1, e) for e in range(1, 19)})
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            sub = models.get_sub(db, sub_id)
            tracking = await engine.refresh_tracking(sub)
            assert tracking["candidate_max_ep"] == 18
            assert tracking["missing"] == set()
            assert tracking["completed"] is True and tracking["finished"] is True
            sub = models.get_sub(db, sub_id)
            assert sub.missing_eps_json == "[]" and sub.state == "done"
            models.update_sub(
                db, sub_id, total_eps=20, tmdb_status="Returning Series",
                candidate_max_ep=20,
            )
            sub = models.get_sub(db, sub_id)
            tracking = await engine.refresh_tracking(sub)
            assert tracking["missing"] == {(1, 19), (1, 20)}
            sub = models.get_sub(db, sub_id)
            assert sub.state == "following" and sub.completed is False
            assert sub.completed_at == ""

    asyncio.run(_run())


def test_engine_normal_chase_still_discovers_new_episode():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            rule_id = models.create_rule(
                db, name="剧集规则", media_type="tv", pans="guangya",
                auto_unlock=True, auto_transfer=True,
            )
            sub_id = models.create_sub(
                db, title="醉梦", media_type="tv", tmdb_id="279923", year="2026",
                rule_id=rule_id, pan_pref="guangya",
                total_eps=20, tmdb_status="Returning Series",
            )
            notes = []
            jying = FakeJying([
                _cand(slug="ep19", title="醉梦 第19集 1080P 中字",
                      episode_range="第19集", tmdb_id="279923"),
            ])
            seed_local_series(db, 279923, {(1, e) for e in range(1, 19)})
            engine = _engine(db, FakeSettings(), jying, FakeGuangya(), notes)
            summary = await engine.run_once()
            assert summary["transferred"] == 1, summary
            sub = models.get_sub(db, sub_id)
            assert sub.missing_eps_json == "[]", sub
            assert sub.completed is True and sub.state != "done", sub

    asyncio.run(_run())
