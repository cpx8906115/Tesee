"""媒体服务端规模验证脚本（手动运行，不进默认 pytest 收集）。

合成 N 部剧 × M 集 STRM 目录树（默认 2500×20 = 5 万集），mock TMDB
返回固定元数据且关闭图片下载，实测：
- 全量扫描耗时
- 增量扫描耗时（无变化重扫）
- Items 分页查询延迟（ParentId 分页 / SearchTerm / Resume，中位数）

用法：
    .venv/bin/python tests/perf_mediaserver_scale.py [--series 2500]
        [--episodes 20] [--keep]

输出 JSON 摘要到 stdout。目标：分页查询 < 200ms 级。
"""

from __future__ import annotations

import argparse
import json
import statistics
import sys
import tempfile
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))

from app.config import SettingsStore  # noqa: E402
from app.crypto import CredentialCipher  # noqa: E402
from app.db import Database  # noqa: E402
from app.mediaserver import build_runtime  # noqa: E402
from app.mediaserver.tmdb_meta import EpisodeMeta, MediaMeta, SeasonMeta  # noqa: E402


class ScaleMetaClient:
    """固定元数据 mock：按 tmdb_id 现生成，不缓存大对象。"""

    def __init__(self, episodes_per_season: int):
        self.episodes_per_season = episodes_per_season

    async def tv_meta(self, tmdb_id):
        return MediaMeta(
            tmdb_id=int(tmdb_id), media_type="tv",
            title=f"规模剧集{tmdb_id}", year=2024, overview="规模测试。",
            genres=["剧情"], episode_runtime_minutes=24,
            seasons={1: SeasonMeta(season_no=1, name="第 1 季")})

    async def season_meta(self, tmdb_id, season_no):
        return SeasonMeta(
            season_no=int(season_no), name="第 1 季",
            episodes={
                ep: EpisodeMeta(ep, f"第{ep}集", "", 24, "")
                for ep in range(1, self.episodes_per_season + 1)
            })

    async def movie_meta(self, tmdb_id):
        return MediaMeta(
            tmdb_id=int(tmdb_id), media_type="movie",
            title=f"规模电影{tmdb_id}", year=2024, runtime_minutes=100)

    async def search_tv_meta(self, title, year=None, parsed=None):
        return None

    async def search_movie_meta(self, title, year=None, parsed=None):
        return None


def build_tree(root: Path, series_count: int, episodes: int) -> None:
    for s in range(1, series_count + 1):
        season_dir = root / f"规模剧集{s} (2024) {{tmdb-{10000 + s}}}" / "Season 1"
        season_dir.mkdir(parents=True, exist_ok=True)
        for ep in range(1, episodes + 1):
            (season_dir / f"规模剧集{s} S01E{ep:02d}.strm").write_text(
                f"/CloudNAS/115open/规模剧集{s}/S01E{ep:02d}.mkv",
                encoding="utf-8")


