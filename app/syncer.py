"""STRM 同步引擎：递归扫描媒体目录 → 镜像生成/更新 .strm → 复制元数据 → 清理孤儿。

语义（对齐 既有归档工具 同步任务，直接沿用 既有归档工具 已生成的 STRM 树）：
- 对 strm_exts 文件在 strm_dir 生成镜像相对路径的 .strm，内容为源文件绝对路径；
  兼容判定以内容为准：已有 STRM 内容指向同一源文件（字符串一致，或不同写法但
  解析到同一真实路径）即视为已同步，跳过且绝不重写（保持 mtime 不变），
  计入 strm_skipped 与 strm_reused（沿用现有 STRM）；内容指向别处才更新。
- copy_metadata 时把 metadata_exts 文件复制到镜像位置（缺失或大小/mtime 不同才复制，
  copy2 保留 mtime，下轮可跳过）。
- exclude_words 命中的文件跳过（不生成 STRM、不复制元数据）。
- remove_orphans 时清理孤儿 STRM：判定以「STRM 内容指向的源文件是否存在」为准，
  不凭文件名对应关系推断——内容指向仍存在的文件（哪怕文件名与源不镜像、
  或源在 media_dir 之外）一律保留，避免误删 既有归档工具 管理的 STRM；
  内容指向已消失的源才删除（只删 .strm，绝不删其他文件），并清理因此变空的目录。
  内容不可读或为 URL 等无法核实本地存在性的 STRM 保守保留并记错误。
- dry_run 只统计不落盘（不写 STRM、不复制、不删除、不建目录）。

安全与性能：
- media_dir 必须存在且为目录；strm_dir 不存在时实跑自动创建，存在但非目录则失败。
- media_dir 与 strm_dir 不得相同或互为子目录（防自扫描/自删除），否则整轮失败并说明。
- 所有写入/删除路径都校验位于 strm_dir 内（防越界）；单个文件失败只记 errors，不中断整轮。
- 扫描用 os.scandir 迭代递归，避免逐文件多余 stat；进度增量写 sync_runs。
- 同一任务防并发重入：运行中再次触发返回已有 run（already_running=True）。
- 调度：scheduler_loop 后台线程按 interval_minutes 触发 enabled 任务；
  归档成功后由 watcher 调用 trigger_sync_for_path 触发覆盖该文件的同步任务。
"""

from __future__ import annotations

import json
import os
import re
import shutil
import threading
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

from .db import (
    Database,
    create_sync_run,
    get_running_sync_run,
    get_sync_run,
    list_sync_tasks,
    now_iso,
    update_sync_run,
    update_sync_task,
)

VIDEO_EXT_TEMPLATE = "mkv;mp4;avi;ts;m2ts;mov;wmv;flv;webm;m4v;mpg;mpeg;rmvb"
AUDIO_EXT_TEMPLATE = "mp3;flac;wav;aac;mka;ogg;wma;dsf;dff;m4b"
METADATA_EXT_TEMPLATE = "nfo;jpg;jpeg;png;webp;ass;srt;ssa;sup;vtt"

_MAX_ERROR_ITEMS = 200
_PROGRESS_EVERY_FILES = 500
_PROGRESS_EVERY_SEC = 2.0

_EXT_SPLIT_RE = re.compile(r"[;,\s]+")
_WORD_SPLIT_RE = re.compile(r"[;,\n]+")


# ---------------------------------------------------------------------------
# 参数解析小工具
# ---------------------------------------------------------------------------
def parse_exts(raw: object) -> set[str]:
    """解析扩展名配置：字符串（分号/逗号/空白分隔，可带点）或 list → {".mkv", ...}。"""
    items: list[str] = []
    if raw is None:
        return set()
    if isinstance(raw, (list, tuple, set)):
        items = [str(x) for x in raw]
    else:
        items = _EXT_SPLIT_RE.split(str(raw))
    out: set[str] = set()
    for item in items:
        ext = item.strip().lower().lstrip(".")
        if ext:
            out.add("." + ext)
    return out


def parse_exclude_words(raw: object) -> list[str]:
    """解析排除词：字符串（分号/逗号/换行分隔）或 list → 非空词列表（原样保留大小写）。"""
    if raw is None:
        return []
    if isinstance(raw, (list, tuple, set)):
        items = [str(x) for x in raw]
    else:
        items = _WORD_SPLIT_RE.split(str(raw))
    return [w.strip() for w in items if w and w.strip()]


