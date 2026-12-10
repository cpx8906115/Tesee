import asyncio
from pathlib import Path

from app.config import SettingsStore
from app.db import Database, create_task, get_task, list_history
from app.tmdb import TMDBMatch
from app.watcher import process_task, run_once, scan_candidates

CANG = TMDBMatch(
    id=229192, title="沧元图", original_title="Cang Yuan Tu",
    year=2023, media_type="tv", genre_ids=[16], origin_country=["CN"],
)


def _run(coro):
    return asyncio.run(coro)


class FakeTMDB:
    async def search_tv(self, title, year=None):
        return [CANG] if "沧元图" in title else []

    async def search_movie(self, title, year=None):
        return []

    async def get_tv(self, tmdb_id):
        return CANG if tmdb_id == 229192 else None

    async def get_movie(self, tmdb_id):
        return None


def _setup(tmp_path, dry_run=0, enabled=1):
    db = Database(tmp_path / "test.db")
    settings = SettingsStore(db)
    watch = tmp_path / "watch"
    watch.mkdir()
    task_id = create_task(
        db,
        name="test",
        watch_dir=str(watch),
        target_root=str(tmp_path / "media"),
        strm_root=str(tmp_path / "strm"),
        enabled=enabled,
        use_ai=0,
        dry_run=dry_run,
    )
    return db, settings, get_task(db, task_id), watch


def _put(watch: Path, name="沧元图 第107集.mkv"):
    src = watch / name
    src.write_bytes(b"fake-video")
    return src


def test_archive_notify_text_format(tmp_path):
    """归档通知富文本版式：分组集数范围/评分/质量/大小/存储/简介/4K 提示。"""
    from app.parser import parse_filename
    from app.recognize import Recognition
    from app.watcher import _archive_notify_text

    match = TMDBMatch(
        id=272476, title="金关", year=2026, media_type="tv",
        rating=None, overview="滨海华炎机场海关旅检一科的故事。")
    group = []
    for ep in (1, 2, 3):
        rec = Recognition(
            parsed=parse_filename(f"金关 S01E{ep:02d}.mkv"),
            match=match, season=1, episode=ep)
        group.append({
            "recognition": rec,
            "file_name": f"金关.S01E{ep:02d}.2160p.HDR.mkv",
            "size": 5 * 1024 ** 3,
            "elapsed": 12.0,
            "strm_path": "/media/115open/电视剧/国产剧/金关 (2026) {tmdb-272476}/Season 1/x.strm",
            "target_path": "",
        })
    db = Database(tmp_path / "n.db")
    text = _archive_notify_text(db, group, "115网盘")
    assert text.startswith("🎬 金关 (2026) S01 E01-E03 已归档")
    assert "⭐️ 评分：暂无" in text
    assert "🏷 归类：国产剧" in text
    assert "✨ 质量：HDR 2160p" in text
    assert "💾 大小：15.00G" in text
    assert "💽 存储：115网盘  ·  📂 文件数：3" in text
    assert "🍿 TMDB ID：272476" in text
    assert "⚡️ 用时：36秒" in text
    assert "📝 简介：滨海华炎机场海关旅检一科的故事。" in text
    assert "检测到4K内容" in text


def test_scan_stability_two_passes(tmp_path):
    db, settings, task, watch = _setup(tmp_path)
    src = _put(watch)
    # 第一次扫描：只登记，不返回
    assert scan_candidates(task, db) == []
    # 第二次扫描：稳定，返回
    candidates = scan_candidates(task, db)
    assert candidates == [src]
    # 文件变化后重置稳定计数
    src.write_bytes(b"fake-video-longer")
    assert scan_candidates(task, db) == []
    assert scan_candidates(task, db) == [src]


def test_scan_ignores_non_video(tmp_path):
    db, settings, task, watch = _setup(tmp_path)
    (watch / "note.txt").write_text("hi", encoding="utf-8")
    _put(watch)
    scan_candidates(task, db)
    candidates = scan_candidates(task, db)
    assert len(candidates) == 1
    assert candidates[0].suffix == ".mkv"


