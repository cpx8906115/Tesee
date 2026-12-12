"""光鸭归档 API 模式：GY 任务的 watch 列表、移动、
重命名走光鸭 API，不依赖 FUSE 挂载的文件操作。

- 识别：watch_dir 位于光鸭前缀（/CloudNAS/光鸭云盘 或媒体挂载前缀）
  之下且设置 archive_api_guangya 开启时走 API 模式；115open 等
  其他任务保持挂载文件操作。
- 计划：与挂载模式共用 archiver.plan_archive_target，目标路径一致
  。
- 执行顺序：先写 STRM（仍经挂载路径写小文本——光鸭无小文件上传
  接口）→ API
  移动 → 必要时重命名 → 列表核实落点；移动失败回删 STRM，源文件
  留在 watch 目录待下轮重试。dry_run 只出计划，不调用任何写接口。
- 稳定性：与挂载模式同一 file_states 逻辑（size/mtime 两次一致
  才处理），路径键为逻辑路径（/CloudNAS/光鸭云盘/...），与挂载
  模式的历史状态互通。
"""

from __future__ import annotations

import logging
from pathlib import Path
from typing import Any

from .archiver import (_truthy, plan_archive_target,
                       scan_candidates_api_core)
from .db import Database
from .mediaserver.guangya_scan import (
    GuangyaScanError,
    _resolve_dir_id,
    cloud_rel_path,
    guangya_api_base,
    guangya_mount_prefixes,
)
from .recognize import Recognition

logger = logging.getLogger("mymedia.guangya_archive")


def guangya_archive_prefix(task: dict, settings: Any) -> str | None:
    """任务 watch_dir 属于光鸭时返回挂载前缀，否则 None。"""
    watch = "/" + str(task.get("watch_dir") or "").strip().strip("/")
    prefixes = guangya_mount_prefixes(settings)
    if "/CloudNAS/光鸭云盘" not in prefixes:
        prefixes.append("/CloudNAS/光鸭云盘")
    for prefix in prefixes:
        if watch == prefix or watch.startswith(prefix + "/"):
            return prefix
    return None


def api_mode_enabled(task: dict, settings: Any) -> str | None:
    """返回光鸭前缀表示走 API 模式；None 表示挂载模式。"""
    try:
        enabled = str(settings.get(
            "archive_api_guangya", "1") or "1").strip().lower()
    except Exception:
        enabled = "1"
    if enabled in ("0", "false", "no", "off", ""):
        return None
    return guangya_archive_prefix(task, settings)


async def list_watch_files(
    client: Any, task: dict, prefix: str, settings: Any = None,
) -> tuple[list[dict], dict[str, str]]:
    """递归列 watch 目录全部文件：返回 (文件清单, 目录逻辑路径->id)。

    文件清单元素：{path, file_id, size, mtime}，path 为逻辑路径。
    任一目录列举失败抛 GuangyaScanError（本轮不处理，避免误判）。
    API 基底按 prefix 查 media_guangya_api_bases 映射（如
    /CloudNAS/光鸭云盘 -> 根，/media/光鸭云盘 -> media）。
    """
    watch = "/" + str(task.get("watch_dir") or "").strip().strip("/")
    rel_root = cloud_rel_path(watch, prefix)
    api_base = guangya_api_base(prefix, settings)
    try:
        root_id = await _resolve_dir_id(client, rel_root, api_base=api_base)
    except GuangyaScanError:
        raise
    except Exception as exc:
        raise GuangyaScanError(f"光鸭 watch 目录定位失败：{exc}") from exc
    files: list[dict] = []
    dir_index: dict[str, str] = {watch: root_id}
    queue: list[tuple[str, str]] = [(root_id, watch)]
    while queue:
        dir_id, logical_dir = queue.pop(0)
        try:
            entries = await client.list_dir(dir_id)
        except Exception as exc:
            raise GuangyaScanError(
                f"光鸭 watch 列举失败（{logical_dir}）：{exc}") from exc
        for entry in sorted(entries, key=lambda e: e.name):
            name = str(entry.name or "")
            if not name or name.startswith("."):
                continue
            logical = f"{logical_dir}/{name}"
            if entry.is_dir:
                dir_index[logical] = str(entry.id)
                queue.append((str(entry.id), logical))
            else:
                files.append({
                    "path": logical,
                    "file_id": str(entry.id),
                    "size": int(entry.size or 0),
                    "mtime": float(getattr(entry, "modified", 0.0) or 0.0),
                })
    files.sort(key=lambda f: f["path"])
    return files, dir_index


