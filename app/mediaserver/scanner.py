"""媒体库扫描器：递归扫描 STRM/本地视频，解析文件名与 TMDB 元数据，
构建 movie / series->season->episode 条目并增量落库。

- 文件类型：.strm + mp4/mkv/avi/mov/wmv/m4v/ts/webm。
- ``{tmdb-id}`` 目录/文件标记经 extract_tmdb_hint 提取；SxxExx、年份、
  标题经 parse_filename 解析；季目录名（Season 1 / S01 / 第1季）补季号。
- movies 库建 movie 条目；tvshows 库按剧集文件夹建层级；mixed 按是否
  有季集信息判断。元数据优先按 tmdb_id 抓详情，无则按标题+年份搜索
  匹配，无命中用文件名兜底。
- 图片缓存到 ``data_dir/media-images/``（海报 w500、背景 w1280），
  已有文件不重复下载；STRM 读 source_path 存入，本地文件 source=自身。
- 同目录同名外挂字幕（.srt/.ass/.ssa/.vtt 及语言后缀变体）关联落库。
- 增量：seen_paths 比对删除已消失条目（级联删 playstate/字幕）；
  批量事务 upsert（无变化行不写库），扫描串行小批量让出事件循环，
  避免打爆云盘挂载。单库互斥由 runtime 负责。
"""

from __future__ import annotations

import asyncio
import logging
import os
import re
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from ..db import Database
from ..parser import ParsedMedia, extract_tmdb_hint, parse_filename
from ..redia.strm import read_strm_source
from .tmdb_meta import (
    MediaMeta,
    SeasonMeta,
    fetch_poster_backdrop,
    store_people,
    wrap_meta_client,
)

logger = logging.getLogger("mymedia.mediaserver.scanner")

VIDEO_EXTS = {".strm", ".mp4", ".mkv", ".avi", ".mov", ".wmv", ".m4v",
              ".ts", ".webm"}
SUBTITLE_EXTS = {".srt", ".ass", ".ssa", ".vtt"}
TICKS_PER_SECOND = 10_000_000

_SEASON_DIR_RE = re.compile(
    r"^(?:season\s*(\d{1,3})|s(\d{1,3})|第\s*(\d{1,3})\s*季)$", re.IGNORECASE)
_LANG_MAP = {
    "zh": "chi", "chs": "chi", "sc": "chi", "cn": "chi", "chi": "chi",
    "zho": "chi", "zh-cn": "chi", "zh-hans": "chi", "简体": "chi",
    "cht": "chi", "tc": "chi", "tw": "chi", "hk": "chi", "zh-tw": "chi",
    "zh-hant": "chi", "繁体": "chi",
    "en": "eng", "eng": "eng", "english": "eng",
    "ja": "jpn", "jp": "jpn", "jpn": "jpn",
    "ko": "kor", "kr": "kor", "kor": "kor",
    "fr": "fra", "de": "deu", "es": "spa", "ru": "rus",
}


def season_from_dirname(name: str) -> int | None:
    m = _SEASON_DIR_RE.match(str(name or "").strip())
    if not m:
        return None
    for group in m.groups():
        if group:
            return int(group)
    return None


def subtitle_language(suffix: str) -> str:
    """字幕文件语言后缀 -> Emby Language 代码（未知后缀原样小写保留）。"""
    key = str(suffix or "").strip().lower().strip(".-_ ")
    if not key:
        return ""
    return _LANG_MAP.get(key, key[:10])


def find_subtitles(video_path: str, dir_subtitles: list[str]) -> list[dict]:
    """在同目录字幕清单中找与视频同名的字幕（含语言后缀变体）。"""
    video = Path(video_path)
    stem = video.stem
    found: list[dict] = []
    for sub_path in dir_subtitles:
        sub = Path(sub_path)
        if sub.suffix.lower() not in SUBTITLE_EXTS:
            continue
        sub_stem = sub.stem
        language = ""
        if sub_stem == stem:
            pass
        elif sub_stem.startswith(stem + "."):
            language = subtitle_language(sub_stem[len(stem) + 1:])
        elif sub_stem.startswith(stem + "-") or sub_stem.startswith(stem + "_"):
            language = subtitle_language(sub_stem[len(stem) + 1:])
        else:
            continue
        found.append({
            "path": str(sub),
            "language": language,
            "codec": sub.suffix.lower().lstrip("."),
        })
    found.sort(key=lambda s: (s["language"], s["path"]))
    return found


@dataclass
class _FileInfo:
    path: str
    parsed: ParsedMedia
    hint: dict | None
    season_no: int | None = None
    episode_no: int | None = None


@dataclass
class _SeasonGroup:
    season_no: int
    dir_path: str = ""
    dir_paths: list[str] = field(default_factory=list)
    files: list[_FileInfo] = field(default_factory=list)


@dataclass
class _SeriesGroup:
    key: str
    title: str
    year: int | None = None
    hint: dict | None = None
    dir_path: str = ""
    dir_paths: list[str] = field(default_factory=list)
    seasons: dict[int, _SeasonGroup] = field(default_factory=dict)


