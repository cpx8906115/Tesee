"""电影订阅状态修正 + 追更紧凑卡测试。

复现 2026-12-09《致命弯道》：转存已成功（transfer ok）但订阅仍显示
「转存失败（failed）」+ 已入库 0——电影判定从不查 Emby 电影库、成功
转存不计入完成、state_reason 粘滞旧失败。全部 mock，不联网。
"""
from __future__ import annotations

import asyncio
import sys
import tempfile
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.tesee import models  # noqa: E402
from tests.test_tesee_subs_enhanced import (  # noqa: E402
    FakeGuangya,
    FakeJying,
    FakeSettings,
    _engine,
    _make_db,
)

ROOT = Path(__file__).resolve().parents[1]


class FakeEmbyMovie:
    def __init__(self, found=True):
        self.found = found
        self.calls = []

    def configured(self):
        return True

    async def find_movie(self, tmdb_id="", title=""):
        self.calls.append((tmdb_id, title))
        if not self.found:
            return None
        return {"emby_id": "emby-movie-1", "title": title, "tmdb_id": tmdb_id}

    async def find_series(self, tmdb_id="", title=""):
        return None

    async def series_episodes(self, emby_id):
        return set()


def _seed_movie_sub(db, *, stale_reason="转存失败（failed）"):
    sub_id = models.create_sub(
        db, title="致命弯道", media_type="movie", tmdb_id="630586",
        year="2021", pan_pref="guangya", state_reason=stale_reason,
    )
    unlock_id = db.insert("tesee_unlock_log", {
        "ts": "2026-12-07T01:42:52+00:00", "source": "jying",
        "sub_id": sub_id, "title": "致命弯道 2160p", "slug": "2395:1",
        "pan_type": "guangya", "points_before": 337, "points_after": 337,
        "status": "ok",
    })
    return sub_id, unlock_id


def test_movie_success_transfer_clears_stale_failure():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id, unlock_id = _seed_movie_sub(db)
            models.add_transfer(db, unlock_id=unlock_id, pan="guangya",
                                status="failed", error="光鸭未登录")
            models.add_transfer(db, unlock_id=unlock_id, pan="guangya",
                                status="ok", detail="转存成功")
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            sub = models.get_sub(db, sub_id)
            tracking = await engine.refresh_tracking(sub)
            assert tracking["completed"] is True
            sub = models.get_sub(db, sub_id)
            assert sub.completed is True and sub.state == "done", sub
            assert sub.owned_eps_count == 1, sub
            assert "失败" not in sub.state_reason, sub.state_reason
            assert "已转存" in sub.state_reason, sub.state_reason
            assert sub.completed_at, sub

    asyncio.run(_run())


def _seed_local_movie(db, tmdb_id=630586):
    lib_id = db.ms_create_library({"name": "电影", "type": "movie"})
    return db.ms_upsert_item({
        "library_id": lib_id, "type": "movie", "tmdb_id": tmdb_id,
        "title": "致命弯道", "path": "/media/电影/致命弯道.strm",
    })


def test_movie_local_lookup_backfills_item_id():
    """2026-12-11 起入库判定查本地 ms_items（旧 Emby 已删除）。"""
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id, _unlock_id = _seed_movie_sub(db)
            item_id = _seed_local_movie(db)
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            sub = models.get_sub(db, sub_id)
            tracking = await engine.refresh_tracking(sub)
            assert tracking["completed"] is True
            sub = models.get_sub(db, sub_id)
            assert sub.emby_item_id == str(item_id), sub
            assert sub.state == "done" and sub.state_reason == "已入库", sub

    asyncio.run(_run())


def test_tv_local_owned_from_ms_items():
    """剧集已入库集数来自本地 ms_items（series→season→episode 链）。"""
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id = models.create_sub(
                db, title="大夏守墓人", media_type="tv", tmdb_id="281538",
                total_eps=59,
            )
            lib_id = db.ms_create_library({"name": "国漫", "type": "tv"})
            series_id = db.ms_upsert_item({
                "library_id": lib_id, "type": "series", "tmdb_id": 281538,
                "title": "大夏守墓人", "path": "/media/国漫/大夏守墓人",
            })
            season_id = db.ms_upsert_item({
                "library_id": lib_id, "type": "season", "parent_id": series_id,
                "season_no": 1, "title": "Season 1",
                "path": "/media/国漫/大夏守墓人/Season 1",
            })
            for ep in range(1, 24):
                db.ms_upsert_item({
                    "library_id": lib_id, "type": "episode",
                    "parent_id": season_id, "season_no": 1, "episode_no": ep,
                    "title": f"E{ep}",
                    "path": f"/media/国漫/大夏守墓人/Season 1/E{ep}.strm",
                })
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            sub = models.get_sub(db, sub_id)
            owned = engine._local_owned(sub)
            assert owned == {(1, ep) for ep in range(1, 24)}, owned
            tracking = await engine.refresh_tracking(sub, candidate_max_ep=59)
            assert len(tracking["owned"]) == 23, tracking
            assert len(tracking["missing"]) == 36, tracking

    asyncio.run(_run())


