"""下载器联动服务：qB 任务管理口径 + 下载完成自动归档。

管理口径：
- 列表默认只读展示全部任务；
- Tesee 只管理自己添加的任务（添加时打分类 ``tesee``）；
- 暂停/继续/删除等写操作仅限 tesee 分类任务，且须页面二次确认
  （服务层以 ``confirm`` 参数把关，未确认抛 :class:`ConfirmationRequired`）。

完成自动归档：监控 tesee 分类任务完成状态，完成后把文件交给现有归档
管线（识别 recognize → 归档 → STRM → Emby 刷新）。

先上云再归档：归档任务为 115 任务时，先把
下载文件秒传/上传到 115 目标媒体目录（按识别结果的分类/命名计划），
上云核实成功后才写指向云端文件的 STRM，不产生本地归档副本；上云
失败则回退本地归档保留文件、状态记 failed 待下一轮重试（1 小时节流），
重试上云成功后删除先前回退产生的本地副本。非 115 任务保持原本地
归档。qB 原件始终不移动、不删除，继续做种。
"""

from __future__ import annotations

import json
import os
import shutil
from pathlib import Path
from typing import Any

from ..archiver import VIDEO_EXTS, archive_file, plan_archive_target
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


def _previous_local_fallback(db: Any, source: Path, target_path: str) -> bool:
    """此前上云失败回退本地归档过同一文件（history 有记录）。

    只有这种本地副本才允许在上云成功后删除，避免误删挂载盘上的
    云端文件本体。
    """
    try:
        row = db.query_one(
            "SELECT id FROM history WHERE source_path=? AND target_path=?"
            " AND status='failed' AND error LIKE '%上云失败%' LIMIT 1",
            (str(source), target_path),
        )
    except Exception:
        return False
    return row is not None


async def _archive_file_cloud_first(
    db: Any, settings: Any, task: dict, source: Path,
    recognition: Any, prefix: str, p115_factory: Any = None,
) -> dict:
    """115 任务：先上云到目标媒体目录，成功后写 STRM。

    返回与 archive_file 同形状 dict，另带 ``cloud`` 标记。
    上云失败抛异常，由调用方回退本地归档并标记待重试。
    """
    import asyncio as _asyncio

    from ..p115_archive import _api_path, _invalidate_snapshot_chain

    result = {"status": "failed", "target_path": "", "strm_path": "",
              "error": "", "cloud": True}
    plan = plan_archive_target(task, source.name, recognition)
    if plan["status"] != "planned":
        result["status"] = plan["status"]
        result["error"] = plan["error"]
        return result
    result["target_path"] = plan["target_path"]
    result["strm_path"] = plan["strm_path"]
    if truthy(task.get("dry_run"), default=True):
        result["status"] = "dry_run"
        return result

    if p115_factory is not None:
        client = p115_factory()
    else:
        from ..tesee.clients.p115 import P115Client

        client = P115Client(settings)
    target_api = _api_path(prefix, plan["target_path"], settings)
    target_dir_api = str(Path(target_api).parent)
    if target_dir_api == ".":
        target_dir_api = ""
    target_name = Path(target_api).name
    size = source.stat().st_size

    target_cid = await client.ensure_dir_path(target_dir_api)
    existing = await client.list_dir(target_cid)
    landed = next(
        (e for e in existing
         if str(e.name) == target_name and not e.is_dir), None)
    if landed is not None and int(landed.size or 0) != size:
        result["status"] = "skipped_conflict"
        result["error"] = "115 目标文件已存在且大小不同，跳过不覆盖"
        return result
    if landed is None:
        await client.upload_file(
            str(source), target_cid, filename=target_name)
        # 列表核实落盘（同名+大小一致，最多 3 次）
        for attempt in range(3):
            if attempt:
                await _asyncio.sleep(1.0)
            entries = await client.list_dir(target_cid)
            landed = next(
                (e for e in entries
                 if str(e.name) == target_name and not e.is_dir
                 and int(e.size or 0) == size), None)
            if landed is not None:
                break
        if landed is None:
            raise RuntimeError("上云后未在 115 目标目录核实到文件")
    # 上云成功后才写 STRM（指向云端逻辑路径）
    if plan["strm_path"]:
        strm_target = Path(plan["strm_path"])
        strm_target.parent.mkdir(parents=True, exist_ok=True)
        strm_target.write_text(plan["target_path"], encoding="utf-8")
    # 删除此前上云失败回退产生的本地副本（仅限有 history 记录的）
    local_copy = Path(plan["target_path"])
    if local_copy.is_file() and _previous_local_fallback(
            db, source, plan["target_path"]):
        try:
            local_copy.unlink()
        except OSError:
            pass
    try:
        from ..mediaserver.p115_scan import P115SnapshotStore

        db_path = getattr(db, "path", None) or getattr(db, "_path", None)
        store = (P115SnapshotStore(
            Path(db_path).parent / "p115_dir_snapshots.json")
            if db_path else None)
        _invalidate_snapshot_chain(
            store, prefix, [str(Path(plan["target_path"]).parent)],
            settings)
    except Exception:
        pass
    result["status"] = "success"
    return result


