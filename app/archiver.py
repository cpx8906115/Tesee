"""归档执行：目标路径生成、移动/改名、STRM 生成、冲突与越界校验。

注意：:func:`archive_file` **不写 history**，只返回结果 dict；
history 由 watcher（调用方）统一落库。
"""

from __future__ import annotations

import json
import os
import re
import shutil
from pathlib import Path
from typing import Any

from .recognize import Recognition
from .tmdb import TMDBMatch
from .settings_util import truthy as _truthy

VIDEO_EXTS = {
    ".mkv", ".mp4", ".avi", ".ts", ".mov", ".wmv", ".flv",
    ".m4v", ".mpg", ".mpeg", ".rmvb",
}

_ILLEGAL_CHARS = re.compile(r'[/\\:*?"<>|\x00-\x1f]')


def default_category_rules() -> list[dict]:
    """默认分类规则（顺序匹配，genre_id 可选；16=动画）。"""
    return [
        {"media_type": "tv", "genre_id": 16, "subdir": "动漫"},
        {"media_type": "tv", "subdir": "电视剧"},
        {"media_type": "movie", "subdir": "电影"},
    ]


def _coerce_rules(rules: object) -> list[dict]:
    if rules is None:
        return default_category_rules()
    if isinstance(rules, str):
        text = rules.strip()
        if not text:
            return default_category_rules()
        try:
            parsed = json.loads(text)
        except (json.JSONDecodeError, ValueError):
            return default_category_rules()
        return _coerce_rules(parsed)
    if isinstance(rules, list):
        cleaned = [r for r in rules if isinstance(r, dict) and r.get("subdir")]
        return cleaned or default_category_rules()
    return default_category_rules()


def category_for(match: TMDBMatch, rules: object) -> str:
    """按规则顺序匹配分类子目录；无规则命中时按媒体类型兜底。"""
    for rule in _coerce_rules(rules):
        rule_type = rule.get("media_type")
        if rule_type and str(rule_type).lower() != match.media_type:
            continue
        genre_id = rule.get("genre_id")
        if genre_id is not None:
            try:
                if int(genre_id) not in match.genre_ids:
                    continue
            except (TypeError, ValueError):
                continue
        origin = rule.get("origin")
        if origin:
            wanted = {str(c).upper() for c in (origin if isinstance(origin, list) else [origin])}
            have = {str(c).upper() for c in (match.origin_country or [])}
            if not (wanted & have):
                continue
        origin_not = rule.get("origin_not")
        if origin_not:
            unwanted = {str(c).upper() for c in (origin_not if isinstance(origin_not, list) else [origin_not])}
            have = {str(c).upper() for c in (match.origin_country or [])}
            if unwanted & have:
                continue
        subdir = str(rule.get("subdir") or "").strip()
        if subdir:
            return subdir
    if match.media_type == "tv":
        return "动漫" if 16 in match.genre_ids else "电视剧"
    return "电影"


def _clean_title(title: str) -> str:
    """清洗标题中的非法路径字符（/ \\ : * ? " < > | 替换为空格）。"""
    cleaned = _ILLEGAL_CHARS.sub(" ", str(title or ""))
    cleaned = re.sub(r"\s+", " ", cleaned).strip(" .")
    return cleaned or "未命名"


def build_target_relpath(
    match: TMDBMatch,
    season: int | None,
    episode: int | None,
    ext: str,
    subdir: str,
) -> str:
    """生成目标相对路径（POSIX 风格）。

    tv:    ``{subdir}/{title} ({year}) {{tmdb-{id}}}/Season {season}/{title}.S{season:02d}E{episode:02d}{ext}``
    movie: ``{subdir}/{title} ({year}) {{tmdb-{id}}}/{title}({year}){ext}``

    year 为 None 时省略年份段；tv 的 season/episode 缺省按 1 处理。
    """
    title = _clean_title(match.title)
    ext_norm = (ext or "").lower()
    if ext_norm and not ext_norm.startswith("."):
        ext_norm = "." + ext_norm
    subdir_norm = str(subdir or "").strip().strip("/")
    year_part = f" ({match.year})" if match.year else ""
    folder = f"{title}{year_part} {{tmdb-{match.id}}}"
    parts = [p for p in (subdir_norm, folder) if p]
    if match.media_type == "tv":
        season_no = int(season) if season is not None else 1
        episode_no = int(episode) if episode is not None else 1
        file_name = f"{title}.S{season_no:02d}E{episode_no:02d}{ext_norm}"
        parts.append(f"Season {season_no}")
        parts.append(file_name)
    else:
        year_file = f"({match.year})" if match.year else ""
        parts.append(f"{title}{year_file}{ext_norm}")
    return "/".join(parts)


