"""STRM 同步引擎测试：app.syncer + app.db 同步任务 CRUD。

全部离线：tmp_path 建 media/strm 目录，Database 用临时文件库；
归档联动用例沿用 test_watcher 的 FakeTMDB / EXAMPLE 模式。
"""
from __future__ import annotations

import asyncio
import json
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

from app import syncer
from app.config import SettingsStore
from app.crypto import CredentialCipher
from app.db import (
    Database,
    create_sync_run,
    create_sync_task,
    create_task,
    get_sync_run,
    get_sync_task,
    get_task,
    list_sync_runs,
)
from app.syncer import (
    AUDIO_EXT_TEMPLATE,
    METADATA_EXT_TEMPLATE,
    VIDEO_EXT_TEMPLATE,
    is_due,
    parse_exclude_words,
    parse_exts,
    scan_and_sync,
    task_covers_path,
    trigger_sync_for_path,
)
from app.tmdb import TMDBMatch
from app.watcher import process_task, scan_candidates

EXAMPLE = TMDBMatch(
    id=123456, title="示例动画", original_title="Example Animation",
    year=2023, media_type="tv", genre_ids=[16], origin_country=["CN"],
)


class FakeTMDB:
    async def search_tv(self, title, year=None):
        return [EXAMPLE] if "示例动画" in title else []

    async def search_movie(self, title, year=None):
        return []

    async def get_tv(self, tmdb_id):
        return EXAMPLE if tmdb_id == 123456 else None

    async def get_movie(self, tmdb_id):
        return None


def _make_db(tmp_path) -> Database:
    return Database(tmp_path / "test.db")


def _make_sync_task(db, media: Path, strm: Path, **overrides) -> dict:
    data = {
        "name": "同步任务",
        "media_dir": str(media),
        "strm_dir": str(strm),
        "strm_exts": "mkv;mp4",
        "metadata_exts": "nfo;jpg",
        "exclude_words": "",
        "enabled": 1,
        "dry_run": 0,
        "remove_orphans": 1,
        "copy_metadata": 1,
        "interval_minutes": 0,
    }
    data.update(overrides)
    task_id = create_sync_task(db, data)
    return get_sync_task(db, task_id)


def _put(path: Path, data: bytes = b"fake-video") -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_bytes(data)
    return path


def _wait_run_done(db, task_id: int, timeout: float = 10.0) -> dict:
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        runs = list_sync_runs(db, task_id)
        if runs:
            last = runs[0]
            if last["status"] in ("done", "failed"):
                return last
        time.sleep(0.05)
    raise AssertionError(f"同步运行未在 {timeout}s 内完成，最后状态：{last}")


# ---------------------------------------------------------------------------
# 参数解析
# ---------------------------------------------------------------------------

def test_parse_exts_and_exclude_words():
    assert parse_exts("mkv;MP4,.avi") == {".mkv", ".mp4", ".avi"}
    assert parse_exts(["MKV", ".mp4", " ts "]) == {".mkv", ".mp4", ".ts"}
    assert parse_exts("") == set()
    assert parse_exts(None) == set()
    assert parse_exclude_words("sample;Trailer\nfoo,bar") == [
        "sample", "Trailer", "foo", "bar",
    ]
    assert parse_exclude_words("") == []
    assert parse_exclude_words(None) == []
    # 模板常量可被 parse_exts 正常解析
    assert ".mkv" in parse_exts(VIDEO_EXT_TEMPLATE)
    assert ".mp3" in parse_exts(AUDIO_EXT_TEMPLATE)
    assert ".nfo" in parse_exts(METADATA_EXT_TEMPLATE)


# ---------------------------------------------------------------------------
# STRM 生成 / 跳过 / 更新
# ---------------------------------------------------------------------------

