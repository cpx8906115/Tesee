"""元数据主权（第 2 批）：字段锁定、本地 NFO/图片优先、NFO 原子
写回、待确认判定。

- 字段锁定：``ms_items.locked_fields_json`` 存锁定字段名数组，
  db 层 upsert 时跳过锁定字段（扫描/TMDB/NFO 都不能覆盖），
  条目编辑端点以 ``_bypass_locks`` 显式绕过。
- NFO：Kodi/Emby 风格 XML（movie/tvshow/episodedetails）。
  读取只认本地文件；写回原子化（同目录临时文件 + fsync +
  os.replace），云盘根不回写原目录，只写镜像目录
  ``<data_dir>/metadata/library/<库>/<相对路径>.nfo``。
- 本地图片：poster/folder/cover/fanart/backdrop 及
  ``<stem>-poster`` 等命名，扫描时复制进 media-images/local/
  缓存（文件名含大小+mtime 指纹，变更自动换名），优先级
  高于 TMDB 图片。
- 待确认：置信度 < 0.8 或（存量无分数且无 tmdb/无海报）
  且未人工确认的 movie/series 条目。
"""

from __future__ import annotations

import hashlib
import json
import logging
import os
import re
import shutil
import tempfile
import xml.etree.ElementTree as ET
from pathlib import Path
from typing import Any
from xml.sax.saxutils import escape

logger = logging.getLogger("mymedia.mediaserver.metadata")

LOCKABLE_FIELDS = (
    "name", "year", "overview", "poster_path", "backdrop_path",
    "logo_path", "thumb_path",
    "genres", "tmdb_id", "community_rating", "official_rating",
    "runtime_ticks",
)
# 锁定名 -> ms_items 列名（genres 落 genres_json）
LOCK_COLUMN = {f: ("genres_json" if f == "genres" else f)
               for f in LOCKABLE_FIELDS}

IMAGE_EXTS = {".jpg", ".jpeg", ".png", ".webp"}
POSTER_NAMES = ("poster", "folder", "cover", "movie")
BACKDROP_NAMES = ("fanart", "backdrop", "background", "art")
LOGO_NAMES = ("logo", "clearlogo")
THUMB_NAMES = ("thumb", "landscape")
#: 本地图片类型 -> 通用文件名（不含扩展名）；primary/poster 同义。
LOCAL_IMAGE_NAMES = {
    "primary": POSTER_NAMES,
    "poster": POSTER_NAMES,
    "backdrop": BACKDROP_NAMES,
    "logo": LOGO_NAMES,
    "thumb": THUMB_NAMES,
}
#: 图像策略类型 -> ms_items 列名。
IMAGE_POLICY_FIELDS = {
    "primary": "poster_path",
    "backdrop": "backdrop_path",
    "logo": "logo_path",
    "thumb": "thumb_path",
}
IMAGE_POLICY_TYPES = tuple(IMAGE_POLICY_FIELDS)
IMAGE_POLICY_SOURCES = ("local", "tmdb", "both")

PENDING_THRESHOLD = 0.8


def default_image_policy() -> dict[str, dict[str, Any]]:
    """按库图像策略默认值：四类全开、来源 both（本地优先，TMDB 兜底）。

    结构（落库 ``ms_libraries.image_policy_json``）::

        {"primary": {"enabled": true, "source": "both"},
         "backdrop": {"enabled": true, "source": "both"},
         "logo": {"enabled": true, "source": "both"},
         "thumb": {"enabled": true, "source": "both"}}
    """
    return {kind: {"enabled": True, "source": "both"}
            for kind in IMAGE_POLICY_TYPES}


def _policy_bool(value: Any, default: bool = True) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return bool(value)
    if isinstance(value, str):
        lowered = value.strip().lower()
        if lowered in ("1", "true", "yes", "on"):
            return True
        if lowered in ("0", "false", "no", "off", ""):
            return False
    return default


