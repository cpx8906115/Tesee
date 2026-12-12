"""下载器联动服务：qB 任务管理口径 + 下载完成自动归档。

管理口径：
- 列表默认只读展示全部任务；
- Tesee 只管理自己添加的任务（添加时打分类 ``tesee``）；
- 暂停/继续/删除等写操作仅限 tesee 分类任务，且须页面二次确认
  （服务层以 ``confirm`` 参数把关，未确认抛 :class:`ConfirmationRequired`）。

完成自动归档：监控 tesee 分类任务完成状态，完成后把文件交给现有归档
管线（识别 recognize → 归档 archive_file → STRM → Emby 刷新，与
watcher.process_task 同一入口函数）。下载原件不移动：先硬链接（失败则
复制）到暂存再归档，qB 可继续做种。
"""

from __future__ import annotations

import json
import os
import shutil
from pathlib import Path
from typing import Any

from ..archiver import VIDEO_EXTS, archive_file
from ..db import add_history, get_task, list_tasks, mark_file_processed
from ..notify import emby_refresh
from ..parser import extract_tmdb_hint
from ..recognize import recognize
from ..syncer import trigger_sync_for_path
from ..tmdb import TMDBClient
from ..ai import AIClient
from . import models
from .common import sget, sget_bool, sget_int, sget_secret, tg_notify, truthy
from .qbittorrent import TESEE_CATEGORY, QBError, torrent_group


class ConfirmationRequired(Exception):
    """写操作未二次确认。"""


class NotTeseeTask(Exception):
    """目标任务不属于 tesee 分类，拒绝写操作。"""


async def guarded_write(qb: Any, torrent_hash: str, action: str, *, confirm: bool = False,
                        delete_files: bool = False) -> dict:
    """暂停/继续/删除：仅 tesee 分类 + 必须 confirm=True。"""
    torrent = await qb.get_torrent(torrent_hash)
    if torrent is None:
        raise QBError("任务不存在")
    if torrent.get("category") != TESEE_CATEGORY:
        raise NotTeseeTask("该任务不属于 Tesee 分类，已拒绝操作")
    if not confirm:
        raise ConfirmationRequired("写操作需要二次确认")
    if action == "pause":
        await qb.pause(torrent_hash)
    elif action == "resume":
        await qb.resume(torrent_hash)
    elif action == "delete":
        await qb.delete(torrent_hash, delete_files=delete_files)
    else:
        raise QBError(f"未知操作 {action}")
    return torrent


async def cleanup_completed(qb: Any) -> int:
    """一键清理已完成任务：仅 tesee 分类、分类为「已完成」且进度 100%，
    只移除 qB 任务记录，不删已下载文件。返回清理个数。"""
    torrents = await qb.list_torrents(category=TESEE_CATEGORY)
    hashes = [
        t["hash"] for t in torrents
        if torrent_group(t) == "completed" and float(t.get("progress") or 0) >= 1.0
    ]
    if hashes:
        await qb.delete_many(hashes, delete_files=False)
    return len(hashes)


def collect_video_files(content_path: str) -> list[Path]:
    path = Path(str(content_path or ""))
    if path.is_file():
        return [path] if path.suffix.lower() in VIDEO_EXTS else []
    if path.is_dir():
        return sorted(
            p for p in path.rglob("*") if p.is_file() and p.suffix.lower() in VIDEO_EXTS
        )
    return []


def _choose_archive_task(db: Any, settings: Any, content_path: str) -> dict | None:
    task_id = sget_int(settings, "qb_archive_task_id", 0)
    if task_id > 0:
        task = get_task(db, task_id)
        if task is not None:
            return task
    tasks = list_tasks(db)
    download_dir = sget(settings, "qb_download_dir", "")
    for task in tasks:
        watch = str(task.get("watch_dir") or "")
        if watch and (str(content_path).startswith(watch) or (download_dir and watch == download_dir)):
            return task
    for task in tasks:
        if truthy(task.get("enabled")):
            return task
    return tasks[0] if tasks else None


def _stage_file(source: Path) -> Path:
    """硬链接/复制到同目录暂存，归档移动暂存件而非 qB 原件。"""
    staging_dir = source.parent / ".tesee-staging"
    staging_dir.mkdir(parents=True, exist_ok=True)
    staged = staging_dir / source.name
    if staged.exists():
        staged.unlink()
    try:
        os.link(source, staged)
    except OSError:
        shutil.copy2(source, staged)
    return staged


