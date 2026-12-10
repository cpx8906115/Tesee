"""115 归档 API 模式（CD2 替代二期）：115open 任务的 watch 列表、
移动、重命名走 115 API，不再依赖 CD2 FUSE 挂载的文件操作。

- 识别：watch_dir 位于 115 前缀（/CloudNAS/115open 或
  /media/115open）之下且设置 archive_api_115 开启时走 API 模式。
- 路径：115 API 根无「115open」文件夹，/CloudNAS/115open 即
  API 根（Tesee 在根级、媒体树在 媒体/ 下）；/media/115open
  对应基底「媒体」。映射见 mediaserver/p115_scan.py。
- 计划：与挂载模式共用 archiver.plan_archive_target，目标路径
  一致（双跑对照据此断言）。
- 执行顺序：先写 STRM（本地 /media/115open 树小文本）→ API
  移动 → 必要时重命名 → 列表核实落点（最多 3 次）；失败回删
  STRM，源文件留在 watch 目录待下轮重试。dry_run 只出计划，
  不调用任何写接口。冲突不覆盖。
- 稳定性：与挂载模式同一 file_states 两遍语义（首见 stable=0
  不处理，size+modified 两次一致才候选），数据来自 API 列举
  而非挂载 mtime；115 条目无时间字段时 modified=0，靠 size
  一致判定（转存/秒传落盘为完整文件，语义等价）。
- 快照失效：归档成功后失效目标目录链与来源目录链的扫描快照，
  随后扫描立即可见新文件（不依赖目录版本信号）。
"""

from __future__ import annotations

import asyncio
import logging
from pathlib import Path
from typing import Any

from .archiver import VIDEO_EXTS, _truthy, plan_archive_target
from .db import Database, get_file_state, upsert_file_state
from .mediaserver.guangya_scan import cloud_rel_path
from .mediaserver.p115_scan import (
    P115ScanError,
    P115SnapshotStore,
    _resolve_dir_id_version,
    p115_api_base,
    p115_mount_prefixes,
)
from .recognize import Recognition

logger = logging.getLogger("mymedia.p115_archive")

_VERIFY_ATTEMPTS = 3
_VERIFY_DELAY_SEC = 0.5


def p115_archive_prefix(task: dict, settings: Any) -> str | None:
    """任务 watch_dir 属于 115 时返回挂载前缀，否则 None。"""
    watch = "/" + str(task.get("watch_dir") or "").strip().strip("/")
    prefixes = p115_mount_prefixes(settings)
    if "/CloudNAS/115open" not in prefixes:
        prefixes.append("/CloudNAS/115open")
    for prefix in prefixes:
        if watch == prefix or watch.startswith(prefix + "/"):
            return prefix
    return None


def api_mode_enabled(task: dict, settings: Any) -> str | None:
    """返回 115 前缀表示走 API 模式；None 表示挂载模式。"""
    try:
        enabled = str(settings.get(
            "archive_api_115", "1") or "1").strip().lower()
    except Exception:
        enabled = "1"
    if enabled in ("0", "false", "no", "off", ""):
        return None
    return p115_archive_prefix(task, settings)


def _api_path(prefix: str, logical_path: str, settings: Any) -> str:
    """逻辑路径 -> 115 API 路径（基底 + 相对路径，基底段去重）。"""
    rel = cloud_rel_path(logical_path, prefix)
    base = p115_api_base(prefix, settings)
    base_segments = [s for s in base.split("/") if s]
    rel_segments = [s for s in rel.split("/") if s]
    if base_segments and rel_segments[:len(base_segments)] == base_segments:
        rel_segments = rel_segments[len(base_segments):]
    return "/".join(base_segments + rel_segments)


