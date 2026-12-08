"""MP 缺集扫描：缺集计算、扫描缓存、CSV 导出、一键订阅带已入库集数。"""
from __future__ import annotations

import sys
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.db import Database
from app.mp import models
from app.mp.library_scan import compute_missing, report_to_csv, scan_library
from app.mp.subs_service import create_subscription
from mp_helpers import FakeEmby, FakeTMDBDiscover


@pytest.fixture()
def db(tmp_path):
    return Database(tmp_path / "test.db")


def _ep(season, episode):
    return {"ParentIndexNumber": season, "IndexNumber": episode}


def test_compute_missing():
    seasons = compute_missing({1: {1, 2, 4}, 2: {1, 2}, 0: {1}}, {1: 5, 2: 2})
    assert [s["season"] for s in seasons] == [1, 2]  # 特别篇不计
    assert seasons[0]["missing"] == [3, 5] and seasons[0]["owned_count"] == 3
    assert seasons[1]["missing"] == []
    # 无预期数据时按最大集号算缺口
    fallback = compute_missing({1: {1, 3}}, {})
    assert fallback[0]["expected"] == 3 and fallback[0]["missing"] == [2]


async def test_scan_library_caches_and_flags(db):
    create_subscription(db, title="已订剧", media_type="tv", tmdb_id="900")
    emby = FakeEmby(
        items=[
            {"Id": "s1", "Type": "Series", "Name": "缺集剧", "ProductionYear": 2024,
             "ProviderIds": {"Tmdb": "800"}},
            {"Id": "s2", "Type": "Series", "Name": "已订剧", "ProductionYear": 2023,
             "ProviderIds": {"Tmdb": "900"}},
            {"Id": "s3", "Type": "Series", "Name": "完整剧", "ProductionYear": 2022,
             "ProviderIds": {"Tmdb": "700"}},
        ],
        episodes={
            "s1": [_ep(1, 1), _ep(1, 2), _ep(1, 4)],
            "s2": [_ep(1, 1)],
            "s3": [_ep(1, 1), _ep(1, 2)],
        },
    )
    tmdb = FakeTMDBDiscover(counts={"800": {1: 5}, "900": {1: 3}, "700": {1: 2}})
    report = await scan_library(db, emby, tmdb=tmdb)
    assert report["series_count"] == 3
    assert report["missing_series_count"] == 2
    assert report["missing_episodes_count"] == 4  # s1 缺 3,5；s2 缺 2,3
    by_title = {s["title"]: s for s in report["series"]}
    assert by_title["缺集剧"]["seasons"][0]["missing"] == [3, 5]
    assert by_title["已订剧"]["subscribed"] is True
    assert by_title["完整剧"]["missing_total"] == 0
    # 缓存落库
    latest = models.latest_library_scan(db)
    assert latest is not None and latest["report"]["series_count"] == 3
    # CSV 导出
    csv_text = report_to_csv(report)
    assert "缺集剧,800,1,5,3,3;5,否" in csv_text
    assert "已订剧,900,1,3,1,2;3,是" in csv_text


async def test_scan_subscribe_carries_owned(db):
    emby = FakeEmby(
        items=[{"Id": "s1", "Type": "Series", "Name": "缺集剧",
                "ProductionYear": 2024, "ProviderIds": {"Tmdb": "800"}}],
        episodes={"s1": [_ep(1, 1), _ep(1, 2), _ep(1, 4)]},
    )
    tmdb = FakeTMDBDiscover(counts={"800": {1: 5}})
    report = await scan_library(db, emby, tmdb=tmdb)
    series = report["series"][0]
    season = series["seasons"][0]
    sub_id, created = create_subscription(
        db, title=series["title"], media_type="tv", tmdb_id=series["tmdb_id"],
        year=series["year"], owned_eps=season["owned"],
        missing_eps=season["missing"], total_eps=season["expected"],
        season=season["season"], emby_item_id=series["emby_item_id"],
    )
    assert created is True
    row = db.query_one("SELECT * FROM tesee_subs WHERE id=?", (sub_id,))
    assert row["owned_eps_count"] == 3 and row["missing_eps_json"] == "[3, 5]"
    assert row["total_eps"] == 5 and row["emby_item_id"] == "s1"