async def archive_download_files(
    db: Any,
    settings: Any,
    files: list[Path],
    task: dict,
    *,
    tmdb_factory: Any = None,
    ai_factory: Any = None,
) -> list[dict]:
    """把下载文件逐个送入现有归档管线（与 watcher.process_task 同入口）。"""
    tmdb = tmdb_factory() if callable(tmdb_factory) else TMDBClient(
        sget_secret(settings, "tmdb_api_key")
    )
    use_ai = truthy(task.get("use_ai"), default=True)
    ai = None
    if use_ai:
        ai = ai_factory() if callable(ai_factory) else AIClient(
            sget(settings, "ai_base_url"), sget(settings, "ai_model"),
            sget_secret(settings, "ai_api_key"),
        )
    results: list[dict] = []
    for source in files:
        staged: Path | None = None
        try:
            staged = _stage_file(source)
            hint = extract_tmdb_hint(str(source))
            recognition = await recognize(source.name, hint, tmdb, ai, use_ai=use_ai)
            result = archive_file(task, staged, recognition, db)
        except Exception as exc:  # noqa: BLE001 - 单文件失败不中断整批
            result = {"status": "failed", "target_path": "", "strm_path": "", "error": str(exc)}
            recognition = None
        if staged is not None and result["status"] != "success" and staged.exists():
            try:
                staged.unlink()
            except OSError:
                pass
        match = recognition.match if recognition else None
        add_history(
            db,
            task_id=task.get("id"),
            source_path=str(source),
            file_name=source.name,
            status=result["status"],
            recognition_json=(
                json.dumps(
                    {
                        "match": {"id": match.id, "title": match.title} if match else None,
                        "note": recognition.note if recognition else "",
                    },
                    ensure_ascii=False,
                )
                if recognition else None
            ),
            tmdb_id=match.id if match else None,
            title=match.title if match else source.stem,
            season=recognition.season if recognition else None,
            episode=recognition.episode if recognition else None,
            target_path=result["target_path"],
            strm_path=result["strm_path"],
            used_ai=1 if (recognition and recognition.used_ai) else 0,
            error=result["error"],
        )
        if result["status"] in ("success", "dry_run", "skipped_conflict", "unmatched"):
            try:
                mark_file_processed(db, str(source))
            except Exception:
                pass
        if result["status"] == "success":
            await emby_refresh(
                sget(settings, "emby_url"), sget_secret(settings, "emby_api_key")
            )
            try:
                trigger_sync_for_path(db, result["target_path"])
            except Exception:
                pass
        results.append({**result, "source_path": str(source), "file_name": source.name})
    return results


async def run_archive_monitor(
    db: Any,
    settings: Any,
    qb: Any,
    *,
    tmdb_factory: Any = None,
    ai_factory: Any = None,
) -> dict:
    """监控 tesee 分类任务完成状态，完成后自动归档（开关 qb_archive_enabled）。"""
    if not sget_bool(settings, "qb_archive_enabled", False):
        return {"skipped": True, "reason": "qb_archive_enabled 未开启"}
    torrents = await qb.list_torrents(category=TESEE_CATEGORY)
    summary: dict[str, Any] = {"checked": len(torrents), "archived": 0, "failed": 0, "details": []}
    for torrent in torrents:
        if not torrent.get("completed"):
            continue
        torrent_hash = torrent["hash"]
        existing = models.get_download_archive_log(db, torrent_hash)
        if existing and existing.get("status") == "archived":
            continue
        if existing and existing.get("status") in ("failed", "partial"):
            # 失败节流：1 小时内不重试，避免每轮重复识别刷历史
            from datetime import datetime, timezone

            try:
                updated = datetime.fromisoformat(str(existing.get("updated") or ""))
                age = (datetime.now(timezone.utc) - updated).total_seconds()
            except (TypeError, ValueError):
                age = 3601
            if age < 3600:
                continue
        content_path = torrent.get("content_path") or (
            f"{torrent.get('save_path')}/{torrent.get('name')}"
            if torrent.get("save_path") else ""
        )
        task = _choose_archive_task(db, settings, content_path)
        if existing and existing.get("status") == "dry_run" and task is not None \
                and truthy(task.get("dry_run"), default=True):
            continue  # 任务仍是演练模式：不重复预演；切实跑后下一轮自动归档
        if task is None:
            models.upsert_download_archive_log(
                db, torrent_hash, name=torrent.get("name", ""),
                category=TESEE_CATEGORY, content_path=content_path,
                status="failed", detail="未找到可用归档任务，请先在任务页创建归档任务",
            )
            summary["failed"] += 1
            continue
        files = collect_video_files(content_path)
        if not files:
            models.upsert_download_archive_log(
                db, torrent_hash, name=torrent.get("name", ""),
                category=TESEE_CATEGORY, content_path=content_path,
                status="failed", detail="下载路径下未找到视频文件",
            )
            summary["failed"] += 1
            continue
        results = await archive_download_files(
            db, settings, files, task, tmdb_factory=tmdb_factory, ai_factory=ai_factory
        )
        statuses = [r["status"] for r in results]
        if all(s == "success" for s in statuses):
            status = "archived"
        elif all(s == "dry_run" for s in statuses):
            status = "dry_run"
        elif any(s == "success" for s in statuses):
            status = "partial"
        else:
            status = "failed"
        detail = "；".join(f"{r['file_name']}: {r['status']}" for r in results)
        models.upsert_download_archive_log(
            db, torrent_hash, name=torrent.get("name", ""),
            category=TESEE_CATEGORY, content_path=content_path,
            status=status, detail=detail,
        )
        summary["details"].append({"hash": torrent_hash, "status": status, "files": len(files)})
        if status in ("archived", "partial", "dry_run"):
            summary["archived"] += 1
            if status == "archived":
                await tg_notify(
                    settings, "download",
                    f"⬇️ 下载完成并已归档：《{torrent.get('name', '')}》（{len(files)} 个文件）",
                )
        else:
            summary["failed"] += 1
    return summary