def _median_ms(fn, rounds: int = 7) -> float:
    samples = []
    for _ in range(rounds):
        started = time.perf_counter()
        fn()
        samples.append((time.perf_counter() - started) * 1000)
    return round(statistics.median(samples), 2)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--series", type=int, default=2500)
    parser.add_argument("--episodes", type=int, default=20)
    parser.add_argument("--keep", action="store_true")
    args = parser.parse_args()

    tmp = Path(tempfile.mkdtemp(prefix="ms-scale-"))
    print(f"工作目录：{tmp}", file=sys.stderr)
    media_root = tmp / "tv"
    started = time.perf_counter()
    build_tree(media_root, args.series, args.episodes)
    build_sec = time.perf_counter() - started
    total_files = args.series * args.episodes
    print(f"已生成 {total_files} 个 STRM（{build_sec:.1f}s）", file=sys.stderr)

    db = Database(tmp / "test.db")
    settings = SettingsStore(db, CredentialCipher(tmp))
    settings.seed_defaults()
    runtime = build_runtime(
        db, settings, tmp / "data",
        tmdb_client=ScaleMetaClient(args.episodes),
        download_images=False)
    library_id = db.ms_create_library({
        "name": "规模剧集库", "path": str(media_root), "lib_type": "tvshows"})

    started = time.perf_counter()
    report = runtime.scan_library(library_id)
    full_scan_sec = time.perf_counter() - started
    print(f"全量扫描：{full_scan_sec:.2f}s {report}", file=sys.stderr)

    started = time.perf_counter()
    report2 = runtime.scan_library(library_id)
    incr_scan_sec = time.perf_counter() - started
    print(f"增量扫描：{incr_scan_sec:.2f}s deleted={report2['deleted']}",
          file=sys.stderr)

    user_id = db.ms_create_user({"name": "perf", "password": "perf12345"})
    # 给前 50 部剧的第一集打续播进度，Resume 有数据可查
    first_eps, _ = db.ms_query_items(
        library_id=library_id, recursive=True, types=["episode"],
        limit=50, user_id=user_id)
    for ep in first_eps:
        db.ms_upsert_playstate(
            user_id, int(ep["id"]), position_ticks=1000,
            last_played_at="2026-12-10T00:00:00+00:00")

    series_rows, _ = db.ms_query_items(
        library_id=library_id, types=["series"], limit=1)
    sample_series = int(series_rows[0]["id"])
    season_rows = db.ms_children(sample_series)
    sample_season = int(season_rows[0]["id"])

    queries = {
        "library_top_page": lambda: db.ms_query_items(
            library_id=library_id, start=100, limit=50, user_id=user_id),
        "season_episodes_page": lambda: db.ms_query_items(
            parent_id=sample_season, types=["episode"], start=0, limit=20,
            user_id=user_id),
        "series_recursive_episodes": lambda: db.ms_query_items(
            parent_id=sample_series, recursive=True, types=["episode"],
            start=0, limit=20, user_id=user_id),
        "search_term": lambda: db.ms_query_items(
            recursive=True, search="规模剧集1999", limit=20, user_id=user_id),
        "resume": lambda: db.ms_resume(user_id, limit=12),
        "next_up": lambda: db.ms_next_up(user_id, limit=12),
        "recent": lambda: db.ms_recent(limit=20, user_id=user_id),
    }
    latencies = {name: _median_ms(fn) for name, fn in queries.items()}

    # 经 Emby HTTP 层再测一轮分页（含 DTO 组装）
    from fastapi.testclient import TestClient

    from app.mediaserver.emby_api import make_emby_app

    client = TestClient(make_emby_app(runtime))
    token = db.ms_create_token(user_id)
    http_latencies = {
        "http_library_page": _median_ms(lambda: client.get(
            f"/Users/{user_id}/Items?ParentId=lib-{library_id}"
            "&StartIndex=100&Limit=50",
            headers={"X-Emby-Token": token})),
        "http_resume": _median_ms(lambda: client.get(
            f"/Users/{user_id}/Items/Resume",
            headers={"X-Emby-Token": token})),
        "http_search": _median_ms(lambda: client.get(
            f"/Users/{user_id}/Items?SearchTerm=规模剧集1999&Recursive=true",
            headers={"X-Emby-Token": token})),
    }

    summary = {
        "series": args.series,
        "episodes_per_series": args.episodes,
        "total_files": total_files,
        "total_items": db.ms_count_items(library_id=library_id),
        "build_tree_sec": round(build_sec, 2),
        "full_scan_sec": round(full_scan_sec, 2),
        "incremental_scan_sec": round(incr_scan_sec, 2),
        "full_scan_report": {
            k: report[k] for k in (
                "scanned_files", "series", "seasons", "episodes", "deleted")
        },
        "incremental_deleted": report2["deleted"],
        "db_query_median_ms": latencies,
        "http_query_median_ms": http_latencies,
        "target_ms": 200,
        "all_under_target": all(
            value < 200 for value in
            list(latencies.values()) + list(http_latencies.values())),
    }
    print(json.dumps(summary, ensure_ascii=False, indent=2))
    db.close()
    if not args.keep:
        import shutil

        shutil.rmtree(tmp, ignore_errors=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