async def archive_download_files(
    db: Any,
    settings: Any,
    files: list[Path],
    task: dict,
    *,
    tmdb_factory: Any = None,
    ai_factory: Any = None,
    p115_factory: Any = None,
) -> list[dict]:
    """把下载文件逐个归档：115 任务先上云再写 STRM，其余本地归档。"""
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
    from ..p115_archive import api_mode_enabled

    cloud_prefix = api_mode_enabled(task, settings)
    results: list[dict] = []
    for source in files:
        staged: Path | None = None
        recognition = None
        try:
            hint = extract_tmdb_hint(str(source))
            recognition = await recognize(source.name, hint, tmdb, ai, use_ai=use_ai)
            if cloud_prefix:
                try:
                    result = await _archive_file_cloud_first(
                        db, settings, task, source, recognition,
                        cloud_prefix, p115_factory=p115_factory)
                except Exception as cloud_exc:  # noqa: BLE001
                    # 上云失败：回退本地归档保留文件，记 failed 待重试
                    staged = _stage_file(source)
                    local = archive_file(task, staged, recognition, db)
                    if local["status"] == "skipped_conflict":
                        # 本地副本已在（上轮回退产物），视为已保留
                        local = {**local, "status": "success"}
                    result = {
                        "status": "failed",
                        "target_path": local.get("target_path", ""),
                        "strm_path": local.get("strm_path", ""),
                        "error": (
                            f"上云失败（{cloud_exc}），已回退本地归档"
                            f"（{local['status']}），待重试上云"),
                        "cloud": True,
                    }
            else:
                staged = _stage_file(source)
                result = archive_file(task, staged, recognition, db)
        except Exception as exc:  # noqa: BLE001 - 单文件失败不中断整批
            result = {"status": "failed", "target_path": "", "strm_path": "", "error": str(exc)}
            if recognition is None:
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


#: qB 归档失败重试上限（failed/partial 累计达上限后停重试并告警一次；
#: 设置 qb_archive_retry_max 可覆盖，0/负数视为用默认值）
ARCHIVE_RETRY_MAX = 5


async def run_archive_monitor(
    db: Any,
    settings: Any,
    qb: Any,
    *,
    tmdb_factory: Any = None,
    ai_factory: Any = None,
    p115_factory: Any = None,
) -> dict:
    """监控 tesee 分类任务完成状态，完成后先上云再归档（开关 qb_archive_enabled）。"""
    if not sget_bool(settings, "qb_archive_enabled", False):
        return {"skipped": True, "reason": "qb_archive_enabled 未开启"}
    torrents = await qb.list_torrents(category=TESEE_CATEGORY)
    retry_max = sget_int(settings, "qb_archive_retry_max", ARCHIVE_RETRY_MAX)
    if retry_max <= 0:
        retry_max = ARCHIVE_RETRY_MAX
    summary: dict[str, Any] = {"checked": len(torrents), "archived": 0, "failed": 0,
                               "skipped_retry_cap": 0, "details": []}
    for torrent in torrents:
        if not torrent.get("completed"):
            continue
        torrent_hash = torrent["hash"]
        existing = models.get_download_archive_log(db, torrent_hash)
        if existing and existing.get("status") == "archived":
            continue
        prev_attempts = int((existing or {}).get("attempts") or 0)
        if existing and existing.get("status") in ("failed", "partial") \
                and prev_attempts >= retry_max:
            summary["skipped_retry_cap"] += 1
            continue  # 已达重试上限：停重试（达上限时已告警一次）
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
        async def _record(status: str, detail: str) -> None:
            attempts = prev_attempts + 1 if status in ("failed", "partial") else 0
            models.upsert_download_archive_log(
                db, torrent_hash, name=torrent.get("name", ""),
                category=TESEE_CATEGORY, content_path=content_path,
                status=status, detail=detail, attempts=attempts,
            )
            if attempts >= retry_max and prev_attempts < retry_max:
                await tg_notify(
                    settings, "download",
                    f"⚠️ qB 归档重试已达上限（{attempts}/{retry_max}），停止重试："
                    f"《{torrent.get('name', '')}》\n{detail[:300]}",
                )

        content_path = torrent.get("content_path") or (
            f"{torrent.get('save_path')}/{torrent.get('name')}"
            if torrent.get("save_path") else ""
        )
        task = _choose_archive_task(db, settings, content_path)
        if existing and existing.get("status") == "dry_run" and task is not None \
                and truthy(task.get("dry_run"), default=True):
            continue  # 任务仍是演练模式：不重复预演；切实跑后下一轮自动归档
        if task is None:
            await _record("failed", "未找到可用归档任务，请先在任务页创建归档任务")
            summary["failed"] += 1
            continue
        files = collect_video_files(content_path)
        if not files:
            await _record("failed", "下载路径下未找到视频文件")
            summary["failed"] += 1
            continue
        results = await archive_download_files(
            db, settings, files, task, tmdb_factory=tmdb_factory,
            ai_factory=ai_factory, p115_factory=p115_factory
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
        detail = "；".join(
            f"{r['file_name']}: {r['status']}"
            + (f"（{r['error']}）" if r.get("error") else "")
            for r in results)
        await _record(status, detail)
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