def test_process_task_real_archive(tmp_path):
    db, settings, task, watch = _setup(tmp_path, dry_run=0)
    src = _put(watch)
    scan_candidates(task, db)  # 第一次登记稳定计数
    results = _run(process_task(task, db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert len(results) == 1
    assert results[0]["status"] == "success"
    assert not src.exists()
    target = Path(results[0]["target_path"])
    assert target.exists()
    assert Path(results[0]["strm_path"]).read_text(encoding="utf-8") == str(target)
    # history 落库
    history = list_history(db, limit=10)
    assert len(history) == 1
    assert history[0]["status"] == "success"
    assert history[0]["tmdb_id"] == 229192
    assert history[0]["title"] == "沧元图"
    assert history[0]["episode"] == 107
    # 已 processed：再次处理无候选
    assert scan_candidates(task, db) == []


def test_process_task_dry_run(tmp_path):
    db, settings, task, watch = _setup(tmp_path, dry_run=1)
    src = _put(watch)
    scan_candidates(task, db)
    results = _run(process_task(task, db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert len(results) == 1
    assert results[0]["status"] == "dry_run"
    assert src.exists()  # 文件不动
    assert not Path(results[0]["target_path"]).exists()
    history = list_history(db, limit=10)
    assert history[0]["status"] == "dry_run"


def test_process_task_unmatched(tmp_path):
    db, settings, task, watch = _setup(tmp_path, dry_run=0)
    src = _put(watch, name="完全无关的东西.mkv")
    scan_candidates(task, db)
    results = _run(process_task(task, db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert len(results) == 1
    assert results[0]["status"] == "unmatched"
    assert src.exists()
    history = list_history(db, limit=10)
    assert history[0]["status"] == "unmatched"
    assert history[0]["tmdb_id"] is None


def test_process_task_respects_max_files(tmp_path):
    db, settings, task, watch = _setup(tmp_path, dry_run=1)
    settings.set("max_files_per_run", "1")
    _put(watch, name="沧元图 第107集.mkv")
    _put(watch, name="沧元图 第108集.mkv")
    scan_candidates(task, db)
    results = _run(process_task(task, db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert len(results) == 1


def test_run_once_summary(tmp_path):
    db, settings, task, watch = _setup(tmp_path, dry_run=0)
    _put(watch)
    scan_candidates(task, db)
    summary = _run(run_once(db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert summary["tasks"] == 1
    assert summary["processed"] == 1
    assert summary["success"] == 1


def test_run_once_skips_disabled(tmp_path):
    db, settings, task, watch = _setup(tmp_path, dry_run=0, enabled=0)
    _put(watch)
    scan_candidates(task, db)
    summary = _run(run_once(db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert summary["tasks"] == 0
    assert summary["processed"] == 0


def test_dry_run_marks_processed_no_repeat(tmp_path):
    """dry-run 处理后应标记 processed，第二轮扫描不再重复处理。"""
    from app.watcher import process_task, scan_candidates
    db, settings, task, watch = _setup(tmp_path, dry_run=1)
    _put(watch)
    scan_candidates(task, db)
    r1 = _run(process_task(task, db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert len(r1) == 1 and r1[0]["status"] == "dry_run"
    scan_candidates(task, db)
    r2 = _run(process_task(task, db, settings, tmdb_factory=lambda: FakeTMDB()))
    assert r2 == []

def test_caption_fit_trims_synopsis_first():
    from app.watcher import _caption_fit

    text = "🎬 测试 (2026) 已归档\n" + "x" * 100 + "\n📝 简介：" + "简介内容" * 400
    out = _caption_fit(text)
    assert len(out) <= 1024
    assert out.startswith("🎬 测试 (2026) 已归档")
    assert "📝 简介：" in out
    assert _caption_fit("短文本") == "短文本"


def test_archive_poster_url():
    from types import SimpleNamespace

    from app.watcher import _archive_poster_url

    group = [{"recognition": SimpleNamespace(
        match=SimpleNamespace(poster_path="/abc.jpg"))}]
    assert _archive_poster_url(group) == "https://image.tmdb.org/t/p/w500/abc.jpg"
    group2 = [{"recognition": SimpleNamespace(match=None)}]
    assert _archive_poster_url(group2) == ""
