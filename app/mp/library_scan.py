"""全库缺集扫描：扫 Emby 剧集库生成缺集报告，缓存落库，可一键建订阅。

预期集数：优先 TMDB 每季集数（按 tmdb_id），无 TMDB 数据时回落为
「已入库最大集号」口径（只报中间缺口）。特别篇（第 0 季）不计入缺集。
扫描结果缓存到 mp_library_scan，避免每次打开页面都全扫。
"""

from __future__ import annotations

import csv
import io
from typing import Any

from . import models
from .emby import tmdb_id_of
from .subs_service import subscribed_tmdb_keys


def compute_missing(
    owned: dict[int, set[int]], expected: dict[int, int]
) -> list[dict]:
    """纯函数：由已入库集数与预期集数计算每季缺集。"""
    seasons: list[dict] = []
    all_seasons = sorted(set(owned) | set(expected))
    for season in all_seasons:
        if season <= 0:
            continue
        have = {int(e) for e in owned.get(season, set()) if int(e) > 0}
        total = int(expected.get(season) or (max(have) if have else 0))
        missing = sorted(set(range(1, total + 1)) - have) if total > 0 else []
        seasons.append(
            {
                "season": season,
                "expected": total,
                "owned": sorted(have),
                "owned_count": len(have),
                "missing": missing,
                "missing_count": len(missing),
            }
        )
    return seasons


def _owned_by_season(episodes: list[dict]) -> dict[int, set[int]]:
    owned: dict[int, set[int]] = {}
    for episode in episodes:
        season = episode.get("ParentIndexNumber")
        index = episode.get("IndexNumber")
        if season is None or index is None:
            continue
        owned.setdefault(int(season), set()).add(int(index))
    return owned


async def scan_library(db: Any, emby: Any, tmdb: Any | None = None) -> dict:
    """全库扫描并落库缓存，返回报告 dict。"""
    subs = subscribed_tmdb_keys(db)
    series_items: list[dict] = []
    folders = []
    try:
        folders = await emby.virtual_folders()
    except Exception:
        folders = []
    tv_folders = [
        f for f in folders
        if str(f.get("CollectionType") or "").lower() in ("tvshows", "mixed", "")
    ]
    if tv_folders:
        seen_ids: set[str] = set()
        for folder in tv_folders:
            folder_id = str(folder.get("ItemId") or folder.get("Id") or "")
            for item in await emby.items("Series", parent_id=folder_id):
                item_id = str(item.get("Id") or "")
                if item_id and item_id not in seen_ids:
                    seen_ids.add(item_id)
                    series_items.append(item)
    else:
        series_items = await emby.items("Series")

    rows: list[dict] = []
    missing_series = 0
    missing_episodes = 0
    for series in series_items:
        series_id = str(series.get("Id") or "")
        if not series_id:
            continue
        tmdb_id = tmdb_id_of(series)
        episodes = await emby.series_episodes(series_id)
        owned = _owned_by_season(episodes)
        expected: dict[int, int] = {}
        if tmdb is not None and tmdb_id:
            try:
                expected = await tmdb.season_episode_counts(tmdb_id, "tv")
            except Exception:
                expected = {}
        seasons = compute_missing(owned, expected)
        series_missing = sum(s["missing_count"] for s in seasons)
        if series_missing > 0:
            missing_series += 1
            missing_episodes += series_missing
        sub_id = subs.get(("tv", tmdb_id)) if tmdb_id else None
        rows.append(
            {
                "emby_item_id": series_id,
                "title": str(series.get("Name") or ""),
                "year": str(series.get("ProductionYear") or ""),
                "tmdb_id": tmdb_id,
                "seasons": seasons,
                "owned_total": sum(s["owned_count"] for s in seasons),
                "missing_total": series_missing,
                "subscribed": sub_id is not None,
                "sub_id": sub_id,
            }
        )
    report = {
        "series_count": len(rows),
        "missing_series_count": missing_series,
        "missing_episodes_count": missing_episodes,
        "series": rows,
    }
    models.save_library_scan(db, report)
    return report


def report_to_csv(report: dict) -> str:
    """缺集报告导出 CSV（每行一季）。"""
    buffer = io.StringIO()
    writer = csv.writer(buffer)
    writer.writerow(["剧名", "TMDB ID", "季", "预期集数", "已入库集数", "缺集", "是否已订阅"])
    for series in report.get("series") or []:
        for season in series.get("seasons") or []:
            if not season.get("missing"):
                continue
            writer.writerow(
                [
                    series.get("title", ""),
                    series.get("tmdb_id", ""),
                    season.get("season", ""),
                    season.get("expected", ""),
                    season.get("owned_count", ""),
                    ";".join(str(e) for e in season.get("missing") or []),
                    "是" if series.get("subscribed") else "否",
                ]
            )
    return buffer.getvalue()


def first_missing_season(series_row: dict) -> dict | None:
    for season in series_row.get("seasons") or []:
        if season.get("missing"):
            return season
    return None