def _truthy(value: object, default: bool = False) -> bool:
    if value is None:
        return default
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        return value.strip().lower() in {"1", "true", "yes", "on", "y"}
    return bool(value)


def _empty_stats(dry_run: bool) -> dict:
    return {
        "dry_run": bool(dry_run),
        "scanned_files": 0,
        "strm_created": 0,
        "strm_updated": 0,
        "strm_skipped": 0,
        "strm_reused": 0,
        "orphans_removed": 0,
        "metadata_copied": 0,
        "errors": 0,
        "error_items": [],
    }


def _add_error(stats: dict, path: str, exc: BaseException | str) -> None:
    stats["errors"] += 1
    if len(stats["error_items"]) < _MAX_ERROR_ITEMS:
        stats["error_items"].append({"path": str(path), "error": str(exc)[:300]})


# ---------------------------------------------------------------------------
# 并发重入防护
# ---------------------------------------------------------------------------
_locks_guard = threading.Lock()
_task_locks: dict[int, threading.Lock] = {}


def _task_lock(task_id: int) -> threading.Lock:
    with _locks_guard:
        lock = _task_locks.get(task_id)
        if lock is None:
            lock = threading.Lock()
            _task_locks[task_id] = lock
        return lock


def _run_result(run_row: dict | None, already_running: bool = False) -> dict:
    """把 sync_runs 行整理成对外结果 dict。"""
    if run_row is None:
        return {
            "run_id": None,
            "task_id": None,
            "status": "failed",
            "dry_run": False,
            "stats": _empty_stats(False),
            "error": "运行记录不存在",
            "already_running": already_running,
        }
    stats: dict = {}
    raw_stats = run_row.get("stats_json")
    if isinstance(raw_stats, str) and raw_stats:
        try:
            parsed = json.loads(raw_stats)
            if isinstance(parsed, dict):
                stats = parsed
        except (json.JSONDecodeError, ValueError):
            stats = {}
    merged = _empty_stats(bool(stats.get("dry_run")))
    merged.update(stats)
    return {
        "run_id": run_row.get("id"),
        "task_id": run_row.get("task_id"),
        "status": run_row.get("status") or "running",
        "dry_run": bool(merged.get("dry_run")),
        "stats": merged,
        "error": run_row.get("error") or "",
        "already_running": already_running,
    }


def _begin_run(task: dict, db: Database, dry_run: bool) -> tuple[int | None, dict | None]:
    """尝试开启一轮运行：成功返回 (run_id, None)，已在运行返回 (None, 已有 run 结果)。

    锁被占用 → 已有运行在进行。锁空闲但 DB 里有 running 记录（进程重启遗留）
    → 把遗留记录标记 failed 后开启新一轮。
    """
    task_id = int(task.get("id") or 0)
    lock = _task_lock(task_id)
    if not lock.acquire(blocking=False):
        existing = get_running_sync_run(db, task_id)
        return None, _run_result(existing, already_running=True)
    try:
        stale = get_running_sync_run(db, task_id)
        if stale is not None:
            update_sync_run(
                db,
                int(stale["id"]),
                status="failed",
                finished_at=now_iso(),
                error="运行中断（进程重启或异常退出），已标记失败",
            )
        run_id = create_sync_run(db, task_id, dry_run=1 if dry_run else 0)
        return run_id, None
    except BaseException:
        lock.release()
        raise


# ---------------------------------------------------------------------------
# 目录扫描
# ---------------------------------------------------------------------------
def _iter_files(root: Path):
    """迭代递归产出 root 下文件 Path（os.scandir，不跟随目录符号链接，跳过点文件/点目录）。

    单个目录读取失败时跳过该目录（错误由调用方无法感知时静默跳过属可接受：
    FUSE 挂载偶发抖动不应整轮失败；文件级错误在处理阶段单独计数）。
    """
    stack: list[Path] = [root]
    while stack:
        current = stack.pop()
        try:
            entries = list(os.scandir(current))
        except OSError:
            continue
        for entry in entries:
            name = entry.name
            if name.startswith("."):
                continue
            try:
                if entry.is_dir(follow_symlinks=False):
                    stack.append(Path(entry.path))
                elif entry.is_file():
                    yield Path(entry.path)
            except OSError:
                continue