def normalize_image_policy(raw: Any) -> dict[str, dict[str, Any]]:
    """图像策略归一化：dict / JSON 字符串 / None -> 完整四类策略。

    每类可写 ``{"enabled": bool, "source": "local|tmdb|both"}``，
    也接受简写：布尔（开关，来源 both）、来源字符串、或
    ``{"enabled": ...}`` / ``{"source": ...}`` 缺省补默认。
    未知类型/来源忽略并回落默认，永不抛错（旧库空串即全默认）。
    """
    data: Any = raw
    if isinstance(raw, str):
        text = raw.strip()
        if not text:
            data = {}
        else:
            try:
                data = json.loads(text)
            except (TypeError, ValueError):
                data = {}
    if not isinstance(data, dict):
        data = {}
    policy = default_image_policy()
    for kind in IMAGE_POLICY_TYPES:
        entry = data.get(kind)
        if entry is None and kind == "primary":
            entry = data.get("poster")
        if entry is None:
            continue
        if isinstance(entry, bool):
            policy[kind] = {"enabled": entry, "source": "both"}
        elif isinstance(entry, str):
            source = entry.strip().lower()
            if source in IMAGE_POLICY_SOURCES:
                policy[kind] = {"enabled": True, "source": source}
            elif source in ("off", "none", "disabled", "false", "0"):
                policy[kind] = {"enabled": False, "source": "both"}
        elif isinstance(entry, dict):
            source = str(entry.get("source") or "both").strip().lower()
            if source not in IMAGE_POLICY_SOURCES:
                source = "both"
            policy[kind] = {
                "enabled": _policy_bool(entry.get("enabled", True)),
                "source": source,
            }
    return policy


def image_policy_allows(policy: Any, image_type: str,
                        source: str = "") -> bool:
    """策略是否允许抓取某类图片（source 给定时再判来源）。

    ``enabled=False`` 一律不抓/不更新；source=both 两来源都可，
    local 只认本地图、tmdb 只认 TMDB 图。
    """
    normalized = normalize_image_policy(policy)
    kind = "primary" if str(image_type).lower() == "poster" \
        else str(image_type).lower()
    entry = normalized.get(kind)
    if entry is None or not entry.get("enabled"):
        return False
    if not source:
        return True
    allowed = str(entry.get("source") or "both")
    return allowed == "both" or allowed == str(source).lower()


def parse_locked(raw: Any) -> list[str]:
    if isinstance(raw, (list, tuple)):
        values = [str(v) for v in raw]
    else:
        try:
            parsed = json.loads(str(raw or "[]"))
        except (TypeError, ValueError):
            return []
        values = [str(v) for v in parsed] if isinstance(parsed, list) else []
    return [v for v in dict.fromkeys(values) if v in LOCKABLE_FIELDS]


def locked_columns(raw: Any) -> set[str]:
    return {LOCK_COLUMN[f] for f in parse_locked(raw)}


# ---------------------------------------------------------------- NFO 读取

def _text(root: ET.Element, *tags: str) -> str:
    for tag in tags:
        el = root.find(tag)
        if el is not None and (el.text or "").strip():
            return (el.text or "").strip()
    return ""


def parse_nfo(path: str | Path) -> dict | None:
    """解析 NFO 文件为条目字段 dict；失败/不存在返回 None。

    只提取白名单字段，XML 实体/外部引用不解析（ElementTree
    默认不展开外部实体），文件大小上限 2MB 防异常文件拖慢扫描。
    """
    p = Path(path)
    try:
        if not p.is_file() or p.stat().st_size > 2 * 1024 * 1024:
            return None
        root = ET.fromstring(p.read_bytes())
    except Exception:
        logger.debug("NFO 解析失败 %s", p, exc_info=True)
        return None
    out: dict[str, Any] = {}
    title = _text(root, "title")
    if title:
        out["name"] = title
    year_raw = _text(root, "year", "premiered", "aired", "releasedate")
    m = re.match(r"(\d{4})", year_raw)
    if m:
        out["year"] = int(m.group(1))
    overview = _text(root, "plot", "outline")
    if overview:
        out["overview"] = overview
    genres = [((el.text or "").strip()) for el in root.findall("genre")]
    genres = [g for g in genres if g]
    if genres:
        out["genres"] = genres
    rating = _text(root, "rating")
    if not rating:
        el = root.find("ratings/rating/value")
        rating = (el.text or "").strip() if el is not None else ""
    try:
        if rating:
            out["community_rating"] = float(rating)
    except ValueError:
        pass
    mpaa = _text(root, "mpaa", "certification")
    if mpaa:
        out["official_rating"] = mpaa
    runtime = _text(root, "runtime")
    try:
        if runtime and int(float(runtime)) > 0:
            out["runtime_ticks"] = int(float(runtime)) * 60 * 10_000_000
    except ValueError:
        pass
    tmdb_id = None
    for el in root.findall("uniqueid"):
        if str(el.get("type") or "").lower() == "tmdb" \
                and (el.text or "").strip().isdigit():
            tmdb_id = int((el.text or "").strip())
    if tmdb_id is None:
        raw = _text(root, "tmdbid", "tmdb_id")
        if raw.isdigit():
            tmdb_id = int(raw)
    if tmdb_id:
        out["tmdb_id"] = tmdb_id
    season = _text(root, "season")
    episode = _text(root, "episode")
    if season.isdigit():
        out["season_no"] = int(season)
    if episode.isdigit():
        out["episode_no"] = int(episode)
    return out or None