def _normalize_series_title(title: str) -> str:
    """剧名规范化（跨根合并键）：去空白/标点并 casefold。"""
    text = re.sub(r"[\s\-_·・:：,，.。!！?？'\"()（）\[\]【】]+", "",
                  str(title or ""))
    return text.casefold()


def _series_merge_key(hint: dict | None, title: str,
                      year: int | None) -> str:
    """跨根合并键：优先 tmdb_id，否则规范化剧名+年份。"""
    if hint and hint.get("tmdb_id"):
        return f"tmdb:{int(hint['tmdb_id'])}"
    return f"title:{_normalize_series_title(title)}|{int(year or 0)}"


class _MetaCache:
    """单次扫描内的元数据缓存：同剧/同季只抓一次详情。"""

    def __init__(self, client: Any) -> None:
        self.client = wrap_meta_client(client)
        self._by_id: dict[tuple[str, int], MediaMeta | None] = {}
        self._by_search: dict[tuple[str, str, int | None], MediaMeta | None] = {}
        self._seasons: dict[tuple[int, int], SeasonMeta | None] = {}

    async def movie(self, hint: dict | None, parsed: ParsedMedia) -> MediaMeta | None:
        if self.client is None:
            return None
        if hint and hint.get("tmdb_id"):
            tmdb_id = int(hint["tmdb_id"])
            key = ("movie", tmdb_id)
            if key not in self._by_id:
                self._by_id[key] = await self.client.movie_meta(tmdb_id)
            return self._by_id[key]
        key = ("movie", parsed.title, parsed.year)
        if key not in self._by_search:
            self._by_search[key] = await self.client.search_movie_meta(
                parsed.title, parsed.year, parsed)
        return self._by_search[key]

    async def series(self, hint: dict | None, title: str,
                     year: int | None) -> MediaMeta | None:
        if self.client is None:
            return None
        if hint and hint.get("tmdb_id"):
            tmdb_id = int(hint["tmdb_id"])
            key = ("tv", tmdb_id)
            if key not in self._by_id:
                self._by_id[key] = await self.client.tv_meta(tmdb_id)
            return self._by_id[key]
        key = ("tv", title, year)
        if key not in self._by_search:
            parsed = ParsedMedia(title=title, year=year, media_type_hint="tv")
            self._by_search[key] = await self.client.search_tv_meta(
                title, year, parsed)
        return self._by_search[key]

    async def season(self, meta: MediaMeta | None,
                     season_no: int) -> SeasonMeta | None:
        if meta is None:
            return None
        base = meta.seasons.get(season_no)
        if self.client is None:
            return base
        key = (meta.tmdb_id, season_no)
        if key not in self._seasons:
            detail = await self.client.season_meta(meta.tmdb_id, season_no)
            if detail is not None:
                if base is not None:
                    detail.name = detail.name or base.name
                    detail.overview = detail.overview or base.overview
                    detail.poster_path = detail.poster_path or base.poster_path
                self._seasons[key] = detail
            else:
                self._seasons[key] = base
        return self._seasons[key]


def _walk_library(root: Path) -> tuple[list[str], dict[str, list[str]]]:
    """递归收集媒体文件与按目录索引的字幕文件（路径均已排序）。"""
    media_files: list[str] = []
    subtitles: dict[str, list[str]] = {}
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(
            d for d in dirnames if not d.startswith("."))
        for name in sorted(filenames):
            if name.startswith("."):
                continue
            ext = Path(name).suffix.lower()
            full = str(Path(dirpath) / name)
            if ext in VIDEO_EXTS:
                media_files.append(full)
            elif ext in SUBTITLE_EXTS:
                subtitles.setdefault(dirpath, []).append(full)
    media_files.sort()
    return media_files, subtitles