def _scan_files_parallel(root: Path, workers: int = 6,
                         file_exts: set[str] | None = None) -> list[Path]:
    """并行递归扫描 root 下全部文件（FUSE 延迟主导场景下显著快于串行）。

    目录清单用线程池并发处理；结果顺序不确定，调用方需自行排序。
    跳过点文件/点目录，不跟随目录符号链接；单目录失败跳过。
    file_exts 给定时按后缀判定文件（命中后缀者直接视为文件，不再逐个 stat，
    FUSE 上可省大量 getattr 往返；媒体目录名以视频/音频后缀结尾的情形可忽略），
    未命中后缀者只做 is_dir 判定以决定是否递归。
    """
    from concurrent.futures import ThreadPoolExecutor

    files: list[Path] = []
    lock = threading.Lock()

    def _list_dir(current: Path) -> list[Path]:
        subdirs: list[Path] = []
        try:
            entries = list(os.scandir(current))
        except OSError:
            return subdirs
        local_files: list[Path] = []
        for entry in entries:
            if entry.name.startswith("."):
                continue
            try:
                if file_exts is not None:
                    suffix = os.path.splitext(entry.name)[1].lower()
                    if suffix in file_exts:
                        local_files.append(Path(entry.path))
                        continue
                    if entry.is_dir(follow_symlinks=False):
                        subdirs.append(Path(entry.path))
                elif entry.is_dir(follow_symlinks=False):
                    subdirs.append(Path(entry.path))
                elif entry.is_file():
                    local_files.append(Path(entry.path))
            except OSError:
                continue
        if local_files:
            with lock:
                files.extend(local_files)
        return subdirs

    with ThreadPoolExecutor(max_workers=max(1, workers)) as pool:
        pending = [pool.submit(_list_dir, root)]
        while pending:
            done = pending.pop()
            for subdir in done.result():
                pending.append(pool.submit(_list_dir, subdir))
    return files


def _scan_candidates_parallel(root: Path, strm_exts: set[str], metadata_exts: set[str],
                              exclude_words: list[str], workers: int = 6,
                              on_progress=None) -> tuple[list[Path], list[Path], int]:
    """并行扫描并分类候选文件，返回 (strm 源, 元数据源, scanned 计数)。

    扫描中周期性回调 on_progress(scanned) 供调用方落库进度（FUSE 全量扫描耗时长，
    避免长时间无进度）。结果已按路径排序。
    """
    from concurrent.futures import ThreadPoolExecutor

    union_exts = strm_exts | metadata_exts
    strm_sources: list[Path] = []
    metadata_sources: list[Path] = []
    lock = threading.Lock()
    scanned = 0
    last_report = time.monotonic()
    last_reported = 0

    def _report(force: bool = False) -> None:
        nonlocal last_report, last_reported
        if on_progress is None:
            return
        now = time.monotonic()
        if force or scanned - last_reported >= 500 or now - last_report >= 2.0:
            last_report = now
            last_reported = scanned
            on_progress(scanned)

    def _list_dir(current: Path) -> list[Path]:
        nonlocal scanned
        subdirs: list[Path] = []
        try:
            entries = list(os.scandir(current))
        except OSError:
            return subdirs
        local_strm: list[Path] = []
        local_meta: list[Path] = []
        local_scanned = 0
        for entry in entries:
            if entry.name.startswith("."):
                continue
            suffix = os.path.splitext(entry.name)[1].lower()
            if suffix in union_exts:
                path = Path(entry.path)
                rel_posix = path.relative_to(root).as_posix()
                if _is_excluded(rel_posix, exclude_words):
                    continue
                local_scanned += 1
                if suffix in strm_exts:
                    local_strm.append(path)
                if suffix in metadata_exts:
                    local_meta.append(path)
                continue
            try:
                if entry.is_dir(follow_symlinks=False):
                    subdirs.append(Path(entry.path))
            except OSError:
                continue
        if local_strm or local_meta or local_scanned:
            with lock:
                strm_sources.extend(local_strm)
                metadata_sources.extend(local_meta)
                scanned += local_scanned
                _report()
        return subdirs

    with ThreadPoolExecutor(max_workers=max(1, workers)) as pool:
        pending = [pool.submit(_list_dir, root)]
        while pending:
            done = pending.pop()
            for subdir in done.result():
                pending.append(pool.submit(_list_dir, subdir))
    _report(force=True)
    strm_sources.sort()
    metadata_sources.sort()
    return strm_sources, metadata_sources, scanned