async def list_watch_files(
    client: Any, task: dict, prefix: str, settings: Any = None,
) -> tuple[list[dict], dict[str, str]]:
    """递归列 watch 目录全部文件：返回 (文件清单, 目录逻辑路径->cid)。

    文件清单元素：{path, file_id, pickcode, size, mtime}，path 为
    逻辑路径。任一目录列举失败抛 P115ScanError（本轮不处理，
    避免误判）。
    """
    watch = "/" + str(task.get("watch_dir") or "").strip().strip("/")
    rel_root = cloud_rel_path(watch, prefix)
    api_base = p115_api_base(prefix, settings)
    try:
        root_id, _version, _sig = await _resolve_dir_id_version(
            client, rel_root, api_base=api_base)
    except P115ScanError:
        raise
    except Exception as exc:
        raise P115ScanError(f"115 watch 目录定位失败：{exc}") from exc
    files: list[dict] = []
    dir_index: dict[str, str] = {watch: root_id}
    queue: list[tuple[str, str]] = [(root_id, watch)]
    while queue:
        cid, logical_dir = queue.pop(0)
        try:
            entries = await client.list_dir(cid)
        except Exception as exc:
            raise P115ScanError(
                f"115 watch 列举失败（{logical_dir}）：{exc}") from exc
        for entry in sorted(entries, key=lambda e: e.name):
            name = str(entry.name or "")
            if not name or name.startswith("."):
                continue
            logical = f"{logical_dir}/{name}"
            if entry.is_dir:
                dir_index[logical] = str(entry.id)
                queue.append((str(entry.id), logical))
            else:
                raw = getattr(entry, "raw", None) or {}
                files.append({
                    "path": logical,
                    "file_id": str(entry.id),
                    "pickcode": str(raw.get("pickcode") or "")
                    if isinstance(raw, dict) else "",
                    "size": int(entry.size or 0),
                    "mtime": float(
                        getattr(entry, "modified", 0.0) or 0.0),
                })
    files.sort(key=lambda f: f["path"])
    return files, dir_index


async def scan_candidates_api(
    task: dict, db: Database, client: Any, prefix: str,
    settings: Any = None,
) -> tuple[list[dict], dict[str, str]]:
    """API 版候选扫描：稳定性两遍语义与挂载模式一致（file_states）。"""
    files, dir_index = await list_watch_files(
        client, task, prefix, settings=settings)
    candidates: list[dict] = []
    for info in files:
        if Path(info["path"]).suffix.lower() not in VIDEO_EXTS:
            continue
        key = info["path"]
        size, mtime = int(info["size"]), float(info["mtime"])
        row = get_file_state(db, key)
        if row is None:
            upsert_file_state(db, key, size, mtime, stable_count=0,
                              processed=0)
            continue
        same = (int(row.get("size") or 0) == size
                and float(row.get("mtime") or 0.0) == mtime)
        if same:
            stable = int(row.get("stable_count") or 0) + 1
            processed = int(row.get("processed") or 0)
        else:
            stable = 0
            processed = 0
        upsert_file_state(db, key, size, mtime, stable_count=stable,
                          processed=processed)
        if stable >= 1 and not processed:
            candidates.append(info)
    return candidates, dir_index


async def _delete_empty_dirs_api(
    client: Any, source_path: str, watch_dir: str,
    dir_index: dict[str, str],
) -> None:
    """自源文件父目录向上删空目录（到 watch 根为止），失败静默。"""
    current = str(Path(source_path).parent)
    watch = "/" + str(watch_dir or "").strip().strip("/")
    while current and current != watch and current.startswith(watch + "/"):
        cid = dir_index.get(current)
        if not cid:
            break
        try:
            entries = await client.list_dir(cid)
            if entries:
                break
            await client.delete_file(cid)
        except Exception:
            break
        current = str(Path(current).parent)


def _invalidate_snapshot_chain(
    store: P115SnapshotStore | None, prefix: str,
    logical_paths: list[str], settings: Any,
) -> None:
    """失效逻辑路径对应的 API 目录链快照（含全部祖先目录）。"""
    if store is None:
        return
    try:
        for logical in logical_paths:
            api_rel = _api_path(prefix, logical, settings)
            segments = [s for s in api_rel.split("/") if s]
            for depth in range(len(segments), 0, -1):
                store.invalidate_path("/".join(segments[:depth]))
        store.save()
    except Exception:
        logger.debug("115 归档后快照失效失败（忽略）", exc_info=True)