def _group_files(
    library: dict, media_files: list[str],
    file_roots: dict[str, str] | None = None,
) -> tuple[list[_FileInfo], dict[str, _SeriesGroup]]:
    """把文件分成电影列表与剧集分组（按库类型与季集信息）。

    多根库：相对路径按文件所属根计算；剧集分组键用 tmdb/规范化
    剧名（跨根同剧合并为同一剧，与导入合并口径一致），各根的
    剧/季目录路径都记录在 dir_paths 中供规范路径选择。
    """
    lib_type = str(library.get("lib_type") or "mixed").lower()
    roots = Database.ms_library_roots(library)
    fallback_root = Path(roots[0]) if roots else Path(
        str(library.get("path") or ""))
    file_roots = file_roots or {}
    movies: list[_FileInfo] = []
    series_groups: dict[str, _SeriesGroup] = {}
    for full_path in media_files:
        path = Path(full_path)
        parsed = parse_filename(path.name)
        hint = extract_tmdb_hint(full_path)
        lib_root = Path(file_roots.get(full_path) or fallback_root)
        try:
            rel_parts = path.relative_to(lib_root).parts
        except ValueError:
            rel_parts = (path.name,)
        season_dir_no: int | None = None
        season_dir_path = ""
        for idx, part in enumerate(rel_parts[:-1]):
            found = season_from_dirname(part)
            if found is not None:
                season_dir_no = found
                season_dir_path = str(lib_root.joinpath(*rel_parts[:idx + 1]))
        is_episode = parsed.episode is not None or season_dir_no is not None
        if lib_type == "movies":
            is_episode = False
        elif lib_type == "tvshows":
            is_episode = True
        info = _FileInfo(path=full_path, parsed=parsed, hint=hint)
        if not is_episode:
            movies.append(info)
            continue
        info.season_no = (
            parsed.season or season_dir_no
            or (hint.get("season") if hint else None) or 1)
        info.episode_no = parsed.episode
        if len(rel_parts) >= 2:
            series_dir_name = rel_parts[0]
            series_dir_path = str(lib_root / series_dir_name)
            series_parsed = parse_filename(series_dir_name)
            series_title = series_parsed.title or parsed.title
            series_year = series_parsed.year or parsed.year
            series_hint = extract_tmdb_hint(series_dir_path) or hint
        else:
            series_dir_path = ""
            series_title = parsed.title
            series_year = parsed.year
            series_hint = hint
        key = _series_merge_key(series_hint, series_title, series_year)
        group = series_groups.get(key)
        if group is None:
            group = _SeriesGroup(
                key=key, title=series_title, year=series_year,
                hint=series_hint, dir_path=series_dir_path)
            series_groups[key] = group
        if series_dir_path and series_dir_path not in group.dir_paths:
            group.dir_paths.append(series_dir_path)
        if not group.dir_path and series_dir_path:
            group.dir_path = series_dir_path
        if group.hint is None and series_hint is not None:
            group.hint = series_hint
        if group.year is None and series_year is not None:
            group.year = series_year
        season = group.seasons.get(int(info.season_no))
        if season is None:
            season = _SeasonGroup(
                season_no=int(info.season_no), dir_path=season_dir_path)
            group.seasons[int(info.season_no)] = season
        if season_dir_path and season_dir_path not in season.dir_paths:
            season.dir_paths.append(season_dir_path)
        if not season.dir_path and season_dir_path:
            season.dir_path = season_dir_path
        season.files.append(info)
    # 无年份组并入同名有年份组（跨根一侧缺年份时仍合并）
    for key in list(series_groups):
        group = series_groups[key]
        if not key.startswith("title:") or group.year:
            continue
        candidates = [
            other for other_key, other in series_groups.items()
            if other_key != key and other_key.startswith("title:")
            and _normalize_series_title(other.title)
            == _normalize_series_title(group.title) and other.year]
        if len(candidates) != 1:
            continue
        target = candidates[0]
        for season_no, season in group.seasons.items():
            merged = target.seasons.get(season_no)
            if merged is None:
                target.seasons[season_no] = season
            else:
                merged.files.extend(season.files)
                for dir_path in season.dir_paths:
                    if dir_path not in merged.dir_paths:
                        merged.dir_paths.append(dir_path)
        for dir_path in group.dir_paths:
            if dir_path not in target.dir_paths:
                target.dir_paths.append(dir_path)
        del series_groups[key]
    # 季目录内无集号的文件按文件名顺序补集号
    for group in series_groups.values():
        for season in group.seasons.values():
            used = {f.episode_no for f in season.files if f.episode_no}
            next_no = 1
            for info in season.files:
                if info.episode_no is None:
                    while next_no in used:
                        next_no += 1
                    info.episode_no = next_no
                    used.add(next_no)
    return movies, series_groups


def _source_path_for(path: str) -> str:
    if path.lower().endswith(".strm"):
        return read_strm_source(path)
    return path


def _runtime_ticks(minutes: int) -> int:
    return int(minutes or 0) * 60 * TICKS_PER_SECOND


@dataclass
class _RootScanContext:
    """逐根扫描共享上下文：元数据缓存与存量索引跨根复用。"""

    db: Database
    library: dict
    library_id: int
    images_dir: Path
    meta_cache: _MetaCache
    existing_index: dict[str, dict]
    download_images: bool = True
    image_downloader: Any = None
    image_size_mode: str = "sized"
    image_webp: bool = False
    batch_size: int = 500
    yield_every: int = 200
    on_progress: Any = None  # Callable[[str, str, int], None] | None