def _is_excluded(rel_posix: str, words: list[str]) -> bool:
    if not words:
        return False
    lowered = rel_posix.lower()
    return any(w.lower() in lowered for w in words)


_URL_RE = re.compile(r"^[a-zA-Z][a-zA-Z0-9+.\-]*://")


def _strm_content_target(content: str) -> str:
    """取 STRM 内容首行作为指向路径（去空白与首尾引号）。"""
    text = (content or "").strip()
    if not text:
        return ""
    first = text.splitlines()[0].strip()
    if len(first) >= 2 and first[0] == first[-1] and first[0] in ("'", '"'):
        first = first[1:-1].strip()
    return first


def _target_candidates(target: str, strm_path: Path, media_root: Path, strm_root: Path) -> list[Path]:
    """内容指向路径的候选解析：绝对路径直接用；相对路径依次按 STRM 所在目录、
    media_root、strm_root 解析。"""
    p = Path(target)
    if p.is_absolute():
        return [p]
    return [strm_path.parent / p, media_root / p, strm_root / p]


def _content_matches_source(content: str, source: Path, dest: Path,
                            media_root: Path, strm_root: Path) -> bool:
    """已有 STRM 内容是否指向同一源文件（沿用判定）。

    字符串一致直接命中；写法不同（如经符号链接的路径）则比较 realpath，
    解析到同一真实文件即视为一致，跳过不重写。
    """
    target = _strm_content_target(content)
    if not target:
        return False
    if target == str(source):
        return True
    if _URL_RE.match(target):
        return False
    try:
        source_real = os.path.realpath(str(source))
        return any(
            os.path.realpath(str(cand)) == source_real
            for cand in _target_candidates(target, dest, media_root, strm_root)
        )
    except OSError:
        return False


def _strm_target_state(content: str, strm_path: Path,
                       media_root: Path, strm_root: Path) -> bool | None:
    """孤儿判定：STRM 内容指向的源文件是否存在。

    返回 True=源仍存在（保留）；False=源已消失（孤儿）；None=无法核实
    （如内容为 URL），保守保留。空内容视为指向不存在的源。
    """
    target = _strm_content_target(content)
    if not target:
        return False
    if _URL_RE.match(target):
        return None
    for cand in _target_candidates(target, strm_path, media_root, strm_root):
        try:
            if cand.exists():
                return True
        except OSError:
            continue
    return False


def _validate_dirs(task: dict, dry_run: bool) -> tuple[Path, Path, str]:
    """校验并解析 media_dir / strm_dir，返回 (media_root, strm_root, error)。"""
    media_raw = str(task.get("media_dir") or "").strip()
    strm_raw = str(task.get("strm_dir") or "").strip()
    if not media_raw:
        return Path(), Path(), "任务未配置 media_dir"
    if not strm_raw:
        return Path(), Path(), "任务未配置 strm_dir"
    media_root = Path(media_raw)
    if not media_root.is_dir():
        return Path(), Path(), f"media_dir 不存在或不是目录：{media_raw}"
    media_root = media_root.resolve()
    strm_root = Path(strm_raw)
    if strm_root.exists() and not strm_root.is_dir():
        return Path(), Path(), f"strm_dir 存在但不是目录：{strm_raw}"
    strm_root = strm_root.resolve()
    if media_root == strm_root:
        return Path(), Path(), "media_dir 与 strm_dir 不能相同"
    if strm_root.is_relative_to(media_root) or media_root.is_relative_to(strm_root):
        return Path(), Path(), "media_dir 与 strm_dir 不能互为子目录"
    if not dry_run:
        try:
            strm_root.mkdir(parents=True, exist_ok=True)
        except OSError as exc:
            return Path(), Path(), f"strm_dir 创建失败：{exc}"
    return media_root, strm_root, ""