def find_nfo(media_path: str, dir_files: list[str],
             kind: str) -> str:
    """在同目录文件清单中找条目对应 NFO。

    kind=movie/episode：``<stem>.nfo`` 优先，movie 再退
    ``movie.nfo``；kind=series：``tvshow.nfo``；kind=season：
    ``season.nfo``。
    """
    by_name = {Path(f).name.lower(): f for f in dir_files}
    stem = Path(media_path).stem.lower()
    candidates: list[str] = []
    if kind in ("movie", "episode"):
        candidates.append(f"{stem}.nfo")
    if kind == "movie":
        candidates.append("movie.nfo")
    elif kind == "series":
        candidates.append("tvshow.nfo")
    elif kind == "season":
        candidates.append("season.nfo")
    for name in candidates:
        if name in by_name:
            return by_name[name]
    return ""


def find_local_image(media_path: str, dir_files: list[str],
                     image_type: str, *, stem_only: bool = False) -> str:
    """同目录本地图片：<stem>-poster/<stem>.poster 优先于通用名。

    image_type 取 primary/poster、backdrop、logo、thumb；通用名
    分别为 poster/folder/cover、fanart/backdrop、logo/clearlogo、
    thumb/landscape。stem_only 时只认 <stem>-<名>/<stem>.<名>
    （单集/家庭视频，避免同目录通用图串到每个文件）。
    """
    names = LOCAL_IMAGE_NAMES.get(
        str(image_type or "").lower(), POSTER_NAMES)
    stem = Path(media_path).stem.lower()
    # xxx.mkv.strm 的本地图按 xxx-thumb.jpg 命名：剥掉双层视频扩展名
    for _ in range(2):
        suffix = Path(stem).suffix.lower()
        if suffix in (".strm", ".mp4", ".mkv", ".avi", ".mov", ".wmv",
                      ".m4v", ".ts", ".webm"):
            stem = stem[: -len(suffix)]
        else:
            break
    by_stem: dict[str, str] = {}
    for f in dir_files:
        p = Path(f)
        if p.suffix.lower() in IMAGE_EXTS:
            by_stem.setdefault(p.stem.lower(), f)
    candidates = [f"{stem}-{n}" for n in names] + \
        [f"{stem}.{n}" for n in names]
    if str(image_type or "").lower() in ("poster", "primary", "thumb"):
        candidates.append(stem)
    if not stem_only:
        candidates += list(names)
    for name in candidates:
        if name in by_stem:
            return by_stem[name]
    return ""


def cache_local_image(src: str, images_dir: Path) -> str:
    """把本地图片复制进 media-images/local/ 缓存，返回相对路径。

    文件名含源路径哈希+大小+mtime 指纹：源变更自动换名，
    未变更命中已有缓存不重复复制；写入原子化（临时+replace）。
    """
    p = Path(src)
    try:
        stat = p.stat()
    except OSError:
        return ""
    fingerprint = hashlib.sha1(
        f"{p}|{stat.st_size}|{int(stat.st_mtime)}".encode()).hexdigest()[:16]
    ext = p.suffix.lower() if p.suffix.lower() in IMAGE_EXTS else ".jpg"
    rel = f"media-images/local/{fingerprint}{ext}"
    dest = Path(images_dir).parent / rel
    if dest.is_file() and dest.stat().st_size == stat.st_size:
        return rel
    try:
        dest.parent.mkdir(parents=True, exist_ok=True)
        fd, tmp = tempfile.mkstemp(dir=str(dest.parent), suffix=".tmp")
        os.close(fd)
        try:
            shutil.copyfile(p, tmp)
            os.replace(tmp, dest)
        except BaseException:
            try:
                os.unlink(tmp)
            except OSError:
                pass
            raise
    except OSError:
        logger.debug("本地图片缓存失败 %s", src, exc_info=True)
        return ""
    return rel


# ---------------------------------------------------------------- NFO 写回

_ROOT_TAGS = {"movie": "movie", "series": "tvshow",
              "season": "season", "episode": "episodedetails"}