def test_movie_latest_failure_still_shown_and_clears_after_success():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id, unlock_id = _seed_movie_sub(db, stale_reason="检查失败：旧错误")
            models.add_transfer(db, unlock_id=unlock_id, pan="guangya",
                                status="needs_login", error="光鸭未登录")
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            sub = models.get_sub(db, sub_id)
            tracking = await engine.refresh_tracking(sub)
            assert tracking["completed"] is False
            sub = models.get_sub(db, sub_id)
            assert sub.state_reason == "转存失败（needs_login）", sub.state_reason
            assert sub.owned_eps_count == 0
            # 成功转存落地后旧失败立即清除
            models.add_transfer(db, unlock_id=unlock_id, pan="guangya", status="ok")
            sub = models.get_sub(db, sub_id)
            await engine.refresh_tracking(sub)
            sub = models.get_sub(db, sub_id)
            assert sub.completed is True and "失败" not in sub.state_reason, sub

    asyncio.run(_run())


def test_tv_state_reason_recomputed_not_sticky():
    async def _run():
        with tempfile.TemporaryDirectory() as tmp:
            db = _make_db(tmp)
            sub_id = models.create_sub(
                db, title="沧元图", media_type="tv", tmdb_id="229192",
                state_reason="转存失败（failed）",
            )
            unlock_id = db.insert("tesee_unlock_log", {
                "ts": "2026-12-07T00:00:00+00:00", "source": "jying",
                "sub_id": sub_id, "title": "沧元图 第1集", "slug": "s1",
                "pan_type": "guangya", "episode_range": "第1集", "status": "ok",
            })
            models.add_transfer(db, unlock_id=unlock_id, pan="guangya", status="failed")
            models.add_transfer(db, unlock_id=unlock_id, pan="guangya", status="ok")
            notes = []
            engine = _engine(db, FakeSettings(), FakeJying(), FakeGuangya(), notes)
            sub = models.get_sub(db, sub_id)
            await engine.refresh_tracking(sub)
            sub = models.get_sub(db, sub_id)
            assert "失败" not in sub.state_reason, sub.state_reason
            assert sub.owned_eps_count == 1, sub

    asyncio.run(_run())


def test_unlock_enrich_points_and_status_labels():
    from app.tesee.web import _enrich_unlock

    zero = _enrich_unlock({"status": "ok", "points_before": 337, "points_after": 337,
                            "pan_type": "guangya", "source": "jying"})
    assert zero["points_text"] == "337 → 337（0 积分）"
    assert zero["status_label"] == "成功" and zero["badge"] == "ok"
    spent = _enrich_unlock({"status": "ok", "points_before": 337, "points_after": 332})
    assert spent["points_text"] == "337 → 332（-5）"
    failed = _enrich_unlock({"status": "invalid_link", "points_before": None,
                              "points_after": None})
    assert failed["status_label"] == "链接失效" and failed["points_text"] == "—"


def test_emby_find_movie_parses_provider_ids():
    import httpx

    from app.tesee.clients.emby import EmbyClient

    def handler(request):
        assert request.url.params.get("IncludeItemTypes") == "Movie"
        return httpx.Response(200, json={"Items": [{
            "Id": "m1", "Name": "致命弯道", "ProductionYear": 2021,
            "ProviderIds": {"Tmdb": "630586"},
        }]})

    async def _run():
        client = EmbyClient(
            {"emby_url": "http://emby.local", "emby_api_key": "k"},
            transport=httpx.MockTransport(handler),
        )
        found = await client.find_movie(tmdb_id="630586", title="致命弯道")
        assert found and found["emby_id"] == "m1" and found["media_type"] == "movie"

    asyncio.run(_run())


def test_tesee_pages_use_compact_record_cards():
    templates = ROOT / "app" / "templates"
    for name in ("tesee_subs.html", "tesee_sub_detail.html", "tesee_unlocks.html",
                 "tesee_transfers.html", "tesee_checkins.html", "tesee_radar.html",
                 "tesee_logs.html"):
        text = (templates / name).read_text(encoding="utf-8")
        assert "<table" not in text, f"{name} 仍用表格转卡片"
        assert ("record-card" in text or "log-row" in text) and "pill pill-" in text, name
        assert 'or "—"' not in text, f"{name} 仍有孤立占位"
    subs = (templates / "tesee_subs.html").read_text(encoding="utf-8")
    assert "sub-poster" in subs and "owned_text" in subs
    assert "btn-danger-ghost" in subs
    unlocks = (templates / "tesee_unlocks.html").read_text(encoding="utf-8")
    assert "status_label" in unlocks and "points_text" in unlocks
    rules = (templates / "tesee_rules.html").read_text(encoding="utf-8")
    assert "pill pill-ok" in rules and "btn-danger-ghost" in rules
    css = (ROOT / "app" / "static" / "app.css").read_text(encoding="utf-8")
    for needle in (".record-card", ".record-meta", ".sub-poster", ".detail-meta"):
        assert needle in css, needle