# ---------------------------------------------------------------------------
# 同步执行
# ---------------------------------------------------------------------------
def _execute_run(task: dict, db: Database, run_id: int, dry_run: bool) -> dict:
    """执行一轮同步（调用方已持有任务锁并创建 run 记录），返回结果 dict。"""
    task_id = int(task.get("id") or 0)
    stats = _empty_stats(dry_run)
    started = time.monotonic()
    last_progress = started
    processed_since_progress = 0

    def flush_progress(final_status: str | None = None, error: str = "") -> None:
        fields: dict = {"stats_json": stats}
        if final_status is not None:
            fields["status"] = final_status
            fields["finished_at"] = now_iso()
            fields["error"] = error
        try:
            update_sync_run(db, run_id, fields)
        except Exception:
            pass  # 进度落库失败不中断同步本身

    def maybe_progress() -> None:
        nonlocal last_progress, processed_since_progress
        processed_since_progress += 1
        now = time.monotonic()
        if (
            processed_since_progress >= _PROGRESS_EVERY_FILES
            or now - last_progress >= _PROGRESS_EVERY_SEC
        ):
            flush_progress()
            last_progress = now
            processed_since_progress = 0

    media_root, strm_root, error = _validate_dirs(task, dry_run)
    if error:
        flush_progress(final_status="failed", error=error)
        _finish_task_state(task, db, stats, failed=True)
        return _run_result(get_sync_run(db, run_id))

    strm_exts = parse_exts(task.get("strm_exts"))
    metadata_exts = parse_exts(task.get("metadata_exts")) if _truthy(
        task.get("copy_metadata"), default=True
    ) else set()
    exclude_words = parse_exclude_words(task.get("exclude_words"))
    remove_orphans = _truthy(task.get("remove_orphans"), default=True)

    if not strm_exts and not metadata_exts:
        flush_progress(final_status="failed", error="任务未配置任何扩展名（strm_exts 与 metadata_exts 均为空）")
        _finish_task_state(task, db, stats, failed=True)
        return _run_result(get_sync_run(db, run_id))

    # ---- 扫描源目录，收集候选文件（并行扫描，进度增量落库） ----
    def _scan_progress(scanned: int) -> None:
        stats["scanned_files"] = scanned
        flush_progress()

    strm_sources, metadata_sources, scanned_total = _scan_candidates_parallel(
        media_root, strm_exts, metadata_exts, exclude_words,
        on_progress=_scan_progress,
    )
    stats["scanned_files"] = scanned_total
    flush_progress()

    # ---- STRM 生成/更新（沿用判定以内容为准，内容一致绝不重写） ----
    handled_strm_rels: set[str] = set()  # 本轮已确认/写入的 STRM，孤儿阶段不再复判
    for source in strm_sources:
        rel = source.relative_to(media_root)
        strm_rel = rel.with_suffix(".strm")
        dest = strm_root / strm_rel
        content = str(source)
        try:
            if not dest.resolve().is_relative_to(strm_root):
                _add_error(stats, str(dest), "STRM 路径越界（不在 strm_dir 内）")
                maybe_progress()
                continue
            if dest.is_file():
                try:
                    existing = dest.read_text(encoding="utf-8", errors="strict")
                except (OSError, UnicodeDecodeError):
                    existing = None
                if existing is not None and _content_matches_source(
                    existing, source, dest, media_root, strm_root
                ):
                    # 沿用现有 STRM（如 既有归档工具 生成的存量）：跳过且不重写，mtime 不变
                    stats["strm_skipped"] += 1
                    stats["strm_reused"] += 1
                    handled_strm_rels.add(strm_rel.as_posix())
                    maybe_progress()
                    continue
                if not dry_run:
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    dest.write_text(content, encoding="utf-8")
                stats["strm_updated"] += 1
                handled_strm_rels.add(strm_rel.as_posix())
            else:
                if not dry_run:
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    dest.write_text(content, encoding="utf-8")
                stats["strm_created"] += 1
                handled_strm_rels.add(strm_rel.as_posix())
        except OSError as exc:
            _add_error(stats, str(source), exc)
        maybe_progress()

    # ---- 元数据复制 ----
    for source in metadata_sources:
        rel = source.relative_to(media_root)
        dest = strm_root / rel
        try:
            if not dest.resolve().is_relative_to(strm_root):
                _add_error(stats, str(dest), "元数据路径越界（不在 strm_dir 内）")
                maybe_progress()
                continue
            need_copy = True
            if dest.is_file():
                src_stat = source.stat()
                dst_stat = dest.stat()
                if (
                    int(src_stat.st_size) == int(dst_stat.st_size)
                    and float(src_stat.st_mtime) == float(dst_stat.st_mtime)
                ):
                    need_copy = False
            if need_copy:
                if not dry_run:
                    dest.parent.mkdir(parents=True, exist_ok=True)
                    shutil.copy2(source, dest)
                stats["metadata_copied"] += 1
        except OSError as exc:
            _add_error(stats, str(source), exc)
        maybe_progress()

    # ---- 孤儿清理（以 STRM 内容指向的源是否存在为准，只删 .strm） ----
    if remove_orphans and strm_root.is_dir():
        orphan_parents: list[Path] = []
        for path in _iter_files(strm_root):
            if path.suffix.lower() != ".strm":
                continue
            rel_posix = path.relative_to(strm_root).as_posix()
            if rel_posix in handled_strm_rels:
                continue  # 本轮已确认内容指向现存源文件（沿用/更新/新建）
            try:
                if not path.resolve().is_relative_to(strm_root):
                    _add_error(stats, str(path), "孤儿路径越界（不在 strm_dir 内），已跳过")
                    maybe_progress()
                    continue
                try:
                    content = path.read_text(encoding="utf-8", errors="strict")
                except (OSError, UnicodeDecodeError) as exc:
                    _add_error(stats, str(path), f"STRM 内容不可读，已保留：{exc}")
                    maybe_progress()
                    continue
                state = _strm_target_state(content, path, media_root, strm_root)
                if state is not False:
                    # 源仍存在（哪怕文件名不镜像/源在 media_dir 外）或无法核实 → 保留
                    maybe_progress()
                    continue
                if not dry_run:
                    path.unlink()
                    orphan_parents.append(path.parent)
                stats["orphans_removed"] += 1
            except OSError as exc:
                _add_error(stats, str(path), exc)
            maybe_progress()
        if not dry_run:
            _cleanup_empty_dirs(orphan_parents, strm_root)

    stats["duration_sec"] = round(time.monotonic() - started, 2)
    flush_progress(final_status="done")
    _finish_task_state(task, db, stats, failed=False)
    return _run_result(get_sync_run(db, run_id))