async def _upsert_root_files(
    ctx: _RootScanContext, root: str, media_files: list[str],
    dir_subtitles: dict[str, list[str]],
    file_meta: dict[str, dict], file_listing: Any,
) -> dict:
    """单个根的文件分组+入库（剧/季/集/电影批量 upsert）。

    返回 {seen_paths, playable_ids, subtitle_mapping, counts...}；
    删除/缺失标记不在此做（由 finalize 统一按根作用域处理，
    保证跨根同剧的剧/季行不被单根删除误伤）。
    """
    db = ctx.db
    library = ctx.library
    library_id = ctx.library_id
    images_dir = ctx.images_dir
    batch_size = ctx.batch_size
    counts = {"movies": 0, "series": 0, "seasons": 0, "episodes": 0,
              "images": 0, "subtitles": 0}
    processed = 0

    async def _tick() -> None:
        nonlocal processed
        processed += 1
        if ctx.yield_every and processed % ctx.yield_every == 0:
            await asyncio.sleep(0)
        if ctx.on_progress is not None and processed % 50 == 0:
            try:
                ctx.on_progress(root, "upsert", processed)
            except Exception:
                logger.debug("扫描进度回调失败", exc_info=True)

    def _meta_for(path: str) -> dict:
        # file_meta 键：115 按 .strm 逻辑路径登记，光鸭按视频文件路径登记；
        # 条目 path 是 .strm 时按同 stem 视频扩展名回落查找。
        meta = file_meta.get(path)
        if meta is not None:
            return meta
        if path.lower().endswith(".strm"):
            stem = path[:-len(".strm")]
            for ext in VIDEO_EXTS:
                if ext == ".strm":
                    continue
                meta = file_meta.get(stem + ext)
                if meta is not None:
                    return meta
        return {}

    async def _resolve_source(path: str) -> str:
        if file_listing is None:
            return _source_path_for(path)
        if not path.lower().endswith(".strm"):
            return path
        meta = _meta_for(path)
        existing = ctx.existing_index.get(path) or {}
        stored_source = str(existing.get("source_path") or "")
        stored_size = existing.get("file_size")
        stored_fid = str(existing.get("cloud_file_id") or "")
        unchanged = bool(stored_source) and (
            stored_size is None or int(stored_size) == int(meta.get("size") or 0)
        ) and (not stored_fid or stored_fid == str(meta.get("file_id") or ""))
        if unchanged:
            return stored_source
        fetched = await file_listing.fetch_source(path)
        return fetched or stored_source

    def _cloud_fields(path: str) -> dict:
        if file_listing is None:
            return {}
        meta = _meta_for(path)
        return {
            "cloud_file_id": str(meta.get("file_id") or ""),
            "file_size": int(meta.get("size") or 0),
            "file_mtime": float(meta.get("mtime") or 0.0) or None,
        }

    def _subs_for(path: str) -> list[dict]:
        return find_subtitles(
            path, dir_subtitles.get(str(Path(path).parent), []))

    file_roots = {path: root for path in media_files}
    movies, series_groups = _group_files(library, media_files, file_roots)
    meta_cache = ctx.meta_cache
    seen_paths: list[str] = []
    roots = Database.ms_library_roots(library) or [root]

    # ---- 剧集层级 ------------------------------------------------------
    series_items: list[dict] = []
    series_meta: dict[str, MediaMeta | None] = {}
    series_paths: dict[str, str] = {}
    for group in series_groups.values():
        meta = await meta_cache.series(group.hint, group.title, group.year)
        series_meta[group.key] = meta
        # 规范剧路径：优先库内已有同剧行（跨根合并/导入存量），
        # 否则取本根剧目录（挂载根先行，规范路径落在挂载根）
        existing_series = db.ms_find_series(
            library_id,
            tmdb_id=(meta.tmdb_id if meta else
                     (int(group.hint["tmdb_id"])
                      if group.hint and group.hint.get("tmdb_id")
                      else None)),
            name=(meta.title if meta and meta.title else group.title),
            year=(meta.year if meta and meta.year else group.year))
        if existing_series is not None and existing_series.get("path"):
            series_path = str(existing_series["path"])
        elif group.dir_paths:
            series_path = group.dir_paths[0]
        elif group.dir_path:
            series_path = group.dir_path
        else:
            series_path = str(Path(root) / group.title)
        series_paths[group.key] = series_path
        poster, backdrop = await fetch_poster_backdrop(
            meta, images_dir, downloader=ctx.image_downloader,
            download=ctx.download_images, fallback_key=series_path,
            image_size_mode=ctx.image_size_mode, webp=ctx.image_webp)
        if poster or backdrop:
            counts["images"] += 1
        series_items.append({
            "library_id": library_id, "parent_id": None, "type": "series",
            "name": (meta.title if meta and meta.title else group.title),
            "year": (meta.year if meta and meta.year else group.year),
            "tmdb_id": meta.tmdb_id if meta else (
                int(group.hint["tmdb_id"]) if group.hint else None),
            "overview": meta.overview if meta else "",
            "poster_path": poster, "backdrop_path": backdrop,
            "path": series_path, "source_path": "",
            "genres": meta.genres if meta else [],
            "_key": group.key,
        })
        await _tick()
    series_ids: dict[str, int] = {}
    for start in range(0, len(series_items), batch_size):
        chunk = series_items[start:start + batch_size]
        keys = [str(item.pop("_key")) for item in chunk]
        ids = db.ms_upsert_items_batch(chunk)
        for key, item_id in zip(keys, ids):
            series_ids[key] = item_id
        seen_paths.extend(str(item["path"]) for item in chunk)
    counts["series"] = len(series_items)
    # 剧集演职员：credits 拉取成功才替换链接并标记已拉取（单集继承剧集）
    for key, item_id in series_ids.items():
        meta = series_meta.get(key)
        if meta is not None and meta.people_fetched:
            counts["people"] = counts.get("people", 0) + await store_people(
                db, int(item_id), meta.people, images_dir,
                downloader=ctx.image_downloader,
                download=ctx.download_images,
                image_size_mode=ctx.image_size_mode, webp=ctx.image_webp)
            db.ms_mark_people_fetched(int(item_id))

    season_items: list[dict] = []
    season_keys: list[tuple[str, int]] = []
    season_metas: dict[tuple[str, int], SeasonMeta | None] = {}
    for group in series_groups.values():
        meta = series_meta.get(group.key)
        series_path = series_paths.get(group.key) or group.dir_path or str(
            Path(root) / group.title)
        for season_no in sorted(group.seasons):
            season_group = group.seasons[season_no]
            season_meta = await meta_cache.season(meta, season_no)
            season_metas[(group.key, season_no)] = season_meta
            # 规范季路径：优先已有季行（同剧同季号），否则取与规范
            # 剧路径同根的季目录，再退本根季目录/合成路径
            season_path = ""
            series_id = series_ids.get(group.key)
            if series_id:
                existing_season = db.ms_find_season(
                    int(series_id), int(season_no))
                if existing_season is not None \
                        and existing_season.get("path"):
                    season_path = str(existing_season["path"])
            if not season_path:
                same_root = [
                    p for p in season_group.dir_paths
                    if p == series_path
                    or p.startswith(series_path.rstrip("/") + "/")]
                if same_root:
                    season_path = same_root[0]
                elif season_group.dir_paths:
                    season_path = season_group.dir_paths[0]
                elif season_group.dir_path:
                    season_path = season_group.dir_path
                else:
                    season_path = str(
                        Path(series_path) / f"Season {season_no}")
            poster = ""
            if season_meta and season_meta.poster_path:
                poster, _bd = await fetch_poster_backdrop(
                    meta, images_dir, downloader=ctx.image_downloader,
                    download=ctx.download_images, season_no=season_no,
                    poster_path=season_meta.poster_path,
                    backdrop_path="", fallback_key=season_path,
                    image_size_mode=ctx.image_size_mode, webp=ctx.image_webp)
                if poster:
                    counts["images"] += 1
            season_items.append({
                "library_id": library_id,
                "parent_id": series_ids.get(group.key),
                "type": "season",
                "name": (season_meta.name if season_meta and season_meta.name
                         else f"Season {season_no}"),
                "year": meta.year if meta else group.year,
                "tmdb_id": meta.tmdb_id if meta else None,
                "overview": season_meta.overview if season_meta else "",
                "poster_path": poster, "backdrop_path": "",
                "path": season_path, "source_path": "",
                "season_no": season_no,
                "genres": meta.genres if meta else [],
            })
            season_keys.append((group.key, season_no))
            await _tick()
    season_ids: dict[tuple[str, int], int] = {}
    for start in range(0, len(season_items), batch_size):
        chunk = season_items[start:start + batch_size]
        ids = db.ms_upsert_items_batch(chunk)
        for key, item_id in zip(season_keys[start:start + batch_size], ids):
            season_ids[key] = item_id
        seen_paths.extend(str(item["path"]) for item in chunk)
    counts["seasons"] = len(season_items)

    # ---- 集与电影 ------------------------------------------------------
    playable: list[dict] = []
    playable_subs: list[list[dict]] = []
    movie_people: list[tuple[int, MediaMeta]] = []
    for group in series_groups.values():
        meta = series_meta.get(group.key)
        for season_no in sorted(group.seasons):
            season_group = group.seasons[season_no]
            season_meta = season_metas.get((group.key, season_no))
            for info in season_group.files:
                ep_no = int(info.episode_no or 0)
                ep_meta = (season_meta.episodes.get(ep_no)
                           if season_meta else None)
                ep_name = ""
                if ep_meta and ep_meta.name:
                    ep_name = ep_meta.name
                elif info.parsed.title and info.parsed.title != group.title:
                    ep_name = info.parsed.title
                else:
                    ep_name = f"S{season_no:02d}E{ep_no:02d}"
                runtime_min = 0
                if ep_meta and ep_meta.runtime_minutes:
                    runtime_min = ep_meta.runtime_minutes
                elif meta and meta.episode_runtime_minutes:
                    runtime_min = meta.episode_runtime_minutes
                poster = ""
                if ep_meta and ep_meta.still_path:
                    poster, _bd = await fetch_poster_backdrop(
                        meta, images_dir, downloader=ctx.image_downloader,
                        download=ctx.download_images, season_no=season_no,
                        episode_no=ep_no, poster_path=ep_meta.still_path,
                        backdrop_path="", fallback_key=info.path,
                        poster_kind="still",
                        image_size_mode=ctx.image_size_mode, webp=ctx.image_webp)
                    if poster:
                        counts["images"] += 1
                playable.append({
                    "library_id": library_id,
                    "parent_id": season_ids.get((group.key, season_no)),
                    "type": "episode",
                    "name": ep_name,
                    "sort_name": f"S{season_no:02d}E{ep_no:02d} {ep_name}",
                    "year": meta.year if meta else group.year,
                    "tmdb_id": meta.tmdb_id if meta else None,
                    "overview": ep_meta.overview if ep_meta else "",
                    "poster_path": poster, "backdrop_path": "",
                    "path": info.path,
                    "source_path": await _resolve_source(info.path),
                    "season_no": season_no, "episode_no": ep_no,
                    "runtime_ticks": _runtime_ticks(runtime_min),
                    "genres": meta.genres if meta else [],
                    **_cloud_fields(info.path),
                })
                playable_subs.append(_subs_for(info.path))
                counts["episodes"] += 1
                await _tick()
    for info in movies:
        meta = await meta_cache.movie(info.hint, info.parsed)
        poster, backdrop = await fetch_poster_backdrop(
            meta, images_dir, downloader=ctx.image_downloader,
            download=ctx.download_images, fallback_key=info.path,
            image_size_mode=ctx.image_size_mode, webp=ctx.image_webp)
        if poster or backdrop:
            counts["images"] += 1
        playable.append({
            "library_id": library_id, "parent_id": None, "type": "movie",
            "name": (meta.title if meta and meta.title
                     else info.parsed.title or Path(info.path).stem),
            "year": (meta.year if meta and meta.year else info.parsed.year),
            "tmdb_id": meta.tmdb_id if meta else (
                int(info.hint["tmdb_id"]) if info.hint else None),
            "overview": meta.overview if meta else "",
            "poster_path": poster, "backdrop_path": backdrop,
            "path": info.path,
            "source_path": await _resolve_source(info.path),
            "runtime_ticks": _runtime_ticks(meta.runtime_minutes if meta else 0),
            "genres": meta.genres if meta else [],
            **_cloud_fields(info.path),
        })
        playable_subs.append(_subs_for(info.path))
        if meta is not None and meta.people_fetched:
            movie_people.append((len(playable) - 1, meta))
        counts["movies"] += 1
        await _tick()

    subtitle_mapping: dict[int, list[dict]] = {}
    playable_ids: list[int] = []
    for start in range(0, len(playable), batch_size):
        chunk = playable[start:start + batch_size]
        ids = db.ms_upsert_items_batch(chunk)
        for item_id, subs in zip(ids, playable_subs[start:start + batch_size]):
            playable_ids.append(int(item_id))
            if subs:
                subtitle_mapping[int(item_id)] = subs
                counts["subtitles"] += len(subs)
        seen_paths.extend(str(item["path"]) for item in chunk)
    # 电影演职员：credits 拉取成功才替换链接并标记已拉取
    for playable_index, meta in movie_people:
        if playable_index < len(playable_ids):
            item_id = int(playable_ids[playable_index])
            counts["people"] = counts.get("people", 0) + await store_people(
                db, item_id, meta.people, images_dir,
                downloader=ctx.image_downloader,
                download=ctx.download_images,
                image_size_mode=ctx.image_size_mode, webp=ctx.image_webp)
            db.ms_mark_people_fetched(item_id)
    if ctx.on_progress is not None:
        try:
            ctx.on_progress(root, "upsert", processed)
        except Exception:
            logger.debug("扫描进度回调失败", exc_info=True)
    return {
        "seen_paths": seen_paths,
        "playable_ids": playable_ids,
        "subtitle_mapping": subtitle_mapping,
        "scanned_files": len(media_files),
        "series_ids": sorted(set(series_ids.values())),
        "season_ids": sorted(set(season_ids.values())),
        **counts,
    }