async def scan_candidates_api(
    task: dict, db: Database, client: Any, prefix: str,
    settings: Any = None,
) -> tuple[list[dict], dict[str, str]]:
    """API 版候选扫描：稳定性判定与挂载模式一致（file_states）。"""
    return await scan_candidates_api_core(
        task, db, client, prefix, list_watch_files, settings=settings)


async def _delete_empty_dirs_api(
    client: Any, source_path: str, watch_dir: str,
    dir_index: dict[str, str],
) -> None:
    """自源文件父目录向上删空目录（到 watch 根为止），失败静默。"""
    current = str(Path(source_path).parent)
    watch = "/" + str(watch_dir or "").strip().strip("/")
    while current and current != watch and current.startswith(watch + "/"):
        dir_id = dir_index.get(current)
        if not dir_id:
            break
        try:
            entries = await client.list_dir(dir_id)
            if entries:
                break
            await client.delete_file(dir_id)
        except Exception:
            break
        current = str(Path(current).parent)


async def archive_file_api(
    task: dict, source_path: str, file_id: str,
    recognition: Recognition, client: Any, prefix: str,
    dir_index: dict[str, str] | None = None,
    settings: Any = None,
) -> dict:
    """API 模式归档单个文件：计划 -> STRM -> 移动 -> 重命名 -> 核实。

    移动目标按 prefix 的 API 基底解析：先定位基底目录（不存在抛
    GuangyaScanError，不创建基底），再在其下 ensure 目标相对目录，
    基底段不重复创建。
    """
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

    target_rel = cloud_rel_path(plan["target_path"], prefix)
    target_dir_rel = str(Path(target_rel).parent)
    if target_dir_rel == ".":
        target_dir_rel = ""
    target_name = Path(target_rel).name
    api_base = guangya_api_base(prefix, settings)
    base_segments = [s for s in api_base.split("/") if s]
    rel_segments = [s for s in target_dir_rel.split("/") if s]
    if base_segments and rel_segments[:len(base_segments)] == base_segments:
        # rel 已含基底段（API 侧路径）：归一化掉，避免基底段重复
        rel_segments = rel_segments[len(base_segments):]
    target_dir_rel = "/".join(rel_segments)
    strm_written: Path | None = None
    try:
        # 先定位基底（不存在抛 GuangyaScanError，不创建基底），
        # 再在基底下 ensure 目标目录
        base_id = await _resolve_dir_id(client, "", api_base=api_base)
        target_dir = await client.ensure_dir(
            target_dir_rel, parent_id=base_id)
        target_dir_id = str(target_dir.id)
        # 冲突检查：目标目录已有同名文件则跳过不覆盖
        existing = await client.list_dir(target_dir_id)
        if any(str(e.name) == target_name for e in existing):
            result["status"] = "skipped_conflict"
            result["error"] = "目标文件已存在，跳过不覆盖"
            return result
        # 先写 STRM（挂载小文本）；移动失败时回删，源文件留待重试
        if plan["strm_path"]:
            strm_written = Path(plan["strm_path"])
            strm_written.parent.mkdir(parents=True, exist_ok=True)
            strm_written.write_text(plan["target_path"], encoding="utf-8")
        await client.move_file(str(file_id), target_dir_id)
        if target_name != source_name:
            await client.rename_file(str(file_id), target_name)
        # 列表核实落点（接口报成功但未落盘时判失败，STRM 回删）
        landed = await client.list_dir(target_dir_id)
        if not any(str(e.id) == str(file_id) and str(e.name) == target_name
                   for e in landed):
            raise RuntimeError("光鸭移动后未在目标目录核实到文件")
        if _truthy(task.get("delete_empty_dir"), default=True):
            await _delete_empty_dirs_api(
                client, source_path, str(task.get("watch_dir") or ""),
                dir_index or {})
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