def _cleanup_empty_dirs(parents: list[Path], root: Path) -> None:
    """自孤儿所在目录向上删空目录；不删 root 本身、不越出 root。"""
    seen: set[Path] = set()
    for parent in parents:
        current = parent
        while current != root and current.is_relative_to(root):
            if current in seen:
                break
            seen.add(current)
            try:
                current.rmdir()  # 只删空目录，非空抛 OSError
            except OSError:
                break
            current = current.parent


def _finish_task_state(task: dict, db: Database, stats: dict, failed: bool) -> None:
    """把本轮结果写回任务的 last_run_at / last_stats_json（失败不抛）。"""
    try:
        update_sync_task(
            db,
            int(task.get("id") or 0),
            last_run_at=now_iso(),
            last_stats_json=stats,
        )
    except Exception:
        pass


def scan_and_sync(task: dict, db: Database, dry_run_override: bool | None = None) -> dict:
    """同步执行一轮 STRM 同步（阻塞直到完成），返回结果 dict。

    结果：{run_id, task_id, status(done/failed/running), dry_run, stats, error,
    already_running}。同任务已有运行在进行时不重入，返回已有 run。
    dry_run_override 为 None 时用任务自身的 dry_run 设置。
    """
    dry_run = (
        _truthy(task.get("dry_run"), default=True)
        if dry_run_override is None
        else bool(dry_run_override)
    )
    run_id, existing = _begin_run(task, db, dry_run)
    if run_id is None:
        return existing or _run_result(None, already_running=True)
    lock = _task_lock(int(task.get("id") or 0))
    try:
        return _execute_run(task, db, run_id, dry_run)
    except Exception as exc:  # noqa: BLE001 - 整轮兜底失败落库
        try:
            update_sync_run(
                db, run_id, status="failed", finished_at=now_iso(), error=str(exc)[:500]
            )
        except Exception:
            pass
        return _run_result(get_sync_run(db, run_id))
    finally:
        lock.release()


