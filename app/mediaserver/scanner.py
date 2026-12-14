"""媒体库扫描器：递归扫描 STRM/本地视频，解析文件名与 TMDB 元数据，
构建 movie / series->season->episode 条目并增量落库。

- 文件类型：.strm + mp4/mkv/avi/mov/wmv/m4v/ts/webm。
- ``{tmdb-id}`` 目录/文件标记经 extract_tmdb_hint 提取；SxxExx、年份、
  标题经 parse_filename 解析；季目录名（Season 1 / S01 / 第1季）补季号。
- movies 库建 movie 条目；tvshows 库按剧集文件夹建层级；mixed 按是否
  有季集信息判断。元数据优先按 tmdb_id 抓详情，无则按标题+年份搜索
  匹配，无命中用文件名兜底。
- homevideos 库不刮削（不查 TMDB、不匹配 NFO）：按文件夹层级建
  folder/video 条目（名称=目录名/文件名去扩展名，parent_id 层级），
  本地根与云盘根同口径，.strm 源照常解析，删除双保险沿用。
- 按库图像策略 image_policy_json（primary/backdrop/logo/thumb
  开关与来源 local/tmdb/both）：关则不抓不更新该类，来源限定
  则只抓该来源、无图时保留存量。本地 logo/clearlogo、
  thumb/landscape 与 poster/fanart 同为本地优先。
- 图片缓存到 ``data_dir/media-images/``（海报 w500、背景 w1280），
  已有文件不重复下载；STRM 读 source_path 存入，本地文件 source=自身。
- 同目录同名外挂字幕（.srt/.ass/.ssa/.vtt 及语言后缀变体）关联落库。
- 增量：seen_paths 比对删除已消失条目（级联删 playstate/字幕）；
  批量事务 upsert（无变化行不写库），扫描串行小批量让出事件循环，
  避免打爆云盘挂载。单库互斥由 runtime 负责。
- TMDB 临时失败（异常/无命中/未配置）不覆盖存量好元数据：同
  身份（tmdb_id 未变）时标题/年份/简介/海报/背景/流派/时长保留
  旧值，仅元数据成功才更新；成功但单字段为空同样保留旧值。
  文件名 {tmdb-id} 提示与存量 tmdb_id 不一致视为重新识别，
  不保留旧作元数据。
- 匹配置信度落库 ``ms_items.match_confidence``（REAL，旧库
  扫描时幂等加列、存量行 NULL）：{tmdb-id} 提示=1.0，搜索
  匹配按标题相似度+年份计分，未匹配新行=0.0，失败且存量
  已有身份/分数时保留旧分数不写。季/集继承剧集分数。
- 协作取消：``should_cancel`` 回调在逐条/逐根检查，命中抛
  ScanCancelledError 且不执行删除收尾（已入库批次保留，
  下轮扫描对账）。``force_full`` 时 API 根不复用存量
  source_path 快捷路径、逐文件重取源（目录快照绕过在
  runtime 层），限速沿用客户端既有节流。
- 局部扫描：``subtree`` 限定单个根内的子树（目录或单文件），
  只遍历/列举该子树，删除判定作用域同为该子树（子树外条目
  不动）；分组仍按库根相对路径，季目录/单集子树也能正确
  归属剧/季。协作暂停：``pause_checkpoint`` 异步回调在逐条/
  逐批检查点等待（取消仍可打断等待）。
"""

from __future__ import annotations