async def scan_root_async(
    db: Database, library: dict, data_dir: str | Path, root: str,
    listing: Any = None, *, tmdb_client: Any = None,
    download_images: bool = True, image_downloader: Any = None,
    image_size_mode: str = "sized", image_webp: bool = False,
    batch_size: int = 500,
    yield_every: int = 200, meta_cache: _MetaCache | None = None,
    existing_index: dict[str, dict] | None = None,
    on_progress: Any = None,
) -> dict:
    """扫描单个根并立即入库（流水线的一段）。

    ``listing`` 非空走 API 列表（光鸭），否则挂载遍历；挂载根
    不存在时返回 status=skipped（不抛错，条目保留）。返回含
    seen_paths/playable_ids/subtitle_mapping 与计数，供编排层
    汇总后统一做删除/缺失标记。
    """
    root = str(root).rstrip("/")
    if listing is not None:
        media_files = sorted(str(p) for p in listing.media_files)
        dir_subtitles = {
            str(k): list(v) for k, v in (listing.subtitles or {}).items()}
        file_meta = dict(listing.file_meta or {})
    else:
        root_path = Path(root)
        if not root_path.is_dir():
            return {"status": "skipped", "root": root,
                    "error": f"媒体库根路径不存在已跳过（该根条目保留）：{root}",
                    "seen_paths": [], "playable_ids": [],
                    "subtitle_mapping": {}, "scanned_files": 0}
        media_files, dir_subtitles = _walk_library(root_path)
        file_meta = {}
    if on_progress is not None:
        try:
            on_progress(root, "upsert", 0)
        except Exception:
            logger.debug("扫描进度回调失败", exc_info=True)
    ctx = _RootScanContext(
        db=db, library=library,
        library_id=int(library.get("id") or 0),
        images_dir=Path(data_dir) / "media-images",
        meta_cache=meta_cache or _MetaCache(tmdb_client),
        existing_index=existing_index or {},
        download_images=download_images,
        image_downloader=image_downloader,
        image_size_mode=image_size_mode, image_webp=image_webp,
        batch_size=batch_size, yield_every=yield_every,
        on_progress=on_progress)
    result = await _upsert_root_files(
        ctx, root, media_files, dir_subtitles, file_meta, listing)
    result["status"] = "done"
    result["root"] = root
    return result