def _delete_empty_dirs_up_to(start_dir: Path, root: Path) -> None:
    """自 start_dir 向上删空目录；不删 root 本身、不越出 root。"""
    try:
        root_resolved = root.resolve()
    except OSError:
        return
    current = start_dir
    while True:
        try:
            current_resolved = current.resolve()
        except OSError:
            return
        if current_resolved == root_resolved:
            return
        if not current_resolved.is_relative_to(root_resolved):
            return
        try:
            current.rmdir()  # 只删空目录，非空抛 OSError
        except OSError:
            return
        current = current.parent


def _delete_empty_source_dirs(source: Path, watch_dir: Path) -> None:
    """自源文件所在目录向上删空目录；不删 watch_dir 本身、不越出 watch_dir。"""
    _delete_empty_dirs_up_to(source.parent, watch_dir)


def _strm_relpath(relpath: str) -> str:
    """媒体相对路径 -> 同结构 .strm 相对路径。"""
    return relpath.rsplit(".", 1)[0] + ".strm" if "." in relpath.rsplit("/", 1)[-1] else relpath + ".strm"


def _move_file(source: Path, target: Path) -> None:
    """移动文件；跨设备时退化为复制+删除（与 archive_file 同口径）。"""
    try:
        os.replace(source, target)
    except OSError:
        if not source.exists():
            raise
        shutil.move(str(source), str(target))


def plan_rename_archived_file(
    task: dict,
    history: dict,
    match: TMDBMatch,
    season: int | None,
    episode: int | None,
) -> dict:
    """预览已成功归档文件的重命名计划（只读，不动文件）。

    返回 dict 含 ``status``（ready / unchanged / skipped_conflict / failed）、
    旧/新目标与 STRM 路径、相对路径、分类目录、错误与警告。执行见
    :func:`rename_archived_file`。重命名按任务现有命名规则重算目标路径，
    因此修正标题/TMDB/季集后，媒体文件与 STRM 会一起迁到新位置。
    """
    plan = {
        "status": "failed",
        "old_target_path": str((history or {}).get("target_path") or ""),
        "target_path": "",
        "old_strm_path": str((history or {}).get("strm_path") or ""),
        "strm_path": "",
        "relpath": "",
        "subdir": "",
        "error": "",
        "warnings": [],
    }
    if str((history or {}).get("status") or "").lower() != "success":
        plan["error"] = "只有成功归档的记录可以重命名"
        return plan
    if match is None or not str(match.title or "").strip() or int(match.id or 0) <= 0:
        plan["error"] = "重命名需要有效的标题与 TMDB ID"
        return plan
    if match.media_type not in ("tv", "movie"):
        plan["error"] = "媒体类型只能是 tv 或 movie"
        return plan
    if match.media_type == "tv" and (season is None or episode is None or int(season) < 0 or int(episode) <= 0):
        plan["error"] = "电视剧重命名需要填写季与集"
        return plan

    target_root_raw = str(task.get("target_root") or "")
    if not target_root_raw:
        plan["error"] = "任务未配置 target_root"
        return plan
    target_root = Path(target_root_raw).resolve()

    old_target_raw = str((history or {}).get("target_path") or "")
    if not old_target_raw:
        plan["error"] = "历史记录没有目标路径"
        return plan
    old_target = Path(old_target_raw).resolve()
    plan["old_target_path"] = str(old_target)
    if not old_target.is_relative_to(target_root):
        plan["error"] = "原目标路径不在任务 target_root 内，拒绝重命名"
        return plan
    if not old_target.is_file():
        plan["error"] = "原目标文件不存在，无法重命名"
        return plan

    ext = old_target.suffix.lower()
    subdir = category_for(match, task.get("category_rules"))
    relpath = build_target_relpath(match, season, episode, ext, subdir)
    new_target = (target_root / relpath).resolve()
    if not new_target.is_relative_to(target_root):
        plan["error"] = "新目标路径越界（不在 target_root 内）"
        return plan
    plan["target_path"] = str(new_target)
    plan["relpath"] = relpath
    plan["subdir"] = subdir

    new_strm: Path | None = None
    old_strm: Path | None = None
    strm_root_raw = str(task.get("strm_root") or "")
    if strm_root_raw:
        strm_root = Path(strm_root_raw).resolve()
        new_strm = (strm_root / _strm_relpath(relpath)).resolve()
        if not new_strm.is_relative_to(strm_root):
            plan["error"] = "新 STRM 路径越界（不在 strm_root 内）"
            return plan
        plan["strm_path"] = str(new_strm)

        old_strm_raw = str((history or {}).get("strm_path") or "")
        if old_strm_raw:
            old_strm = Path(old_strm_raw).resolve()
        else:
            try:
                old_rel = old_target.relative_to(target_root).as_posix()
            except ValueError:
                old_rel = ""
            old_strm = (strm_root / _strm_relpath(old_rel)).resolve() if old_rel else None
        if old_strm is not None:
            plan["old_strm_path"] = str(old_strm)
            if not old_strm.is_relative_to(strm_root):
                plan["error"] = "原 STRM 路径不在任务 strm_root 内，拒绝重命名"
                return plan
            if not old_strm.is_file():
                plan["warnings"].append("原 STRM 不存在，执行时将按新路径新建")
    else:
        plan["old_strm_path"] = ""
        plan["strm_path"] = ""

    if new_target != old_target and new_target.exists():
        plan["status"] = "skipped_conflict"
        plan["error"] = "新目标文件已存在，跳过不覆盖"
        return plan
    if new_strm is not None and old_strm is not None and new_strm != old_strm and new_strm.exists():
        plan["status"] = "skipped_conflict"
        plan["error"] = "新 STRM 文件已存在，跳过不覆盖"
        return plan

    strm_needs_rewrite = False
    if new_strm is not None:
        if old_strm is None or not old_strm.is_file():
            strm_needs_rewrite = True
        else:
            try:
                strm_needs_rewrite = old_strm.read_text(encoding="utf-8").strip() != str(new_target)
            except OSError:
                strm_needs_rewrite = True
    if new_target == old_target and (new_strm is None or (new_strm == old_strm and not strm_needs_rewrite)):
        plan["status"] = "unchanged"
        plan["error"] = "新旧路径一致，无需重命名"
        return plan

    plan["status"] = "ready"
    return plan