import asyncio
import difflib
import json
import logging
import os
import re
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from ..db import Database
from ..parser import ParsedMedia, extract_tmdb_hint, parse_filename
from ..playback.strm import read_strm_source
from .metadata import (
    IMAGE_EXTS as _META_IMAGE_EXTS,
    IMAGE_POLICY_FIELDS,
    cache_local_image,
    find_local_image,
    find_nfo,
    image_policy_allows,
    normalize_image_policy,
    parse_nfo,
)
from .tmdb_meta import (
    MediaMeta,
    SeasonMeta,
    fetch_collection_images,
    fetch_logo_thumb,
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


class ScanCancelledError(Exception):
    """协作取消：扫描在安全点（逐条/逐根）主动中止。

    与 asyncio.CancelledError 区分：同步扫描线程也能被面板
    取消；中止时不执行删除收尾，避免 seen 不全误删存量。
    """


#: 匹配置信度列名（ms_items.match_confidence，REAL 0..1，NULL=无分数）。
MATCH_CONFIDENCE_COLUMN = "match_confidence"


def ensure_match_confidence_column(db: Database) -> bool:
    """幂等加列迁移：旧库 ms_items 缺 match_confidence 时补列。

    新列无默认值，存量行一律 NULL（无分数）；表不存在返回
    False。每次扫描调用（PRAGMA 廉价），不依赖 db.py 迁移
    清单，保证只升级 scanner 时旧库也能落分数。
    """
    try:
        rows = db.query_all("PRAGMA table_info(ms_items)")
    except Exception:
        logger.debug("match_confidence 列检查失败", exc_info=True)
        return False
    if not rows:
        return False
    if any(str(r.get("name") or "") == MATCH_CONFIDENCE_COLUMN
           for r in rows):
        return True
    try:
        db.execute(
            f"ALTER TABLE ms_items ADD COLUMN "
            f"{MATCH_CONFIDENCE_COLUMN} REAL")
    except Exception:
        # 并发扫描竞态下另一方可能已加列：复查确认即可。
        try:
            rows = db.query_all("PRAGMA table_info(ms_items)")
            return any(
                str(r.get("name") or "") == MATCH_CONFIDENCE_COLUMN
                for r in rows)
        except Exception:
            logger.debug("match_confidence 加列失败", exc_info=True)
            return False
    return True


def ensure_image_columns(db: Database) -> bool:
    """幂等加列迁移：ms_items.logo_path/thumb_path 与
    ms_libraries.image_policy_json（旧库扫描时补齐）。

    新库建表已含三列；db 层 _migrate_ms_columns 同步兜底，
    本函数保证只升级 scanner 时旧库也能落 logo/thumb 与策略。
    表不存在返回 False，并发加列竞态复查确认。
    """
    additions = (
        ("ms_items", "logo_path", "TEXT NOT NULL DEFAULT ''"),
        ("ms_items", "thumb_path", "TEXT NOT NULL DEFAULT ''"),
        ("ms_libraries", "image_policy_json",
         "TEXT NOT NULL DEFAULT '{}'"),
    )
    ok = True
    for table, column, ddl in additions:
        try:
            rows = db.query_all(f"PRAGMA table_info({table})")
        except Exception:
            logger.debug("图片列检查失败", exc_info=True)
            return False
        if not rows:
            return False
        if any(str(r.get("name") or "") == column for r in rows):
            continue
        try:
            db.execute(f"ALTER TABLE {table} ADD COLUMN {column} {ddl}")
        except Exception:
            try:
                rows = db.query_all(f"PRAGMA table_info({table})")
                if not any(str(r.get("name") or "") == column
                           for r in rows):
                    ok = False
            except Exception:
                logger.debug("图片列加列失败", exc_info=True)
                ok = False
    return ok


#: 按库扫描计划/监听列（ms_libraries，懒迁移）。
LIBRARY_SCAN_COLUMNS = (
    ("scan_schedule", "TEXT NOT NULL DEFAULT ''"),
    ("watch_enabled", "INTEGER NOT NULL DEFAULT 0"),
    ("scan_next_at", "TEXT NOT NULL DEFAULT ''"),
    ("scan_last_at", "TEXT NOT NULL DEFAULT ''"),
)


_scan_columns_ready: set = set()


def ensure_library_scan_columns(db: Database) -> bool:
    """幂等加列迁移：ms_libraries 扫描计划/监听四列。

    新库建表与 db 层迁移已含四列；本函数保证只升级
    mediaserver 时旧库也能落计划/开关。表不存在返回 False，
    并发加列竞态复查确认。成功后按库文件缓存（面板轮询
    不反复 PRAGMA）。
    """
    cache_key = (str(getattr(db, "path", "") or ""),)
    if cache_key[0] == ":memory:":
        cache_key = (":memory:", id(db))
    if cache_key in _scan_columns_ready:
        return True
    ok = True
    for column, ddl in LIBRARY_SCAN_COLUMNS:
        try:
            rows = db.query_all("PRAGMA table_info(ms_libraries)")
        except Exception:
            logger.debug("扫描计划列检查失败", exc_info=True)
            return False
        if not rows:
            return False
        if any(str(r.get("name") or "") == column for r in rows):
            continue
        try:
            db.execute(
                f"ALTER TABLE ms_libraries ADD COLUMN {column} {ddl}")
        except Exception:
            try:
                rows = db.query_all("PRAGMA table_info(ms_libraries)")
                if not any(str(r.get("name") or "") == column
                           for r in rows):
                    ok = False
            except Exception:
                logger.debug("扫描计划列加列失败", exc_info=True)
                ok = False
    if ok:
        _scan_columns_ready.add(cache_key)
    return ok


def _write_match_confidences(
        db: Database, pairs: list[tuple[int, float | None]]) -> int:
    """批量写置信度（None=保留旧值不写）；仅值变化的行落库。

    db 层 upsert 字段白名单不含本列，故扫描后旁路 UPDATE；
    不触碰 updated_at（分数变化不算条目内容更新）。
    """
    rows = [(float(score), int(item_id), float(score))
            for item_id, score in pairs
            if score is not None and int(item_id or 0)]
    if not rows:
        return 0
    try:
        return int(db.executemany(
            f"UPDATE ms_items SET {MATCH_CONFIDENCE_COLUMN}=? "
            f"WHERE id=? AND ({MATCH_CONFIDENCE_COLUMN} IS NULL "
            f"OR ABS({MATCH_CONFIDENCE_COLUMN}-?) > 1e-9)", rows))
    except Exception:
        logger.debug("match_confidence 写入失败（忽略）", exc_info=True)
        return 0


def match_confidence_for(hint: dict | None, meta: MediaMeta | None,
                         title: str, year: int | None) -> float | None:
    """本次匹配的置信度（0..1）；无匹配返回 None（调用方定夺）。

    - meta 自带 match_confidence/confidence/score 时优先采用
      （>1 视为百分制）；
    - {tmdb-id} 提示与 meta 一致、或仅有提示（元数据拉取
      失败但身份由文件名确立）= 1.0；
    - 搜索匹配：标题规范化相似度*0.8 + 年份分*0.2（年份
      相同 1、未知 0.5、不同 0）。
    """
    hint_id = int(hint["tmdb_id"]) if hint and hint.get("tmdb_id") else None
    if meta is not None:
        for attr in ("match_confidence", "confidence", "score"):
            raw = getattr(meta, attr, None)
            if isinstance(raw, (int, float)) and not isinstance(raw, bool):
                value = float(raw)
                if value > 1.0:
                    value = value / 100.0 if value <= 100.0 else 1.0
                return round(max(0.0, min(1.0, value)), 4)
        if hint_id is not None and int(meta.tmdb_id or 0) == hint_id:
            return 1.0
        ratio = difflib.SequenceMatcher(
            None, _normalize_series_title(title),
            _normalize_series_title(meta.title)).ratio()
        if year and meta.year:
            year_score = 1.0 if int(year) == int(meta.year) else 0.0
        else:
            year_score = 0.5
        return round(max(0.0, min(1.0, ratio * 0.8 + year_score * 0.2)), 4)
    if hint_id is not None:
        return 1.0
    return None


def _confidence_to_write(score: float | None,
                         existing: dict | None) -> float | None:
    """决定落库分数：有分数写分数；无匹配时存量已有身份/分数
    保留旧值（返回 None 不写），否则写 0.0（已扫未匹配）。"""
    if score is not None:
        return score
    if existing and (existing.get("tmdb_id")
                     or existing.get(MATCH_CONFIDENCE_COLUMN) is not None):
        return None
    return 0.0


def _discovery_fields(meta: MediaMeta | None) -> dict:
    """第 4 批发现字段：合集/关键词/评分/票数（meta 缺失为空）。"""
    if meta is None:
        return {}
    fields: dict[str, Any] = {}
    if meta.keywords:
        fields["keywords"] = list(meta.keywords)
    if meta.vote_average is not None:
        fields["community_rating"] = float(meta.vote_average)
    if meta.vote_count is not None:
        fields["vote_count"] = int(meta.vote_count)
    if meta.collection is not None:
        fields["collection_tmdb_id"] = int(meta.collection.tmdb_id)
        fields["collection_name"] = str(meta.collection.name or "")
    return fields


async def _store_collection(
        db: Database, meta: MediaMeta | None, ctx: Any,
        images_dir: Path) -> None:
    """合集行落库（含海报/背景下载）；无合集/失败静默跳过。"""
    collection = meta.collection if meta is not None else None
    if collection is None:
        return
    try:
        poster, backdrop = await fetch_collection_images(
            collection, images_dir,
            downloader=ctx.image_downloader,
            download=ctx.download_images,
            image_size_mode=ctx.image_size_mode, webp=ctx.image_webp)
        db.ms_upsert_collection(
            collection.tmdb_id, collection.name,
            overview=collection.overview, poster_path=poster,
            backdrop_path=backdrop)
    except Exception:
        logger.debug("合集落库失败（忽略）", exc_info=True)


def _existing_genres(existing: dict) -> list[str]:
    raw = existing.get("genres_json")
    if isinstance(raw, (list, tuple)):
        return [str(g) for g in raw if str(g)]
    try:
        parsed = json.loads(str(raw or "[]"))
    except (TypeError, ValueError):
        return []
    return [str(g) for g in parsed if str(g)] \
        if isinstance(parsed, list) else []


def _preserve_existing_metadata(
        item: dict, existing: dict | None, *, meta_ok: bool,
        name_fallback: bool = False,
        backdrop: bool = True) -> bool:
    """TMDB 失败/字段为空时保留存量好元数据（就地合并 item）。

    身份变更（新旧 tmdb_id 均非空且不同）不保留——旧元数据
    属于另一作品。meta_ok=False（失败/无命中/未配置）时旧
    标题/年份胜过文件名兜底；meta_ok=True 时新值胜出、仅空
    字段回填旧值。返回是否实际保留了任一字段。
    """
    if not existing:
        return False
    old_tmdb = existing.get("tmdb_id")
    new_tmdb = item.get("tmdb_id")
    if old_tmdb and new_tmdb and int(old_tmdb) != int(new_tmdb):
        return False
    kept = False

    def _keep(key: str) -> None:
        nonlocal kept
        if existing.get(key) not in (None, "", 0) \
                and item.get(key) != existing.get(key):
            item[key] = existing[key]
            kept = True

    for key in ("overview", "poster_path", "logo_path", "thumb_path"):
        if not item.get(key):
            _keep(key)
    if backdrop and not item.get("backdrop_path"):
        _keep("backdrop_path")
    if not item.get("genres"):
        genres = _existing_genres(existing)
        if genres:
            item["genres"] = genres
            kept = True
    # 第 4 批发现字段：新值缺失时保留已回填的合集/关键词/评分
    if not item.get("keywords"):
        raw_kw = existing.get("keywords_json")
        try:
            parsed_kw = json.loads(str(raw_kw or "[]"))
        except (TypeError, ValueError):
            parsed_kw = []
        if isinstance(parsed_kw, list) and parsed_kw:
            item["keywords"] = [str(k) for k in parsed_kw if str(k)]
            kept = True
    for key in ("collection_tmdb_id", "collection_name",
                "community_rating", "vote_count"):
        if item.get(key) in (None, ""):
            _keep(key)
    if not item.get("year"):
        _keep("year")
    if not new_tmdb:
        _keep("tmdb_id")
    if "runtime_ticks" in item and not item.get("runtime_ticks"):
        _keep("runtime_ticks")
    if (name_fallback or not meta_ok) and existing.get("name"):
        if item.get("name") != existing["name"]:
            item["name"] = existing["name"]
            kept = True
            if item.get("type") == "episode" \
                    and item.get("season_no") is not None \
                    and item.get("episode_no") is not None:
                item["sort_name"] = (
                    f"S{int(item['season_no']):02d}"
                    f"E{int(item['episode_no']):02d} {existing['name']}")
    if not meta_ok:
        _keep("year")
    return kept


def _existing_items_by_path(db: Database, library_id: int,
                            paths: list[str]) -> dict[str, dict]:
    """按 path 批量查存量条目（元数据保留/分数保留判定用）。"""
    out: dict[str, dict] = {}
    unique = [p for p in dict.fromkeys(paths) if p]
    for start in range(0, len(unique), 400):
        chunk = unique[start:start + 400]
        marks = ", ".join("?" for _ in chunk)
        try:
            rows = db.query_all(
                "SELECT path, name, year, tmdb_id, overview, "
                "poster_path, backdrop_path, logo_path, thumb_path, "
                "genres_json, keywords_json, collection_tmdb_id, "
                "collection_name, community_rating, vote_count, "
                f"runtime_ticks, {MATCH_CONFIDENCE_COLUMN} "
                f"FROM ms_items WHERE library_id=? "
                f"AND path IN ({marks})", (int(library_id), *chunk))
        except Exception:
            logger.debug("存量条目批量查询失败（忽略保留）", exc_info=True)
            return out
        for row in rows:
            out[str(row.get("path") or "")] = row
    return out


class _MetaCache:
    """单次扫描内的元数据缓存：同剧/同季只抓一次详情。

    TMDB 临时失败（客户端抛异常）降级为 None 并计数
    ``failures``，不中止整轮扫描；调用方据此保留存量元数据。
    取消（CancelledError/ScanCancelledError）不吞、照常上抛。
    """

    def __init__(self, client: Any) -> None:
        self.client = wrap_meta_client(client)
        self._by_id: dict[tuple[str, int], MediaMeta | None] = {}
        self._by_search: dict[tuple[str, str, int | None], MediaMeta | None] = {}
        self._seasons: dict[tuple[int, int], SeasonMeta | None] = {}
        self.failures = 0

    async def _safe(self, coro: Any, what: str) -> Any:
        try:
            return await coro
        except (asyncio.CancelledError, ScanCancelledError):
            raise
        except Exception:
            self.failures += 1
            logger.warning("TMDB 元数据拉取失败（保留存量）：%s",
                           what, exc_info=True)
            return None

    async def movie(self, hint: dict | None, parsed: ParsedMedia) -> MediaMeta | None:
        if self.client is None:
            return None
        if hint and hint.get("tmdb_id"):
            tmdb_id = int(hint["tmdb_id"])
            key = ("movie", tmdb_id)
            if key not in self._by_id:
                self._by_id[key] = await self._safe(
                    self.client.movie_meta(tmdb_id), f"movie {tmdb_id}")
            return self._by_id[key]
        key = ("movie", parsed.title, parsed.year)
        if key not in self._by_search:
            self._by_search[key] = await self._safe(
                self.client.search_movie_meta(
                    parsed.title, parsed.year, parsed),
                f"search movie {parsed.title}")
        return self._by_search[key]

    async def series(self, hint: dict | None, title: str,
                     year: int | None) -> MediaMeta | None:
        if self.client is None:
            return None
        if hint and hint.get("tmdb_id"):
            tmdb_id = int(hint["tmdb_id"])
            key = ("tv", tmdb_id)
            if key not in self._by_id:
                self._by_id[key] = await self._safe(
                    self.client.tv_meta(tmdb_id), f"tv {tmdb_id}")
            return self._by_id[key]
        key = ("tv", title, year)
        if key not in self._by_search:
            parsed = ParsedMedia(title=title, year=year, media_type_hint="tv")
            self._by_search[key] = await self._safe(
                self.client.search_tv_meta(title, year, parsed),
                f"search tv {title}")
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
            detail = await self._safe(
                self.client.season_meta(meta.tmdb_id, season_no),
                f"season {meta.tmdb_id} S{season_no}")
            if detail is not None:
                if base is not None:
                    detail.name = detail.name or base.name
                    detail.overview = detail.overview or base.overview
                    detail.poster_path = detail.poster_path or base.poster_path
                self._seasons[key] = detail
            else:
                self._seasons[key] = base
        return self._seasons[key]


def _walk_library(
    root: Path,
) -> tuple[list[str], dict[str, list[str]], dict[str, list[str]]]:
    """递归收集媒体/字幕/NFO 与本地图片（按目录索引，路径排序）。"""
    media_files: list[str] = []
    subtitles: dict[str, list[str]] = {}
    meta_files: dict[str, list[str]] = {}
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
            elif ext == ".nfo" or ext in _META_IMAGE_EXTS:
                meta_files.setdefault(dirpath, []).append(full)
    media_files.sort()
    return media_files, subtitles, meta_files


def _path_in_subtree(path: str, subtree: str) -> bool:
    """path 是否等于 subtree 或位于其下（均为逻辑绝对路径）。"""
    text = str(path or "").rstrip("/")
    scope = str(subtree or "").rstrip("/")
    return bool(scope) and (text == scope
                            or text.startswith(scope + "/"))


def _walk_subtree(
    root: Path, subtree: str,
) -> tuple[list[str], dict[str, list[str]], dict[str, list[str]], bool]:
    """局部遍历：只走 subtree（目录递归 / 单文件 / 已消失）。

    返回 (media_files, subtitles, meta_files, subtree_missing)。
    单文件时字幕/NFO/图片取其所在目录一层（关联判定需要）；
    subtree 已消失但库根仍在时返回空清单 + missing=True，
    由删除作用域清理该子树条目（库根整体消失由调用方按
    skipped 保护，不走这里的空清单删除）。
    """
    target = Path(subtree)
    if target.is_dir():
        media, subs, meta = _walk_library(target)
        return media, subs, meta, False
    if target.is_file():
        media = [str(target)] if target.suffix.lower() in VIDEO_EXTS \
            and not target.name.startswith(".") else []
        subs: dict[str, list[str]] = {}
        meta: dict[str, list[str]] = {}
        parent = str(target.parent)
        try:
            entries = list(os.scandir(target.parent))
        except OSError:
            entries = []
        for entry in entries:
            if entry.name.startswith("."):
                continue
            ext = Path(entry.name).suffix.lower()
            if ext in SUBTITLE_EXTS:
                subs.setdefault(parent, []).append(entry.path)
            elif ext == ".nfo" or ext in _META_IMAGE_EXTS:
                meta.setdefault(parent, []).append(entry.path)
        return media, subs, meta, False
    return [], {}, {}, True


def _filter_listing_to_subtree(
    media_files: list[str], subtitles: dict[str, list[str]],
    meta_files: dict[str, list[str]], file_meta: dict[str, dict],
    subtree: str,
) -> tuple[list[str], dict[str, list[str]], dict[str, list[str]],
           dict[str, dict]]:
    """API 列举结果按子树过滤（列举层已限定时为双保险）。

    单文件子树：媒体只留该文件（云视频逻辑路径为同 stem
    .strm，一并匹配），字幕/元数据保留其所在目录一层；
    目录子树：只留子树内文件与目录索引。
    """
    scope = str(subtree or "").rstrip("/")
    if not scope:
        return media_files, subtitles, meta_files, file_meta
    is_file = Path(scope).suffix.lower() in VIDEO_EXTS
    if is_file:
        stem_scope = scope[:-len(Path(scope).suffix)] \
            if Path(scope).suffix else scope
        kept = [p for p in media_files
                if p == scope or p == stem_scope + ".strm"]
        parent = str(Path(scope).parent)
        subs = {k: list(v) for k, v in subtitles.items() if k == parent}
        meta = {k: list(v) for k, v in meta_files.items() if k == parent}
    else:
        kept = [p for p in media_files if _path_in_subtree(p, scope)]
        subs = {k: [p for p in v if _path_in_subtree(p, scope)]
                for k, v in subtitles.items()
                if _path_in_subtree(k, scope)}
        meta = {k: [p for p in v if _path_in_subtree(p, scope)]
                for k, v in meta_files.items()
                if _path_in_subtree(k, scope)}
    kept_set = set(kept)
    sub_paths = {p for v in subs.values() for p in v}
    filtered_meta = {
        k: v for k, v in file_meta.items()
        if k in kept_set or k in sub_paths}
    return kept, subs, meta, filtered_meta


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


def _enforce_image_policy(item: dict, existing: dict | None,
                          policy: dict) -> None:
    """按图像策略收尾条目图片字段（就地）。

    关闭的类型从 item 摘除字段——upsert 不触碰存量值（不抓
    不更新）；开启但本次无图时回填存量值，避免来源限定/
    抓取失败把已有图片清掉。
    """
    for kind, field_name in IMAGE_POLICY_FIELDS.items():
        if not image_policy_allows(policy, kind):
            item.pop(field_name, None)
        elif not item.get(field_name) and existing \
                and existing.get(field_name):
            item[field_name] = existing[field_name]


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
    force_full: bool = False
    should_cancel: Any = None  # Callable[[], bool] | None
    # Callable[[], Awaitable[None]] | None：暂停时等待、取消时抛错
    pause_checkpoint: Any = None
    image_policy: dict = field(default_factory=normalize_image_policy)


async def _upsert_root_files(
    ctx: _RootScanContext, root: str, media_files: list[str],
    dir_subtitles: dict[str, list[str]],
    file_meta: dict[str, dict], file_listing: Any,
    dir_meta_files: dict[str, list[str]] | None = None,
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
              "folders": 0, "videos": 0,
              "images": 0, "subtitles": 0, "preserved": 0,
              "nfo": 0, "local_images": 0, "cloud_meta_files": 0}
    policy = ctx.image_policy
    dir_meta_files = dir_meta_files or {}
    if file_listing is not None:
        # 云盘根：NFO/图片仅列举登记，不下载内容（防风控）
        counts["cloud_meta_files"] = sum(
            len(v) for v in dir_meta_files.values())
    _nfo_cache: dict[str, dict | None] = {}

    def _apply_local_meta(item: dict, media_path: str, kind: str) -> None:
        """本地 NFO/图片优先于 TMDB（仅本地根；锁定字段由 db 层拦截）。

        kind=folder/video（家庭视频）只取本地图片、不匹配 NFO；
        图片按库图像策略过滤（关/来源非 local 不取）。
        """
        if file_listing is not None or not media_path:
            return
        dir_path = str(Path(media_path).parent) \
            if kind in ("movie", "episode", "video") else media_path
        files = dir_meta_files.get(dir_path) or []
        if not files:
            return
        nfo_path = "" if kind in ("folder", "video") else find_nfo(
            media_path, files, kind)
        if nfo_path:
            if nfo_path not in _nfo_cache:
                _nfo_cache[nfo_path] = parse_nfo(nfo_path)
            nfo = _nfo_cache[nfo_path]
            if nfo:
                counts["nfo"] += 1
                for key in ("name", "year", "overview", "genres",
                            "community_rating", "official_rating",
                            "runtime_ticks", "tmdb_id"):
                    if nfo.get(key) not in (None, "", []):
                        item[key] = nfo[key]
                if item.get("type") == "episode" and nfo.get("name"):
                    item["sort_name"] = (
                        f"S{int(item.get('season_no') or 0):02d}"
                        f"E{int(item.get('episode_no') or 0):02d} "
                        f"{nfo['name']}")
        for image_type, field_name in IMAGE_POLICY_FIELDS.items():
            if kind == "season" and image_type != "primary":
                continue
            if not image_policy_allows(policy, image_type, "local"):
                continue
            local = find_local_image(
                media_path, files, image_type,
                stem_only=(kind in ("episode", "video")))
            if local:
                cached = cache_local_image(local, images_dir)
                if cached:
                    item[field_name] = cached
                    counts["local_images"] += 1
    processed = 0

    def _check_cancel() -> None:
        if ctx.should_cancel is not None and ctx.should_cancel():
            raise ScanCancelledError("扫描已取消")

    async def _pause_point() -> None:
        """暂停检查点：暂停中等待恢复（取消打断等待并抛错）。"""
        if ctx.pause_checkpoint is not None:
            await ctx.pause_checkpoint()
        _check_cancel()

    async def _tick() -> None:
        nonlocal processed
        await _pause_point()
        processed += 1
        if ctx.yield_every and processed % ctx.yield_every == 0:
            await asyncio.sleep(0)
        if ctx.on_progress is not None and processed % 50 == 0:
            try:
                ctx.on_progress(root, "upsert", processed)
            except ScanCancelledError:
                raise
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
        # force_full：不走存量 source 快捷路径，逐文件重取校验
        # （取源失败仍回落存量 source，见下）；限速在客户端层。
        if unchanged and not ctx.force_full:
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

    # ---- 家庭视频（homevideos）：文件夹层级，不刮削 --------------------
    if str(library.get("lib_type") or "").lower() == "homevideos":
        await _pause_point()
        root_path = Path(root)

        def _video_name(path: str) -> str:
            name = Path(path).name
            for _ in range(2):
                suffix = Path(name).suffix.lower()
                if suffix in VIDEO_EXTS:
                    name = name[: -len(suffix)]
                else:
                    break
            return name or Path(path).stem

        # 文件夹集合：每个视频的全部祖先目录（相对根），按深度排序
        folder_paths: dict[str, tuple[str, ...]] = {}
        video_rel: dict[str, tuple[str, ...]] = {}
        for media_path in media_files:
            try:
                rel_parts = Path(media_path).relative_to(root_path).parts
            except ValueError:
                rel_parts = (Path(media_path).name,)
            video_rel[media_path] = rel_parts
            for depth in range(1, len(rel_parts)):
                parts = rel_parts[:depth]
                folder_paths[str(root_path.joinpath(*parts))] = parts
        existing_home = _existing_items_by_path(
            db, library_id, [*folder_paths, *media_files])
        seen_home: list[str] = []
        folder_ids: dict[str, int] = {}
        ordered_folders = sorted(
            folder_paths.items(), key=lambda kv: (len(kv[1]), kv[0]))
        for start in range(0, len(ordered_folders), batch_size):
            await _pause_point()
            chunk = ordered_folders[start:start + batch_size]
            # 同批内父级可能未入库（深度差>1 时靠分批顺序保证：
            # 按深度排序后逐批，批内父级先于子级出现但 id 未知，
            # 故按深度分段入库）
            by_depth: dict[int, list[tuple[str, tuple[str, ...]]]] = {}
            for entry in chunk:
                by_depth.setdefault(len(entry[1]), []).append(entry)
            for depth in sorted(by_depth):
                items = []
                for folder_path, parts in by_depth[depth]:
                    parent_path = str(root_path.joinpath(*parts[:-1])) \
                        if len(parts) > 1 else ""
                    item = {
                        "library_id": library_id,
                        "parent_id": folder_ids.get(parent_path),
                        "type": "folder", "name": parts[-1],
                        "sort_name": parts[-1],
                        "poster_path": "", "backdrop_path": "",
                        "logo_path": "", "thumb_path": "",
                        "path": folder_path, "source_path": "",
                        "genres": [],
                    }
                    _apply_local_meta(item, folder_path, "folder")
                    _enforce_image_policy(
                        item, existing_home.get(folder_path), policy)
                    items.append(item)
                ids = db.ms_upsert_items_batch(items)
                for (folder_path, _parts), item_id in zip(
                        by_depth[depth], ids):
                    folder_ids[folder_path] = int(item_id)
                    seen_home.append(folder_path)
                counts["folders"] += len(items)
                await _tick()
        playable_home: list[dict] = []
        playable_home_subs: list[list[dict]] = []
        for media_path in media_files:
            rel_parts = video_rel[media_path]
            parent_path = str(root_path.joinpath(*rel_parts[:-1])) \
                if len(rel_parts) > 1 else ""
            name = _video_name(media_path)
            item = {
                "library_id": library_id,
                "parent_id": folder_ids.get(parent_path),
                "type": "video", "name": name, "sort_name": name,
                "poster_path": "", "backdrop_path": "",
                "logo_path": "", "thumb_path": "",
                "path": media_path,
                "source_path": await _resolve_source(media_path),
                "genres": [],
                **_cloud_fields(media_path),
            }
            _apply_local_meta(item, media_path, "video")
            _enforce_image_policy(
                item, existing_home.get(media_path), policy)
            playable_home.append(item)
            playable_home_subs.append(_subs_for(media_path))
            counts["videos"] += 1
            await _tick()
        subtitle_mapping_home: dict[int, list[dict]] = {}
        playable_ids_home: list[int] = []
        for start in range(0, len(playable_home), batch_size):
            await _pause_point()
            chunk = playable_home[start:start + batch_size]
            ids = db.ms_upsert_items_batch(chunk)
            for item_id, subs in zip(
                    ids, playable_home_subs[start:start + batch_size]):
                playable_ids_home.append(int(item_id))
                if subs:
                    subtitle_mapping_home[int(item_id)] = subs
                    counts["subtitles"] += len(subs)
            seen_home.extend(str(item["path"]) for item in chunk)
        await _pause_point()
        return {
            "seen_paths": seen_home,
            "playable_ids": playable_ids_home,
            "subtitle_mapping": subtitle_mapping_home,
            "scanned_files": len(media_files),
            "series_ids": [], "season_ids": [],
            **counts,
        }

    file_roots = {path: root for path in media_files}
    movies, series_groups = _group_files(library, media_files, file_roots)
    meta_cache = ctx.meta_cache
    seen_paths: list[str] = []
    await _pause_point()
    # 存量行索引（电影/集按文件 path）：TMDB 失败保留与分数判定
    existing_by_path = _existing_items_by_path(
        db, library_id, media_files)

    # ---- 剧集层级 ------------------------------------------------------
    series_items: list[dict] = []
    series_meta: dict[str, MediaMeta | None] = {}
    series_paths: dict[str, str] = {}
    series_conf: dict[str, float | None] = {}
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
        if existing_series is None \
                or str(existing_series.get("path") or "") != series_path:
            canonical = existing_by_path.get(series_path) \
                or db.ms_find_item_by_path(library_id, series_path)
            if canonical is not None:
                existing_series = canonical
        poster, backdrop = await fetch_poster_backdrop(
            meta, images_dir, downloader=ctx.image_downloader,
            download=ctx.download_images, fallback_key=series_path,
            image_size_mode=ctx.image_size_mode, webp=ctx.image_webp,
            want_poster=image_policy_allows(policy, "primary", "tmdb"),
            want_backdrop=image_policy_allows(policy, "backdrop", "tmdb"))
        logo, thumb = await fetch_logo_thumb(
            meta, images_dir, downloader=ctx.image_downloader,
            download=ctx.download_images, fallback_key=series_path,
            image_size_mode=ctx.image_size_mode, webp=ctx.image_webp,
            want_logo=image_policy_allows(policy, "logo", "tmdb"),
            want_thumb=image_policy_allows(policy, "thumb", "tmdb"))
        if poster or backdrop or logo or thumb:
            counts["images"] += 1
        series_item = {
            "library_id": library_id, "parent_id": None, "type": "series",
            "name": (meta.title if meta and meta.title else group.title),
            "year": (meta.year if meta and meta.year else group.year),
            "tmdb_id": meta.tmdb_id if meta else (
                int(group.hint["tmdb_id"])
                if group.hint and group.hint.get("tmdb_id") else None),
            "overview": meta.overview if meta else "",
            "poster_path": poster, "backdrop_path": backdrop,
            "logo_path": logo, "thumb_path": thumb,
            "path": series_path, "source_path": "",
            "genres": meta.genres if meta else [],
            **_discovery_fields(meta),
            "_key": group.key,
        }
        if _preserve_existing_metadata(
                series_item, existing_series, meta_ok=meta is not None,
                name_fallback=not (meta and meta.title)):
            counts["preserved"] += 1
        _apply_local_meta(
            series_item, group.dir_paths[0] if group.dir_paths
            else series_path, "series")
        _enforce_image_policy(series_item, existing_series, policy)
        score = match_confidence_for(
            group.hint, meta, group.title, group.year)
        series_conf[group.key] = score
        series_item["_confidence"] = _confidence_to_write(
            score, existing_series)
        series_items.append(series_item)
        await _tick()
    series_ids: dict[str, int] = {}
    for start in range(0, len(series_items), batch_size):
        await _pause_point()
        chunk = series_items[start:start + batch_size]
        keys = [str(item.pop("_key")) for item in chunk]
        confidences = [item.pop("_confidence") for item in chunk]
        ids = db.ms_upsert_items_batch(chunk)
        for key, item_id in zip(keys, ids):
            series_ids[key] = item_id
        _write_match_confidences(db, list(zip(ids, confidences)))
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
            existing_season = None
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
                    image_size_mode=ctx.image_size_mode, webp=ctx.image_webp,
                    want_poster=image_policy_allows(
                        policy, "primary", "tmdb"),
                    want_backdrop=False)
                if poster:
                    counts["images"] += 1
            if existing_season is None \
                    or str(existing_season.get("path") or "") != season_path:
                canonical = existing_by_path.get(season_path) \
                    or db.ms_find_item_by_path(library_id, season_path)
                if canonical is not None:
                    existing_season = canonical
            hint_id = (int(group.hint["tmdb_id"])
                       if group.hint and group.hint.get("tmdb_id")
                       else None)
            season_item = {
                "library_id": library_id,
                "parent_id": series_ids.get(group.key),
                "type": "season",
                "name": (season_meta.name if season_meta and season_meta.name
                         else f"Season {season_no}"),
                "year": meta.year if meta else group.year,
                "tmdb_id": meta.tmdb_id if meta else hint_id,
                "overview": season_meta.overview if season_meta else "",
                "poster_path": poster, "backdrop_path": "",
                "logo_path": "", "thumb_path": "",
                "path": season_path, "source_path": "",
                "season_no": season_no,
                "genres": meta.genres if meta else [],
            }
            # 季背景由端点回落剧级，不保留季行旧 backdrop（原语义）
            if _preserve_existing_metadata(
                    season_item, existing_season,
                    meta_ok=meta is not None,
                    name_fallback=not (season_meta and season_meta.name),
                    backdrop=False):
                counts["preserved"] += 1
            _apply_local_meta(
                season_item,
                season_group.dir_paths[0] if season_group.dir_paths
                else season_path, "season")
            _enforce_image_policy(season_item, existing_season, policy)
            season_item["_confidence"] = _confidence_to_write(
                series_conf.get(group.key), existing_season)
            season_items.append(season_item)
            season_keys.append((group.key, season_no))
            await _tick()
    season_ids: dict[tuple[str, int], int] = {}
    for start in range(0, len(season_items), batch_size):
        await _pause_point()
        chunk = season_items[start:start + batch_size]
        confidences = [item.pop("_confidence") for item in chunk]
        ids = db.ms_upsert_items_batch(chunk)
        for key, item_id in zip(season_keys[start:start + batch_size], ids):
            season_ids[key] = item_id
        _write_match_confidences(db, list(zip(ids, confidences)))
        seen_paths.extend(str(item["path"]) for item in chunk)
    counts["seasons"] = len(season_items)

    # ---- 集与电影 ------------------------------------------------------
    playable: list[dict] = []
    playable_subs: list[list[dict]] = []
    playable_conf: list[float | None] = []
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
                        image_size_mode=ctx.image_size_mode, webp=ctx.image_webp,
                        want_poster=image_policy_allows(
                            policy, "primary", "tmdb"),
                        want_backdrop=False)
                    if poster:
                        counts["images"] += 1
                hint_id = (int(group.hint["tmdb_id"])
                           if group.hint and group.hint.get("tmdb_id")
                           else None)
                ep_item = {
                    "library_id": library_id,
                    "parent_id": season_ids.get((group.key, season_no)),
                    "type": "episode",
                    "name": ep_name,
                    "sort_name": f"S{season_no:02d}E{ep_no:02d} {ep_name}",
                    "year": meta.year if meta else group.year,
                    "tmdb_id": meta.tmdb_id if meta else hint_id,
                    "overview": ep_meta.overview if ep_meta else "",
                    "poster_path": poster, "backdrop_path": "",
                    "logo_path": "", "thumb_path": "",
                    "path": info.path,
                    "source_path": await _resolve_source(info.path),
                    "season_no": season_no, "episode_no": ep_no,
                    "runtime_ticks": _runtime_ticks(runtime_min),
                    "genres": meta.genres if meta else [],
                    **_cloud_fields(info.path),
                }
                existing_ep = existing_by_path.get(info.path)
                if _preserve_existing_metadata(
                        ep_item, existing_ep, meta_ok=meta is not None,
                        name_fallback=not (ep_meta and ep_meta.name),
                        backdrop=False):
                    counts["preserved"] += 1
                _apply_local_meta(ep_item, info.path, "episode")
                _enforce_image_policy(ep_item, existing_ep, policy)
                playable.append(ep_item)
                playable_conf.append(_confidence_to_write(
                    series_conf.get(group.key), existing_ep))
                playable_subs.append(_subs_for(info.path))
                counts["episodes"] += 1
                await _tick()
    for info in movies:
        meta = await meta_cache.movie(info.hint, info.parsed)
        poster, backdrop = await fetch_poster_backdrop(
            meta, images_dir, downloader=ctx.image_downloader,
            download=ctx.download_images, fallback_key=info.path,
            image_size_mode=ctx.image_size_mode, webp=ctx.image_webp,
            want_poster=image_policy_allows(policy, "primary", "tmdb"),
            want_backdrop=image_policy_allows(policy, "backdrop", "tmdb"))
        logo, thumb = await fetch_logo_thumb(
            meta, images_dir, downloader=ctx.image_downloader,
            download=ctx.download_images, fallback_key=info.path,
            image_size_mode=ctx.image_size_mode, webp=ctx.image_webp,
            want_logo=image_policy_allows(policy, "logo", "tmdb"),
            want_thumb=image_policy_allows(policy, "thumb", "tmdb"))
        if poster or backdrop or logo or thumb:
            counts["images"] += 1
        movie_item = {
            "library_id": library_id, "parent_id": None, "type": "movie",
            "name": (meta.title if meta and meta.title
                     else info.parsed.title or Path(info.path).stem),
            "year": (meta.year if meta and meta.year else info.parsed.year),
            "tmdb_id": meta.tmdb_id if meta else (
                int(info.hint["tmdb_id"])
                if info.hint and info.hint.get("tmdb_id") else None),
            "overview": meta.overview if meta else "",
            "poster_path": poster, "backdrop_path": backdrop,
            "logo_path": logo, "thumb_path": thumb,
            "path": info.path,
            "source_path": await _resolve_source(info.path),
            "runtime_ticks": _runtime_ticks(meta.runtime_minutes if meta else 0),
            "genres": meta.genres if meta else [],
            **_discovery_fields(meta),
            **_cloud_fields(info.path),
        }
        existing_movie = existing_by_path.get(info.path)
        if _preserve_existing_metadata(
                movie_item, existing_movie, meta_ok=meta is not None,
                name_fallback=not (meta and meta.title)):
            counts["preserved"] += 1
        _apply_local_meta(movie_item, info.path, "movie")
        _enforce_image_policy(movie_item, existing_movie, policy)
        playable.append(movie_item)
        playable_conf.append(_confidence_to_write(
            match_confidence_for(info.hint, meta, info.parsed.title,
                                 info.parsed.year),
            existing_movie))
        playable_subs.append(_subs_for(info.path))
        if meta is not None and meta.people_fetched:
            movie_people.append((len(playable) - 1, meta))
        await _store_collection(db, meta, ctx, images_dir)
        counts["movies"] += 1
        await _tick()

    subtitle_mapping: dict[int, list[dict]] = {}
    playable_ids: list[int] = []
    for start in range(0, len(playable), batch_size):
        await _pause_point()
        chunk = playable[start:start + batch_size]
        ids = db.ms_upsert_items_batch(chunk)
        _write_match_confidences(
            db, list(zip(ids, playable_conf[start:start + batch_size])))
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
        except ScanCancelledError:
            raise
        except Exception:
            logger.debug("扫描进度回调失败", exc_info=True)
    await _pause_point()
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
    on_progress: Any = None, force_full: bool = False,
    should_cancel: Any = None, subtree: str | None = None,
    pause_checkpoint: Any = None,
) -> dict:
    """扫描单个根并立即入库（流水线的一段）。

    ``listing`` 非空走 API 列表（光鸭），否则挂载遍历；挂载根
    不存在时返回 status=skipped（不抛错，条目保留）。返回含
    seen_paths/playable_ids/subtitle_mapping 与计数，供编排层
    汇总后统一做删除/缺失标记。

    ``subtree`` 为根内子树（目录/单文件）：挂载根只遍历子树
    （子树已消失但根仍在时空清单入库，删除作用域由编排层
    限定为子树），API 列举按子树过滤；分组仍按库根相对
    路径。``pause_checkpoint`` 为暂停等待回调（逐条/逐批）。
    """
    root = str(root).rstrip("/")
    subtree = str(subtree or "").rstrip("/") or None
    ensure_match_confidence_column(db)
    ensure_image_columns(db)
    ensure_library_scan_columns(db)
    if pause_checkpoint is not None:
        await pause_checkpoint()
    if should_cancel is not None and should_cancel():
        raise ScanCancelledError("扫描已取消")
    subtree_missing = False
    if listing is not None:
        media_files = sorted(str(p) for p in listing.media_files)
        dir_subtitles = {
            str(k): list(v) for k, v in (listing.subtitles or {}).items()}
        file_meta = dict(listing.file_meta or {})
        dir_meta_files = {
            str(k): list(v)
            for k, v in (getattr(listing, "meta_files", None) or {}).items()}
        if subtree:
            media_files, dir_subtitles, dir_meta_files, file_meta = \
                _filter_listing_to_subtree(
                    media_files, dir_subtitles, dir_meta_files,
                    file_meta, subtree)
            subtree_missing = not media_files
    else:
        root_path = Path(root)
        if not root_path.is_dir():
            return {"status": "skipped", "root": root,
                    "subtree": subtree or "",
                    "error": f"媒体库根路径不存在已跳过（该根条目保留）：{root}",
                    "seen_paths": [], "playable_ids": [],
                    "subtitle_mapping": {}, "scanned_files": 0}
        if subtree:
            media_files, dir_subtitles, dir_meta_files, \
                subtree_missing = _walk_subtree(root_path, subtree)
        else:
            media_files, dir_subtitles, dir_meta_files = \
                _walk_library(root_path)
        file_meta = {}
    if pause_checkpoint is not None:
        await pause_checkpoint()
    if should_cancel is not None and should_cancel():
        raise ScanCancelledError("扫描已取消")
    if on_progress is not None:
        try:
            on_progress(root, "upsert", 0)
        except ScanCancelledError:
            raise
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
        on_progress=on_progress, force_full=bool(force_full),
        should_cancel=should_cancel,
        pause_checkpoint=pause_checkpoint,
        image_policy=normalize_image_policy(
            library.get("image_policy_json",
                        library.get("image_policy"))))
    result = await _upsert_root_files(
        ctx, root, media_files, dir_subtitles, file_meta, listing,
        dir_meta_files=dir_meta_files)
    result["status"] = "done"
    result["root"] = root
    result["subtree"] = subtree or ""
    result["subtree_missing"] = bool(subtree_missing)
    result["force_full"] = bool(force_full)
    result["meta_failures"] = int(ctx.meta_cache.failures)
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
    同剧的剧/季行不会被单根作用域误伤。局部扫描时
    mount_roots/api_roots 传子树路径即把删除判定限定在
    子树内（子树外条目不标记不删除）。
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
    on_progress: Any = None, force_full: bool = False,
    should_cancel: Any = None, subtree: str | None = None,
    pause_checkpoint: Any = None,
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
    ``force_full`` 逐文件重取 API 源（目录快照绕过由调用方
    列举时决定）；``should_cancel`` 命中抛 ScanCancelledError
    且不做删除收尾。报告含 force_full/meta_failures/preserved。
    ``subtree`` 非空时只扫含该子树的根、删除作用域限定子树。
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
        "folders": 0, "videos": 0,
        "subtitles": 0, "deleted": 0, "missing_pending": 0, "images": 0,
        "meta_failures": 0, "preserved": 0, "nfo": 0,
            "local_images": 0, "cloud_meta_files": 0,
        "force_full": bool(force_full),
        "subtree": str(subtree or "").rstrip("/"),
        "roots_scanned": [], "roots_skipped": [],
        "errors": [], "duration_sec": 0.0,
    }
    subtree = str(subtree or "").rstrip("/") or None
    if subtree:
        roots = [r for r in roots if _path_in_subtree(subtree, r)]
        if not roots:
            report["status"] = "error"
            report["errors"].append(f"子树不在媒体库根目录下：{subtree}")
            return report
        roots = [max(roots, key=len)]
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
    mount_scopes: list[str] = []
    api_scopes: list[str] = []
    seen_paths: list[str] = []
    playable_ids: list[int] = []
    subtitle_mapping: dict[int, list[dict]] = {}
    series_id_set: set[int] = set()
    season_id_set: set[int] = set()
    for root in ordered_roots:
        if pause_checkpoint is not None:
            await pause_checkpoint()
        if should_cancel is not None and should_cancel():
            raise ScanCancelledError("扫描已取消")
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
            existing_index=existing_index, on_progress=on_progress,
            force_full=bool(force_full), should_cancel=should_cancel,
            subtree=subtree, pause_checkpoint=pause_checkpoint)
        if result.get("status") == "skipped":
            report["roots_skipped"].append(root)
            report["errors"].append(str(result.get("error") or root))
            continue
        if listing is not None:
            api_scanned_roots.append(root)
            api_scopes.append(subtree or root)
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
            mount_scopes.append(subtree or root)
        seen_paths.extend(result.get("seen_paths") or [])
        playable_ids.extend(result.get("playable_ids") or [])
        subtitle_mapping.update(result.get("subtitle_mapping") or {})
        report["scanned_files"] += int(result.get("scanned_files") or 0)
        # 剧/季跨根合并：按条目 id 去重计数，其余按文件计数
        series_id_set.update(result.get("series_ids") or [])
        season_id_set.update(result.get("season_ids") or [])
        for key in ("movies", "episodes", "folders", "videos",
                    "images", "subtitles",
                    "preserved", "nfo", "local_images",
                    "cloud_meta_files"):
            report[key] += int(result.get(key) or 0)
    report["meta_failures"] = int(meta_cache.failures)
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
    if pause_checkpoint is not None:
        await pause_checkpoint()
    if should_cancel is not None and should_cancel():
        raise ScanCancelledError("扫描已取消")
    if on_progress is not None:
        try:
            on_progress("", "deleting", len(seen_paths))
        except ScanCancelledError:
            raise
        except Exception:
            logger.debug("扫描进度回调失败", exc_info=True)
    deleted, pending = finalize_scan_deletions(
        db, library_id, seen_paths, mount_scopes,
        api_scopes, subtitle_mapping, playable_ids)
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
    batch_size: int = 500, force_full: bool = False,
    should_cancel: Any = None, subtree: str | None = None,
) -> dict:
    """同步扫描入口（无运行中事件循环时直接 asyncio.run）。"""
    coro = scan_library_async(
        db, library, data_dir, tmdb_client=tmdb_client,
        download_images=download_images, image_downloader=image_downloader,
        image_size_mode=image_size_mode, image_webp=image_webp,
        batch_size=batch_size, force_full=force_full,
        should_cancel=should_cancel, subtree=subtree)
    try:
        asyncio.get_running_loop()
    except RuntimeError:
        return asyncio.run(coro)
    # 已在事件循环内被同步调用：放到独立线程跑，避免嵌套 loop。
    import concurrent.futures

    with concurrent.futures.ThreadPoolExecutor(max_workers=1) as pool:
        return pool.submit(asyncio.run, coro).result()
