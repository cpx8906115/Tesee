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

from .recognize import Recognition
from .tmdb import TMDBMatch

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


def _delete_empty_source_dirs(source: Path, watch_dir: Path) -> None:
    """自源文件所在目录向上删空目录；不删 watch_dir 本身、不越出 watch_dir。"""
    try:
        watch_resolved = watch_dir.resolve()
    except OSError:
        return
    current = source.parent
    while True:
        try:
            current_resolved = current.resolve()
        except OSError:
            return
        if current_resolved == watch_resolved:
            return
        if not current_resolved.is_relative_to(watch_resolved):
            return
        try:
            current.rmdir()  # 只删空目录，非空抛 OSError
        except OSError:
            return
        current = current.parent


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
    match = recognition.match if recognition is not None else None
    if match is None:
        result["status"] = "unmatched"
        result["error"] = (recognition.note if recognition else "") or "未匹配到 TMDB"
        return result

    target_root_raw = str(task.get("target_root") or "")
    if not target_root_raw:
        result["error"] = "任务未配置 target_root"
        return result

    ext = source.suffix.lower()
    subdir = category_for(match, task.get("category_rules"))
    relpath = build_target_relpath(
        match, recognition.season, recognition.episode, ext, subdir
    )

    target_root = Path(target_root_raw).resolve()
    target = (target_root / relpath).resolve()
    # 越界校验：resolve 后必须位于 target_root 内
    if not target.is_relative_to(target_root):
        result["error"] = "目标路径越界（不在 target_root 内）"
        return result

    strm_target: Path | None = None
    strm_root_raw = str(task.get("strm_root") or "")
    if strm_root_raw:
        strm_root = Path(strm_root_raw).resolve()
        strm_rel = relpath.rsplit(".", 1)[0] + ".strm" if "." in relpath.rsplit("/", 1)[-1] else relpath + ".strm"
        strm_target = (strm_root / strm_rel).resolve()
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
        try:
            os.replace(source, target)
        except OSError:
            # 跨设备（EXDEV）等场景退化为复制+删除
            if not source.exists():
                raise
            shutil.move(str(source), str(target))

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