def rename_archived_file(
    task: dict,
    history: dict,
    match: TMDBMatch,
    season: int | None,
    episode: int | None,
) -> dict:
    """执行已成功归档文件的重命名：移动媒体文件、同步 STRM、清理空目录。

    不写 history（调用方负责回写 title/tmdb_id/season/episode/target_path/
    strm_path/recognition_json）。STRM 写入失败时回滚媒体文件移动。
    """
    plan = plan_rename_archived_file(task, history, match, season, episode)
    if plan["status"] != "ready":
        return plan

    old_target = Path(plan["old_target_path"])
    new_target = Path(plan["target_path"])
    old_strm = Path(plan["old_strm_path"]) if plan.get("old_strm_path") else None
    new_strm = Path(plan["strm_path"]) if plan.get("strm_path") else None
    target_root = Path(str(task.get("target_root") or "")).resolve()
    strm_root = Path(str(task.get("strm_root") or "")).resolve() if task.get("strm_root") else None

    moved_media = False
    created_strm = False
    try:
        if new_target != old_target:
            new_target.parent.mkdir(parents=True, exist_ok=True)
            _move_file(old_target, new_target)
            moved_media = True

        if new_strm is not None:
            new_strm.parent.mkdir(parents=True, exist_ok=True)
            existed_before = new_strm.exists()
            new_strm.write_text(str(new_target), encoding="utf-8")
            created_strm = not existed_before
            if old_strm is not None and old_strm != new_strm and old_strm.is_file():
                old_strm.unlink()

        if moved_media:
            _delete_empty_dirs_up_to(old_target.parent, target_root)
        if strm_root is not None and old_strm is not None and old_strm != new_strm:
            _delete_empty_dirs_up_to(old_strm.parent, strm_root)

        plan["status"] = "success"
        plan["error"] = ""
        return plan
    except Exception as exc:  # noqa: BLE001 - 重命名失败统一回滚并记 failed
        # 回滚：STRM 失败时把媒体文件移回原位，并删掉本次新建的 STRM。
        try:
            if created_strm and new_strm is not None and new_strm.is_file():
                new_strm.unlink()
        except OSError:
            pass
        try:
            if moved_media and new_target.is_file() and not old_target.exists():
                old_target.parent.mkdir(parents=True, exist_ok=True)
                _move_file(new_target, old_target)
        except OSError:
            pass
        plan["status"] = "failed"
        plan["error"] = str(exc)
        return plan