async def archive_file_api(
    task: dict, source_path: str, file_id: str,
    recognition: Recognition, client: Any, prefix: str,
    dir_index: dict[str, str] | None = None,
    settings: Any = None,
    snapshot_store: P115SnapshotStore | None = None,
) -> dict:
    """API 模式归档单个文件：计划 -> STRM -> 移动 -> 重命名 -> 核实。"""
    result = {"status": "failed", "target_path": "", "strm_path": "",
              "error": ""}
    source_name = Path(source_path).name
    plan = plan_archive_target(task, source_name, recognition)
    if plan["status"] != "planned":
        result["status"] = plan["status"]
        result["error"] = plan["error"]
        return result
    result["target_path"] = plan["target_path"]
    result["strm_path"] = plan["strm_path"]

    if _truthy(task.get("dry_run"), default=True):
        result["status"] = "dry_run"
        return result

    target_api = _api_path(prefix, plan["target_path"], settings)
    target_dir_api = str(Path(target_api).parent)
    if target_dir_api == ".":
        target_dir_api = ""
    target_name = Path(target_api).name
    strm_written: Path | None = None
    try:
        target_cid = await client.ensure_dir_path(target_dir_api)
        # 冲突检查：目标目录已有同名文件则跳过不覆盖
        existing = await client.list_dir(target_cid)
        if any(str(e.name) == target_name for e in existing):
            result["status"] = "skipped_conflict"
            result["error"] = "目标文件已存在，跳过不覆盖"
            return result
        # 先写 STRM（本地小文本）；移动失败时回删，源文件留待重试
        if plan["strm_path"]:
            strm_written = Path(plan["strm_path"])
            strm_written.parent.mkdir(parents=True, exist_ok=True)
            strm_written.write_text(plan["target_path"], encoding="utf-8")
        await client.move_file(str(file_id), target_cid)
        if target_name != source_name:
            await client.rename_file(str(file_id), target_name)
        # 列表核实落点（接口报成功但未落盘时判失败，STRM 回删）
        landed_ok = False
        for attempt in range(_VERIFY_ATTEMPTS):
            if attempt:
                await asyncio.sleep(_VERIFY_DELAY_SEC)
            landed = await client.list_dir(target_cid)
            if any(str(e.id) == str(file_id)
                   and str(e.name) == target_name for e in landed):
                landed_ok = True
                break
        if not landed_ok:
            raise RuntimeError("115 移动后未在目标目录核实到文件")
        if _truthy(task.get("delete_empty_dir"), default=True):
            await _delete_empty_dirs_api(
                client, source_path, str(task.get("watch_dir") or ""),
                dir_index or {})
        _invalidate_snapshot_chain(
            snapshot_store, prefix,
            [str(Path(plan["target_path"]).parent),
             str(Path(source_path).parent)],
            settings)
        result["status"] = "success"
        result["error"] = ""
        return result
    except Exception as exc:  # noqa: BLE001 - 归档失败统一记 failed
        if strm_written is not None:
            try:
                strm_written.unlink(missing_ok=True)
            except OSError:
                pass
        result["status"] = "failed"
        result["error"] = str(exc)
        return result


async def compare_archive_plans(
    task: dict, settings: Any, client: Any, recognizer,
) -> dict:
    """115 对照：同一批待归档文件，挂载列表与 API 列表分别出计划比对。

    ``recognizer`` 为 async (name, hint_path) -> Recognition。
    挂载侧只读列目录（不写 file_states），两侧都只算计划不执行。
    """
    prefix = p115_archive_prefix(task, settings)
    if prefix is None:
        return {"ok": False, "error": "该任务 watch_dir 不在 115 前缀下"}
    watch = Path(str(task.get("watch_dir") or ""))
    mount_files = sorted(
        str(p) for p in watch.rglob("*")
        if p.is_file() and p.suffix.lower() in VIDEO_EXTS) \
        if watch.is_dir() else []
    api_files, _dirs = await list_watch_files(
        client, task, prefix, settings=settings)
    api_paths = sorted(
        f["path"] for f in api_files
        if Path(f["path"]).suffix.lower() in VIDEO_EXTS)

    async def _plans(paths: list[str]) -> dict[str, str]:
        plans: dict[str, str] = {}
        for path in paths:
            recognition = await recognizer(Path(path).name, path)
            plan = plan_archive_target(task, Path(path).name, recognition)
            plans[path] = plan["target_path"] if plan["status"] == "planned" \
                else f"[{plan['status']}]"
        return plans

    mount_plans = await _plans(mount_files)
    api_plans = await _plans(api_paths)
    only_mount = sorted(set(mount_plans) - set(api_plans))
    only_api = sorted(set(api_plans) - set(mount_plans))
    plan_mismatch = [
        {"path": p, "mount_target": mount_plans[p],
         "api_target": api_plans[p]}
        for p in sorted(set(mount_plans) & set(api_plans))
        if mount_plans[p] != api_plans[p]
    ]
    return {
        "ok": True,
        "task_id": int(task.get("id") or 0),
        "task_name": str(task.get("name") or ""),
        "api_base": p115_api_base(prefix, settings),
        "mount_count": len(mount_plans),
        "api_count": len(api_plans),
        "only_mount_count": len(only_mount),
        "only_api_count": len(only_api),
        "plan_mismatch_count": len(plan_mismatch),
        "only_mount": only_mount[:20],
        "only_api": only_api[:20],
        "plan_mismatch": plan_mismatch[:20],
        "consistent": not only_mount and not only_api and not plan_mismatch,
    }