def start_sync(task: dict, db: Database, dry_run_override: bool | None = None) -> dict:
    """后台线程启动一轮同步并立即返回结果 dict（status=running）。

    同任务已有运行在进行时不重入，返回已有 run（already_running=True）。
    """
    dry_run = (
        _truthy(task.get("dry_run"), default=True)
        if dry_run_override is None
        else bool(dry_run_override)
    )
    run_id, existing = _begin_run(task, db, dry_run)
    if run_id is None:
        return existing or _run_result(None, already_running=True)
    lock = _task_lock(int(task.get("id") or 0))

    def _worker() -> None:
        try:
            _execute_run(task, db, run_id, dry_run)
        except Exception as exc:  # noqa: BLE001
            try:
                update_sync_run(
                    db, run_id, status="failed", finished_at=now_iso(),
                    error=str(exc)[:500],
                )
            except Exception:
                pass
        finally:
            lock.release()

    thread = threading.Thread(
        target=_worker, name=f"sync-task-{task.get('id')}", daemon=True
    )
    thread.start()
    return _run_result(get_sync_run(db, run_id))


# ---------------------------------------------------------------------------
# 调度与归档联动
# ---------------------------------------------------------------------------
def _parse_iso(value: object) -> datetime | None:
    if value is None or value == "":
        return None
    if isinstance(value, datetime):
        return value if value.tzinfo else value.replace(tzinfo=timezone.utc)
    try:
        parsed = datetime.fromisoformat(str(value).replace("Z", "+00:00"))
    except ValueError:
        return None
    return parsed if parsed.tzinfo else parsed.replace(tzinfo=timezone.utc)


def is_due(task: dict, now: datetime | None = None) -> bool:
    """定时判定：enabled 且 interval_minutes>0，且距 last_run_at 已达间隔（从未运行视为到期）。"""
    if not _truthy(task.get("enabled"), default=False):
        return False
    try:
        interval = int(float(task.get("interval_minutes") or 0))
    except (TypeError, ValueError):
        interval = 0
    if interval <= 0:
        return False
    last = _parse_iso(task.get("last_run_at"))
    if last is None:
        return True
    current = now or datetime.now(timezone.utc)
    if current.tzinfo is None:
        current = current.replace(tzinfo=timezone.utc)
    return current >= last + timedelta(minutes=interval)


def scheduler_loop(db: Database, stop_event: threading.Event, tick_sec: float = 30.0,
                   license_manager: Any = None) -> None:
    """后台调度线程：周期检查 enabled 任务，到期则 start_sync。stop_event 置位即退出。

    授权门控：archive 功能位未开通时整轮跳过（不启动任何同步）。
    """
    while not stop_event.is_set():
        if license_manager is not None and not license_manager.feature_allowed("archive"):
            stop_event.wait(tick_sec)
            continue
        try:
            for task in list_sync_tasks(db):
                if stop_event.is_set():
                    break
                if is_due(task):
                    start_sync(task, db)
        except Exception:
            pass  # 调度异常不退出线程，下一轮重试
        stop_event.wait(tick_sec)


def task_covers_path(task: dict, path: str | Path) -> bool:
    """目标文件路径是否位于同步任务的 media_dir 之内。"""
    media_raw = str(task.get("media_dir") or "").strip()
    if not media_raw:
        return False
    try:
        media_root = Path(media_raw).resolve()
        target = Path(path).resolve()
    except (OSError, RuntimeError):
        return False
    return target.is_relative_to(media_root)


def trigger_sync_for_path(db: Database, target_path: str | Path) -> list[int]:
    """归档成功后触发覆盖目标文件的启用同步任务（后台运行），返回启动的 run id 列表。

    已在运行的任务不重复触发（start_sync 内部防重入）；本函数不抛异常，
    触发失败不影响归档本身。
    """
    started: list[int] = []
    try:
        tasks = list_sync_tasks(db)
    except Exception:
        return started
    for task in tasks:
        if not _truthy(task.get("enabled"), default=False):
            continue
        if not task_covers_path(task, target_path):
            continue
        try:
            result = start_sync(task, db)
        except Exception:
            continue
        if result.get("run_id") and not result.get("already_running"):
            started.append(int(result["run_id"]))
    return started