def plan_archive_target(
    task: dict, source_name: str, recognition: Recognition
) -> dict:
    """纯计划计算：识别结果 -> 目标媒体路径与 STRM 路径（不碰文件系统）。

    挂载模式与光鸭 API 模式共用同一计划，保证目标路径一致。返回 ``{"status", "target_path", "strm_path", "relpath",
    "error"}``；status=planned 表示计划可用，unmatched/failed 时
    error 说明原因。路径为逻辑路径（target_root/strm_root 原样拼接，
    不做 resolve——挂载模式在执行时再 resolve 越界校验）。
    """
    result = {"status": "failed", "target_path": "", "strm_path": "",
              "relpath": "", "error": ""}
    match = recognition.match if recognition is not None else None
    if match is None:
        result["status"] = "unmatched"
        result["error"] = (recognition.note if recognition else "") or "未匹配到 TMDB"
        return result
    target_root_raw = str(task.get("target_root") or "").rstrip("/")
    if not target_root_raw:
        result["error"] = "任务未配置 target_root"
        return result
    ext = Path(str(source_name or "")).suffix.lower()
    subdir = category_for(match, task.get("category_rules"))
    relpath = build_target_relpath(
        match, recognition.season, recognition.episode, ext, subdir)
    if relpath.startswith("/") or ".." in Path(relpath).parts:
        result["error"] = "目标路径越界（不在 target_root 内）"
        return result
    result["relpath"] = relpath
    result["target_path"] = f"{target_root_raw}/{relpath}"
    strm_root_raw = str(task.get("strm_root") or "").rstrip("/")
    if strm_root_raw:
        result["strm_path"] = f"{strm_root_raw}/{_strm_relpath(relpath)}"
    result["status"] = "planned"
    return result


def archive_file(
    task: dict, source: Path, recognition: Recognition, db=None
) -> dict:
    """把单个源文件归档到任务目标目录并生成 STRM。

    返回 ``{"status", "target_path", "strm_path", "error"}``；status 取值
    success / skipped_conflict / failed / dry_run / unmatched。
    本函数不写 history（watcher 负责落库），``db`` 参数仅为接口兼容保留。
    """
    result = {"status": "failed", "target_path": "", "strm_path": "", "error": ""}
    source = Path(source)
    plan = plan_archive_target(task, source.name, recognition)
    if plan["status"] != "planned":
        result["status"] = plan["status"]
        result["error"] = plan["error"]
        return result

    target_root = Path(str(task.get("target_root") or "")).resolve()
    target = (target_root / plan["relpath"]).resolve()
    # 越界校验：resolve 后必须位于 target_root 内
    if not target.is_relative_to(target_root):
        result["error"] = "目标路径越界（不在 target_root 内）"
        return result

    strm_target: Path | None = None
    strm_root_raw = str(task.get("strm_root") or "")
    if strm_root_raw:
        strm_root = Path(strm_root_raw).resolve()
        strm_target = (strm_root / _strm_relpath(plan["relpath"])).resolve()
        if not strm_target.is_relative_to(strm_root):
            result["error"] = "STRM 路径越界（不在 strm_root 内）"
            return result

    result["target_path"] = str(target)
    result["strm_path"] = str(strm_target) if strm_target is not None else ""

    # dry_run：只算路径，不动文件、不建目录
    if _truthy(task.get("dry_run"), default=True):
        result["status"] = "dry_run"
        return result

    if target.exists():
        result["status"] = "skipped_conflict"
        result["error"] = "目标文件已存在，跳过不覆盖"
        return result

    try:
        target.parent.mkdir(parents=True, exist_ok=True)
        _move_file(source, target)

        if strm_target is not None:
            strm_target.parent.mkdir(parents=True, exist_ok=True)
            strm_target.write_text(str(target), encoding="utf-8")

        if _truthy(task.get("delete_empty_dir"), default=True):
            watch_dir = Path(str(task.get("watch_dir") or source.parent))
            _delete_empty_source_dirs(source, watch_dir)

        result["status"] = "success"
        result["error"] = ""
        return result
    except Exception as exc:  # noqa: BLE001 - 归档失败统一记 failed
        result["status"] = "failed"
        result["error"] = str(exc)
        return result


async def scan_candidates_api_core(
    task: dict, db: Any, client: Any, prefix: str,
    list_watch_files: Any, settings: Any = None,
) -> tuple[list[dict], dict[str, str]]:
    """API 版候选扫描共享核心：稳定性两遍语义（file_states）。

    光鸭/115 两份实现除 list_watch_files（各自的 watch 列表）外逐字相同，
    合并至此；两模块保留同名薄包装注入各自的 list_watch_files。
    """
    from .db import get_file_state, upsert_file_state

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