def finalize_scan_deletions(
    db: Database, library_id: int, seen_paths: list[str],
    mount_roots: list[str], api_roots: list[str],
    subtitle_mapping: dict[int, list[dict]],
    playable_ids: list[int],
) -> tuple[int, int]:
    """扫描收尾：字幕关联替换 + 按根作用域删除/缺失标记。

    字幕：本轮 playable 条目按 mapping 替换；曾有字幕而本轮
    仍在播但无字幕的条目清空（作用域限本轮 playable，未扫
    根条目的字幕不动）。删除：挂载根即时删除，API 根连续
    两轮缺失才删（原语义）；seen 为全部已扫根并集，跨根
    同剧的剧/季行不会被单根作用域误伤。
    """
    mapping = dict(subtitle_mapping)
    try:
        previous = db.ms_subtitle_item_ids(library_id)
        current_ids = {int(i) for i in mapping}
        playable_set = {int(i) for i in playable_ids}
        for item_id in previous - current_ids:
            if int(item_id) in playable_set:
                mapping[int(item_id)] = []
    except Exception:
        logger.debug("字幕存量比对失败（忽略）", exc_info=True)
    if mapping:
        db.ms_replace_subtitles_batch(mapping)
    deleted_total = 0
    pending = 0
    if mount_roots:
        deleted_total += db.ms_delete_items_not_seen(
            library_id, seen_paths, roots=mount_roots)
    if api_roots:
        deleted, pending = db.ms_mark_missing_items(
            library_id, seen_paths, threshold=2, roots=api_roots)
        deleted_total += deleted
    return deleted_total, pending