def build_nfo(item: dict, genres: list[str] | None = None) -> str:
    """条目 -> NFO XML 文本（Kodi/Emby 可读子集）。"""
    root_tag = _ROOT_TAGS.get(str(item.get("type") or "movie"), "movie")
    lines = ['<?xml version="1.0" encoding="UTF-8" standalone="yes"?>',
             f"<{root_tag}>"]

    def add(tag: str, value: Any) -> None:
        if value not in (None, ""):
            lines.append(f"  <{tag}>{escape(str(value))}</{tag}>")

    add("title", item.get("name"))
    add("year", item.get("year"))
    add("plot", item.get("overview"))
    if item.get("community_rating") is not None:
        add("rating", item.get("community_rating"))
    add("mpaa", item.get("official_rating"))
    ticks = int(item.get("runtime_ticks") or 0)
    if ticks:
        add("runtime", ticks // (60 * 10_000_000))
    for genre in genres or []:
        add("genre", genre)
    if item.get("season_no") is not None:
        add("season", item.get("season_no"))
    if item.get("episode_no") is not None:
        add("episode", item.get("episode_no"))
    if item.get("tmdb_id"):
        lines.append(
            f'  <uniqueid type="tmdb" default="true">'
            f'{int(item["tmdb_id"])}</uniqueid>')
    lines.append(f"</{root_tag}>")
    return "\n".join(lines) + "\n"


def atomic_write_text(path: Path, text: str) -> None:
    """同目录临时文件 + fsync + os.replace 原子写。"""
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(
        dir=str(path.parent), prefix=path.name + ".", suffix=".tmp")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def nfo_target(item: dict, library: dict, data_dir: str | Path,
               *, mirror_only: bool = False) -> tuple[Path, bool]:
    """NFO 写回目标：本地根写回媒体目录，云盘根写镜像目录。

    返回 (路径, 是否镜像)。判定：条目 path 位于某个存在的
    本地根目录下且父目录可写 -> 原地写回（movie/episode 用
    <stem>.nfo，series 用 tvshow.nfo，season 用 season.nfo）；
    否则镜像到 <data_dir>/metadata/library/<库名>/<相对路径>.nfo，
    绝不回写云盘原目录。
    """
    from ..db import Database

    item_path = Path(str(item.get("path") or ""))
    item_type = str(item.get("type") or "movie")
    if item_type == "series":
        nfo_name = "tvshow.nfo"
        local_dir = item_path
    elif item_type == "season":
        nfo_name = "season.nfo"
        local_dir = item_path
    else:
        nfo_name = item_path.stem + ".nfo"
        local_dir = item_path.parent
    roots = Database.ms_library_roots(library)
    if not mirror_only:
        for root in roots:
            root_path = Path(root)
            try:
                item_path.resolve().relative_to(root_path.resolve())
            except (ValueError, OSError):
                continue
            if root_path.is_dir() and local_dir.is_dir() \
                    and os.access(local_dir, os.W_OK):
                return local_dir / nfo_name, False
    # 镜像：相对路径按最长匹配根计算，剥离云盘逻辑前缀中的 .. 等
    rel_parts: tuple[str, ...] = (item_path.name,)
    for root in sorted(roots, key=len, reverse=True):
        try:
            rel_parts = item_path.relative_to(Path(root)).parts
            break
        except ValueError:
            continue
    safe = [p for p in rel_parts if p not in ("", ".", "..")]
    lib_name = re.sub(r"[^\w\- ]+", "_",
                      str(library.get("name") or library.get("id") or "lib"))
    mirror_dir = Path(data_dir) / "metadata" / "library" / lib_name
    if item_type in ("series", "season"):
        return mirror_dir.joinpath(*safe, nfo_name), True
    parent_parts = safe[:-1]
    return mirror_dir.joinpath(*parent_parts, nfo_name), True


def write_item_nfo(item: dict, library: dict, data_dir: str | Path,
                   *, mirror_only: bool = False) -> dict:
    """写回单个条目 NFO，返回 {path, mirror}。"""
    genres_raw = item.get("genres_json") or item.get("genres") or []
    if isinstance(genres_raw, str):
        try:
            genres = json.loads(genres_raw)
        except ValueError:
            genres = []
    else:
        genres = list(genres_raw)
    target, mirror = nfo_target(
        item, library, data_dir, mirror_only=mirror_only)
    atomic_write_text(target, build_nfo(
        item, [str(g) for g in genres if str(g)]))
    return {"path": str(target), "mirror": mirror}


# ---------------------------------------------------------------- 待确认

def pending_reason(item: dict) -> str:
    """待确认原因（空串=不待确认）。

    已人工确认（match_confirmed）永不待确认；置信度 <0.8
    待确认；存量无分数时用启发式：无 tmdb 或无海报。
    仅 movie/series 入队（季/集随剧确认）。
    """
    if str(item.get("type") or "") not in ("movie", "series"):
        return ""
    if int(item.get("match_confirmed") or 0):
        return ""
    score = item.get("match_confidence")
    if score is not None:
        try:
            if float(score) < PENDING_THRESHOLD:
                return f"置信度 {float(score):.2f}"
            return ""
        except (TypeError, ValueError):
            pass
    reasons = []
    if not item.get("tmdb_id"):
        reasons.append("无 TMDB 匹配")
    if not str(item.get("poster_path") or ""):
        reasons.append("无海报")
    return "、".join(reasons)