def test_strm_created_then_skipped(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    _put(media / "sub" / "b.mkv")
    task = _make_sync_task(db, media, strm)

    result = scan_and_sync(task, db)
    assert result["status"] == "done", result
    assert result["stats"]["strm_created"] == 2
    assert result["stats"]["scanned_files"] == 2
    media_root = media.resolve()
    assert (strm / "a.strm").read_text(encoding="utf-8") == str(media_root / "a.mkv")
    assert (strm / "sub" / "b.strm").read_text(encoding="utf-8") == str(
        media_root / "sub" / "b.mkv"
    )

    result2 = scan_and_sync(task, db)
    assert result2["status"] == "done"
    assert result2["stats"]["strm_created"] == 0
    assert result2["stats"]["strm_skipped"] == 2


def test_strm_updated_when_content_differs(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    _put(strm / "a.strm", b"/wrong/path.mkv")
    task = _make_sync_task(db, media, strm)

    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["strm_updated"] == 1
    assert result["stats"]["strm_created"] == 0
    assert (strm / "a.strm").read_text(encoding="utf-8") == str(media.resolve() / "a.mkv")


def test_extension_filtering(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    _put(media / "note.txt", b"hi")
    _put(media / "a.nfo", b"<movie/>")
    task = _make_sync_task(db, media, strm)

    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["scanned_files"] == 2  # mkv + nfo，txt 不计
    assert (strm / "a.strm").is_file()
    assert not (strm / "note.strm").exists()
    assert not (strm / "a.nfo.strm").exists()
    # nfo 在元数据列表中：走复制而非 STRM
    assert (strm / "a.nfo").read_bytes() == b"<movie/>"


# ---------------------------------------------------------------------------
# 孤儿清理
# ---------------------------------------------------------------------------

def test_orphan_cleanup_on(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    _put(strm / "gone" / "orphan.strm", b"/gone.mkv")
    _put(strm / "keep.txt", b"keep me")
    task = _make_sync_task(db, media, strm, remove_orphans=1)

    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["orphans_removed"] == 1
    assert not (strm / "gone" / "orphan.strm").exists()
    assert (strm / "keep.txt").read_bytes() == b"keep me"  # 非 .strm 保留
    assert not (strm / "gone").exists()  # 变空目录被清理
    assert (strm / "a.strm").is_file()


def test_orphan_cleanup_off_keeps_orphan(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    _put(strm / "orphan.strm", b"/gone.mkv")
    task = _make_sync_task(db, media, strm, remove_orphans=0)

    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["orphans_removed"] == 0
    assert (strm / "orphan.strm").is_file()


# ---------------------------------------------------------------------------
# 元数据复制
# ---------------------------------------------------------------------------

def test_metadata_copy_skip_and_recopy(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    _put(media / "a.nfo", b"<movie>v1</movie>")
    _put(media / "poster.jpg", b"\xff\xd8fake-jpg")
    task = _make_sync_task(db, media, strm)

    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["metadata_copied"] == 2
    assert (strm / "a.nfo").read_bytes() == b"<movie>v1</movie>"
    assert (strm / "poster.jpg").read_bytes() == b"\xff\xd8fake-jpg"

    result2 = scan_and_sync(task, db)
    assert result2["stats"]["metadata_copied"] == 0  # 大小+mtime 均同则跳过

    _put(media / "a.nfo", b"<movie>v2-longer-content</movie>")
    result3 = scan_and_sync(task, db)
    assert result3["stats"]["metadata_copied"] >= 1
    assert (strm / "a.nfo").read_bytes() == b"<movie>v2-longer-content</movie>"


# ---------------------------------------------------------------------------
# 排除词
# ---------------------------------------------------------------------------

def test_exclude_words_skip_and_protect_strm(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "movie.mkv")
    _put(media / "Movie-SAMPLE.mkv")  # 大小写不敏感命中 "sample"
    task = _make_sync_task(db, media, strm, exclude_words="sample")

    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["scanned_files"] == 1  # 被排除的不计
    assert (strm / "movie.strm").is_file()
    assert not (strm / "Movie-SAMPLE.strm").exists()

    # 预置被排除文件的 STRM（内容指向现存的被排除源文件）：
    # 孤儿判定以内容指向的源是否存在为准，源仍在 → 不删
    _put(strm / "Movie-SAMPLE.strm", str(media / "Movie-SAMPLE.mkv").encode())
    result2 = scan_and_sync(task, db)
    assert result2["status"] == "done"
    assert result2["stats"]["orphans_removed"] == 0
    assert (strm / "Movie-SAMPLE.strm").read_text() == str(media / "Movie-SAMPLE.mkv")


# ---------------------------------------------------------------------------
# dry-run
# ---------------------------------------------------------------------------

def test_dry_run_counts_without_writing(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    task = _make_sync_task(db, media, strm, dry_run=1)

    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["dry_run"] is True
    assert result["stats"]["strm_created"] >= 1
    assert not strm.exists()  # 不建目录、不落盘

    # 预置孤儿后 dry-run：只统计不删除
    _put(strm / "orphan.strm", b"/gone.mkv")
    result2 = scan_and_sync(task, db)
    assert result2["status"] == "done"
    assert result2["stats"]["orphans_removed"] >= 1
    assert (strm / "orphan.strm").is_file()


# ---------------------------------------------------------------------------
# 校验失败
# ---------------------------------------------------------------------------

def test_validation_failures(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    media.mkdir()
    _put(media / "a.mkv")

    missing = _make_sync_task(db, tmp_path / "nope", tmp_path / "strm1", name="缺失")
    result = scan_and_sync(missing, db)
    assert result["status"] == "failed"
    assert result["error"]

    same = _make_sync_task(db, media, media, name="相同")
    result = scan_and_sync(same, db)
    assert result["status"] == "failed"
    assert result["error"]

    nested = _make_sync_task(db, media, media / "strm_inside", name="嵌套")
    result = scan_and_sync(nested, db)
    assert result["status"] == "failed"
    assert result["error"]


# ---------------------------------------------------------------------------
# 并发重入与遗留 running 处理
# ---------------------------------------------------------------------------

def test_already_running_and_stale_run_recovery(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    media.mkdir()
    _put(media / "a.mkv")
    task = _make_sync_task(db, media, strm)
    task_id = task["id"]

    stale_run_id = create_sync_run(db, task_id)
    lock = syncer._task_lock(task_id)
    assert lock.acquire(blocking=False)
    try:
        result = scan_and_sync(task, db)
        assert result["already_running"] is True
        assert result["run_id"] == stale_run_id
        assert result["status"] == "running"
    finally:
        lock.release()

    # 锁已释放但 DB 仍有 running 记录：旧记录标 failed，新一轮正常完成
    result2 = scan_and_sync(task, db)
    assert result2["status"] == "done"
    assert result2["already_running"] is False
    assert result2["run_id"] != stale_run_id
    assert get_sync_run(db, stale_run_id)["status"] == "failed"
    assert (strm / "a.strm").is_file()


# ---------------------------------------------------------------------------
# 定时判定
# ---------------------------------------------------------------------------

def test_is_due():
    now = datetime.now(timezone.utc)
    base = {"enabled": 1, "interval_minutes": 60, "last_run_at": None}

    assert is_due({**base, "enabled": 0}, now=now) is False
    assert is_due({**base, "interval_minutes": 0}, now=now) is False
    assert is_due(base, now=now) is True
    assert is_due(
        {**base, "last_run_at": (now - timedelta(minutes=30)).isoformat()}, now=now
    ) is False
    assert is_due(
        {**base, "last_run_at": (now - timedelta(minutes=61)).isoformat()}, now=now
    ) is True


# ---------------------------------------------------------------------------
# 归档路径触发
# ---------------------------------------------------------------------------

def test_trigger_sync_for_path(tmp_path):
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    other = tmp_path / "other"
    media.mkdir()
    other.mkdir()
    _put(media / "a.mkv")

    covering = _make_sync_task(db, media, tmp_path / "strm_a", name="覆盖启用")
    disabled = _make_sync_task(
        db, media, tmp_path / "strm_b", name="覆盖停用", enabled=0
    )
    uncovered = _make_sync_task(db, other, tmp_path / "strm_c", name="不覆盖")

    assert task_covers_path(covering, media / "a.mkv") is True
    assert task_covers_path(uncovered, media / "a.mkv") is False

    started = trigger_sync_for_path(db, media / "a.mkv")
    assert len(started) == 1

    run = _wait_run_done(db, covering["id"], timeout=10.0)
    assert run["status"] == "done"
    assert run["id"] == started[0]
    assert (tmp_path / "strm_a" / "a.strm").is_file()
    assert list_sync_runs(db, disabled["id"]) == []
    assert list_sync_runs(db, uncovered["id"]) == []


# ---------------------------------------------------------------------------
# 归档联动：归档成功后自动触发同步，归档生成的 STRM 被正确跳过
# ---------------------------------------------------------------------------

def test_archive_triggers_sync_and_skips_existing_strm(tmp_path):
    db = _make_db(tmp_path)
    settings = SettingsStore(db, CredentialCipher(tmp_path))
    watch = tmp_path / "watch"
    target = tmp_path / "target"
    strm_out = tmp_path / "strm_out"
    watch.mkdir()
    target.mkdir()

    archive_task_id = create_task(
        db,
        name="归档任务",
        watch_dir=str(watch),
        target_root=str(target),
        strm_root=str(strm_out),
        enabled=1,
        dry_run=0,
        use_ai=0,
    )
    archive_task = get_task(db, archive_task_id)
    sync_task = _make_sync_task(db, target, strm_out, name="联动同步")

    _put(watch / "示例动画 第107集.mkv")
    scan_candidates(archive_task, db)  # 稳定性：先登记一次
    results = asyncio.run(
        process_task(archive_task, db, settings, tmdb_factory=lambda: FakeTMDB())
    )
    assert len(results) == 1
    assert results[0]["status"] == "success", results
    assert Path(results[0]["strm_path"]).is_file()

    run = _wait_run_done(db, sync_task["id"], timeout=10.0)
    assert run["status"] == "done", run
    stats = json.loads(run["stats_json"])
    assert stats["strm_skipped"] >= 1, stats


# ---------------------------------------------------------------------------
# 沿用 Symedia 现成 STRM 树（内容判定）
# ---------------------------------------------------------------------------

def test_symedia_existing_strm_tree_reused(tmp_path):
    """预置内容正确的 STRM 树 → 全部沿用：created=0、updated=0、mtime 不变。"""
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    sources = [
        media / "电视剧/国漫/示例动画 (2023) {tmdb-123456}/Season 1/示例动画.S01E107.mkv",
        media / "电视剧/国漫/示例动画 (2023) {tmdb-123456}/Season 1/示例动画.S01E108.mkv",
        media / "电影/致命弯道 (2021).mkv",
    ]
    strm_files = []
    for src in sources:
        _put(src)
        dest = strm / src.relative_to(media).with_suffix(".strm")
        _put(dest, str(src).encode())
        strm_files.append(dest)
    before = {p: (p.stat().st_mtime_ns, p.read_bytes()) for p in strm_files}

    task = _make_sync_task(db, media, strm)
    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    stats = result["stats"]
    assert stats["strm_created"] == 0
    assert stats["strm_updated"] == 0
    assert stats["strm_skipped"] == len(sources)
    assert stats["strm_reused"] == len(sources)
    for p in strm_files:
        assert p.stat().st_mtime_ns == before[p][0]  # 沿用不重写，mtime 不变
        assert p.read_bytes() == before[p][1]


def test_symedia_strm_old_path_updated(tmp_path):
    """镜像 STRM 内容指向旧路径（已不存在）→ 更新为当前源路径，不算孤儿删除。"""
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    src = _put(media / "电影/致命弯道 (2021).mkv")
    dest = _put(strm / "电影/致命弯道 (2021).strm", b"/media/old-path/movie.mkv")

    task = _make_sync_task(db, media, strm)
    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["strm_updated"] == 1
    assert result["stats"]["orphans_removed"] == 0
    assert dest.read_text() == str(src)


def test_orphan_judged_by_content_target(tmp_path):
    """孤儿判定以内容指向的源是否存在为准，不凭文件名对应关系。"""
    db = _make_db(tmp_path)
    media = tmp_path / "media"
    strm = tmp_path / "strm"
    src = _put(media / "a.mkv")
    # 文件名不镜像、但内容指向现存源 → 保留
    odd = _put(strm / "随便名字.strm", str(src).encode())
    # 内容指向 media 之外的现存文件 → 保留
    outside = _put(tmp_path / "outside.mkv")
    odd2 = _put(strm / "外部.strm", str(outside).encode())
    # 源已消失 → 孤儿
    gone = _put(strm / "已消失.strm", str(media / "gone.mkv").encode())
    # 空内容 → 孤儿
    empty = _put(strm / "空内容.strm", b"")
    # URL 内容无法核实 → 保守保留
    url = _put(strm / "链接.strm", b"https://example.invalid/movie.mkv")
    # 非 .strm 文件永不删
    keep = _put(strm / "keep.txt", b"keep")

    task = _make_sync_task(db, media, strm, remove_orphans=1)
    result = scan_and_sync(task, db)
    assert result["status"] == "done"
    assert result["stats"]["orphans_removed"] == 2
    assert odd.exists() and odd2.exists() and url.exists() and keep.exists()
    assert not gone.exists() and not empty.exists()

    # remove_orphans 关时孤儿保留
    gone2 = _put(strm / "已消失2.strm", str(media / "gone2.mkv").encode())
    task2 = _make_sync_task(db, media, strm, remove_orphans=0)
    result2 = scan_and_sync(task2, db)
    assert result2["stats"]["orphans_removed"] == 0
    assert gone2.exists()


def test_scan_files_parallel_matches_sequential(tmp_path):
    """并行扫描与串行扫描结果一致（含嵌套目录与点文件跳过）。"""
    root = tmp_path / "tree"
    for rel in ("a/b/c.mkv", "a/d.mp4", "e.mkv", "a/.hidden.mkv", ".dotdir/f.mkv"):
        _put(root / rel)
    parallel = sorted(p.relative_to(root).as_posix() for p in syncer._scan_files_parallel(root, workers=4))
    sequential = sorted(p.relative_to(root).as_posix() for p in syncer._iter_files(root))
    assert parallel == sequential == ["a/b/c.mkv", "a/d.mp4", "e.mkv"]