async def scan_library_async(
    db: Database, library: dict, data_dir: str | Path,
    tmdb_client: Any = None, download_images: bool = True,
    image_downloader: Any = None, image_size_mode: str = "sized", image_webp: bool = False,
    batch_size: int = 500,
    yield_every: int = 200, api_listing: Any = None,
    root_listings: dict[str, Any] | None = None,
    failed_roots: set[str] | None = None,
    on_progress: Any = None,
) -> dict:
    """扫描单个媒体库（异步实现；同步入口见 scan_library）。

    逐根流水线：挂载根先行、API 根在后，每根「列举→入库」
    完成即写入条目，不等其他根；删除/缺失标记在全部根处理
    后按根作用域统一执行（seen 取并集，跨根同剧安全）。未扫
    根（``failed_roots`` 中 API 失败的根、不存在的挂载根）下
    的条目本轮不标记不删除。API 根的「文件消失」连续两轮
    缺失才删，挂载根即时删除（原语义）。``api_listing`` 为
    旧单根兼容参数（等价于首个根的 API 列表）。
    ``on_progress(root, phase, count)`` 可选进度回调。
    """
    started = time.monotonic()
    library_id = int(library.get("id") or 0)
    roots = Database.ms_library_roots(library)
    if not roots:
        roots = [str(library.get("path") or "")]
    roots = [str(r).rstrip("/") for r in roots]
    report: dict[str, Any] = {
        "library_id": library_id,
        "library_name": str(library.get("name") or ""),
        "status": "done",
        "mode": "mount",
        "scanned_files": 0,
        "movies": 0, "series": 0, "seasons": 0, "episodes": 0,
        "subtitles": 0, "deleted": 0, "missing_pending": 0, "images": 0,
        "roots_scanned": [], "roots_skipped": [],
        "errors": [], "duration_sec": 0.0,
    }
    listings: dict[str, Any] = {
        str(k).rstrip("/"): v for k, v in (root_listings or {}).items()}
    if api_listing is not None and roots and roots[0] not in listings:
        listings[roots[0]] = api_listing
    failed = {str(r).rstrip("/") for r in (failed_roots or set())}

    # 挂载根先行（本地遍历快、新归档文件先入库），API 根在后
    ordered_roots = (
        [r for r in roots if r not in listings]
        + [r for r in roots if r in listings])
    meta_cache = _MetaCache(tmdb_client)
    has_api_root = any(r in listings for r in roots)
    existing_index = (
        db.ms_library_item_index(library_id) if has_api_root else {})
    mount_scanned_roots: list[str] = []
    api_scanned_roots: list[str] = []
    seen_paths: list[str] = []
    playable_ids: list[int] = []
    subtitle_mapping: dict[int, list[dict]] = {}
    series_id_set: set[int] = set()
    season_id_set: set[int] = set()
    for root in ordered_roots:
        if root in failed:
            report["roots_skipped"].append(root)
            report["errors"].append(
                f"根扫描失败已跳过（该根条目保留）：{root}")
            continue
        listing = listings.get(root)
        result = await scan_root_async(
            db, library, data_dir, root, listing=listing,
            tmdb_client=tmdb_client, download_images=download_images,
            image_downloader=image_downloader,
            image_size_mode=image_size_mode, image_webp=image_webp,
        batch_size=batch_size,
            yield_every=yield_every, meta_cache=meta_cache,
            existing_index=existing_index, on_progress=on_progress)
        if result.get("status") == "skipped":
            report["roots_skipped"].append(root)
            report["errors"].append(str(result.get("error") or root))
            continue
        if listing is not None:
            api_scanned_roots.append(root)
            report["api_dirs"] = int(report.get("api_dirs") or 0) + int(
                getattr(listing, "dir_count", 0) or 0)
            report["api_requests"] = int(
                report.get("api_requests") or 0) + int(
                getattr(listing, "request_count", 0) or 0)
            report["api_cache_hits"] = int(
                report.get("api_cache_hits") or 0) + int(
                getattr(listing, "cache_hits", 0) or 0)
        else:
            mount_scanned_roots.append(root)
        seen_paths.extend(result.get("seen_paths") or [])
        playable_ids.extend(result.get("playable_ids") or [])
        subtitle_mapping.update(result.get("subtitle_mapping") or {})
        report["scanned_files"] += int(result.get("scanned_files") or 0)
        # 剧/季跨根合并：按条目 id 去重计数，其余按文件计数
        series_id_set.update(result.get("series_ids") or [])
        season_id_set.update(result.get("season_ids") or [])
        for key in ("movies", "episodes", "images", "subtitles"):
            report[key] += int(result.get(key) or 0)
    report["series"] = len(series_id_set)
    report["seasons"] = len(season_id_set)
    report["roots_scanned"] = mount_scanned_roots + api_scanned_roots
    if api_scanned_roots and mount_scanned_roots:
        report["mode"] = "mixed"
    elif api_scanned_roots:
        report["mode"] = "api"
    if not report["roots_scanned"]:
        report["status"] = "error"
        if not report["errors"]:
            report["errors"].append("媒体库全部根路径不可达")
        report["duration_sec"] = round(time.monotonic() - started, 3)
        return report
    if on_progress is not None:
        try:
            on_progress("", "deleting", len(seen_paths))
        except Exception:
            logger.debug("扫描进度回调失败", exc_info=True)
    deleted, pending = finalize_scan_deletions(
        db, library_id, seen_paths, mount_scanned_roots,
        api_scanned_roots, subtitle_mapping, playable_ids)
    report["deleted"] = deleted
    report["missing_pending"] = pending
    report["duration_sec"] = round(time.monotonic() - started, 3)
    logger.info(
        "媒体库扫描完成（%s）：%s 文件 %d，电影 %d，剧 %d/%d/%d，"
        "删除 %d，待删标记 %d，%.2fs",
        report["mode"], report["library_name"], report["scanned_files"],
        report["movies"], report["series"], report["seasons"],
        report["episodes"], report["deleted"], report["missing_pending"],
        report["duration_sec"])
    return report


def scan_library(
    db: Database, library: dict, data_dir: str | Path,
    tmdb_client: Any = None, download_images: bool = True,
    image_downloader: Any = None, image_size_mode: str = "sized", image_webp: bool = False,
    batch_size: int = 500,
) -> dict:
    """同步扫描入口（无运行中事件循环时直接 asyncio.run）。"""
    coro = scan_library_async(
        db, library, data_dir, tmdb_client=tmdb_client,
        download_images=download_images, image_downloader=image_downloader,
        image_size_mode=image_size_mode, image_webp=image_webp,
        batch_size=batch_size)
    try:
        asyncio.get_running_loop()
    except RuntimeError:
        return asyncio.run(coro)
    # 已在事件循环内被同步调用：放到独立线程跑，避免嵌套 loop。
    import concurrent.futures

    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        return pool.submit(asyncio.run, coro).result()
