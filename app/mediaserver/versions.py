"""双源同集多版本分组：分组键、主版本选择、来源标签。

同一集/同一电影在 115 与光鸭双源各有一条 ms_items 行时，接口层
按组只输出一个主条目，MediaSources 含全部版本（Emby 多版本
语义）。本模块只做纯函数判定，不查库：

- 分组键：episode 按 (剧集祖先 id, season_no, episode_no)；
  movie 按 (library_id, tmdb_id)，无 tmdb 时按
  (library_id, 规范化文件 stem)；series/season/person 不分组。
- 主版本：有真实媒体流且分辨率高者优先，其次有海报者，再次
  id 小者（有播放路径者优先于无路径者）。
- 来源标签：路径含光鸭 -> 「光鸭」，含 115 -> 「115」，其余
  按分辨率/容器兜底，供 MediaSource Name 区分版本。
"""

from __future__ import annotations

import re
from pathlib import Path
from typing import Any

from .media_streams import parse_filename_streams
from functools import lru_cache
from ..settings_util import to_int

_EXTS = (
    ".strm", ".mkv", ".mp4", ".avi", ".mov", ".wmv", ".m4v", ".ts",
    ".webm", ".iso", ".flv", ".rmvb", ".mpg", ".mpeg",
)


def _to_int(value: Any) -> int:
    return to_int(value, 0, exact_int=True)


@lru_cache(maxsize=16384)
def _stem_from_raw(raw: str) -> str:
    name = Path(raw.split("?")[0]).name
    lowered = name.lower()
    changed = True
    while changed:
        changed = False
        for ext in _EXTS:
            if lowered.endswith(ext):
                lowered = lowered[: -len(ext)]
                changed = True
                break
    stem = re.sub(r"[._\-]+", " ", lowered)
    stem = re.sub(r"\s+", " ", stem).strip()
    return stem


def normalized_stem(row: dict) -> str:
    """文件 stem 规范化：去扩展名（含 .strm 双层）、小写、分隔符归一。

    按原始路径缓存：分组冷建对上万行逐行算 stem 时重复
    路径直接命中缓存。
    """
    return _stem_from_raw(
        str(row.get("source_path") or row.get("path") or ""))


def episode_series_id(row: dict) -> int:
    """单集的剧集祖先 id（优先查询附带的 series_id，其次父级链字段）。"""
    series_id = _to_int(row.get("series_id"))
    if series_id:
        return series_id
    parent_id = _to_int(row.get("parent_id"))
    return parent_id


def group_key(row: dict) -> tuple | None:
    """条目多版本分组键；None 表示不分组（单条自成一组）。"""
    item_type = str(row.get("type") or "")
    manual = str(row.get("manual_group_key") or "").strip()
    if manual and item_type in ("movie", "episode"):
        return ("manual", _to_int(row.get("library_id")), manual)
    if item_type == "episode":
        episode_no = row.get("episode_no")
        if episode_no is None or _to_int(episode_no) < 1:
            return None  # 无集号/特别篇 0 号不合并，避免误并不同集
        series_id = episode_series_id(row)
        if not series_id:
            return None
        season_no = row.get("season_no")
        if season_no is None:
            season_no = row.get("season_no_fb")
        return ("ep", series_id, _to_int(season_no), _to_int(episode_no))
    if item_type == "movie":
        library_id = _to_int(row.get("library_id"))
        tmdb_id = _to_int(row.get("tmdb_id"))
        if tmdb_id > 0:
            return ("mv", library_id, tmdb_id)
        stem = normalized_stem(row)
        if not stem:
            return None
        return ("mv-stem", library_id, stem)
    return None


def _real_streams(media_info: dict | None) -> list[dict]:
    streams = (media_info or {}).get("streams") or []
    return [s for s in streams if isinstance(s, dict)]


def _pixels(streams: list[dict]) -> int:
    best = 0
    for stream in streams:
        if str(stream.get("Type") or "") != "Video":
            continue
        pixels = _to_int(stream.get("Width")) * _to_int(stream.get("Height"))
        best = max(best, pixels)
    return best


def version_score(
    row: dict, media_info: dict | None = None,
    score: tuple[int, int] | None = None,
) -> tuple:
    """主版本评分（越大越优先）：真实流 > 分辨率 > 海报 > 有路径 > id 小。

    score 为预计算的 (有真实流, 最大像素)（db 层 SQL 算得），
    给定时不再解析 media_info 流数组；两者皆无时按无真实流。
    """
    if score is not None:
        has_real = 1 if score[0] else 0
        pixels = _to_int(score[1])
    else:
        real = _real_streams(media_info)
        has_real = 1 if real else 0
        pixels = _pixels(real)
    if not pixels:
        pixels = _pixels(parse_filename_streams(row))
    has_poster = 1 if str(row.get("poster_path") or "") else 0
    has_path = 1 if (row.get("path") or row.get("source_path")) else 0
    # 手动指定主版本压过自动评分
    primary = 1 if _to_int(row.get("primary_version")) else 0
    return (primary, has_real, pixels, has_poster, has_path,
            -_to_int(row.get("id")))


def order_versions(
    members: list[dict], media_map: dict[int, dict] | None = None,
    scores: dict[int, tuple[int, int]] | None = None,
) -> list[dict]:
    """版本排序：主版本在前，其余按评分降序。"""
    media_map = media_map or {}
    scores = scores or {}
    return sorted(
        members,
        key=lambda r: version_score(
            r, media_map.get(_to_int(r.get("id"))),
            scores.get(_to_int(r.get("id")))),
        reverse=True)


def _resolution_label(row: dict, media_info: dict | None) -> str:
    streams = _real_streams(media_info) or parse_filename_streams(row)
    for stream in streams:
        if str(stream.get("Type") or "") != "Video":
            continue
        title = str(stream.get("DisplayTitle") or "").strip()
        if title:
            return title.split()[0]
        height = _to_int(stream.get("Height"))
        width = _to_int(stream.get("Width"))
        if width >= 3800 or height >= 2100:
            return "4K"
        if height:
            return f"{height}p"
    return ""


def source_label(row: dict, media_info: dict | None = None) -> str:
    """版本来源标签：光鸭 / 115 / 分辨率兜底。"""
    text = " ".join(
        str(row.get(key) or "") for key in ("source_path", "path"))
    if "光鸭" in text or "guangya" in text.lower():
        base = "光鸭"
    elif "115" in text:
        base = "115"
    else:
        base = ""
    res = _resolution_label(row, media_info)
    if base and res:
        return f"{base} {res}"
    return base or res or "版本"


def version_name(
    row: dict, media_info: dict | None = None,
    multi: bool = False,
) -> str:
    """MediaSource Name：多版本时带来源区分，单版本保持条目名。"""
    name = str(row.get("name") or "")
    if not multi:
        return name
    label = source_label(row, media_info)
    return f"{name} · {label}" if name else label
