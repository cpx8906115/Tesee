"""Emby 数据迁移导入器：只读 library.db，把媒体库/条目/播放状态/
图片/片头标记/外挂字幕迁入 Tesee 媒体服务端（替代 embyserver 容器）。

支持两种布局（schema 发现后分派，报告 schema.layout 注明）：
- ``mediaitems48``：Emby 4.8 真实布局（MediaItems 整数 type 代码 +
  guid 16 字节 BLOB + ItemLinks2 库链接定归属/根路径（祖先链不含
  type4 库）+ 整数 UserDataKeyId 关联播放状态 + Chapters3 +
  ItemLinks2 流派 + MediaStreams2 字幕），见 ``_analyze_mediaitems48``。
- ``typedbaseitems``：旧/通用布局（TypedBaseItems + data JSON）。

兼容策略：先做 schema 发现（sqlite_master + PRAGMA table_info），
字段缺失时降级跳过并记入报告 warnings，不硬编码单一 schema：

- ``TypedBaseItems``：guid（文本/16 字节 blob、带/不带连字符）、
  type（.NET 全类型名）、data（条目 JSON blob，Overview/Genres 等
  可能只在这里）、Name/Path/ParentId/TopParentId/IndexNumber/
  ParentIndexNumber/ProductionYear/PremiereDate/RunTimeTicks/
  CommunityRating/OfficialRating、ProviderIds（"Tmdb=123|..." 串
  或 JSON）、SeriesName/ShowId、IsVirtualItem（虚拟条目跳过）。
- ``ItemValues``：流派兜底（优先 data JSON 的 Genres）。
- ``UserDatas``：播放状态；用户名不在 library.db，可选
  ``auth_db_path`` 指向 authentication.db 的 Users 表读映射，
  读不到时按 target_user 或 "emby-import" 建用户。
- ``Chapters``：片头标记（MarkerType 枚举或 Name，神医助手标记
  带 #SA 后缀如 IntroStart#SA），写入 intro_*/credits_* 列。
- ``MediaStreams``：StreamType=Subtitle 的外挂字幕行导入关联。
- 媒体库：CollectionFolder 条目与 VirtualFolders 表两种都探；
  CollectionType 探不到时按子条目类型推断并记 warning。

导入幂等：条目按 (library_id, path) 去重（同 TMDB 不同 path 视为
不同版本各自入库）；path 为空时才退到 tmdb_id+type+季集号去重
upsert，playstate 按 (user_id, item_id) upsert，可重复跑。
绝不写 Emby 原库（sqlite URI mode=ro + query_only）。
"""

from __future__ import annotations

import json
import os
import logging
import re
import shutil
import sqlite3
import uuid
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any
from urllib.parse import quote

from ..db import Database
from ..redia.strm import read_strm_source
from .scanner import subtitle_language
from .tmdb_meta import (
    download_image_result, fetch_poster_backdrop, is_oversized_image,
    normalize_image_size_mode, wrap_meta_client)

logger = logging.getLogger("mymedia.mediaserver.emby_import")

_POSTER_NAMES = ("poster.jpg", "folder.jpg", "cover.jpg", "poster.png",
                 "folder.png", "primary.jpg", "thumb.jpg")
_BACKDROP_NAMES = ("backdrop.jpg", "fanart.jpg", "backdrop0.jpg",
                   "backdrop1.jpg", "backdrop.png", "fanart.png",
                   "background.jpg")
_MARKER_INT_MAP = {
    1: "intro_start_ticks", 2: "intro_end_ticks",
    3: "credits_start_ticks",
}
_MARKER_NAME_MAP = {
    "introstart": "intro_start_ticks",
    "introend": "intro_end_ticks",
    "creditsstart": "credits_start_ticks",
}


# ---------------------------------------------------------------------------
# 基础工具
# ---------------------------------------------------------------------------

def _open_ro(path: str | Path) -> sqlite3.Connection:
    uri = f"file:{quote(str(path))}?mode=ro"
    conn = sqlite3.connect(uri, uri=True, timeout=10.0)
    conn.row_factory = sqlite3.Row
    try:
        conn.execute("PRAGMA query_only=ON")
    except sqlite3.Error:
        pass
    return conn


def _discover(conn: sqlite3.Connection) -> dict[str, list[str]]:
    tables: dict[str, list[str]] = {}
    rows = conn.execute(
        "SELECT name FROM sqlite_master WHERE type='table'").fetchall()
    for row in rows:
        name = str(row[0])
        cols = conn.execute(f"PRAGMA table_info({name})").fetchall()
        tables[name] = [str(c[1]) for c in cols]
    return tables


def _table(tables: dict[str, list[str]], *names: str) -> str | None:
    lowered = {k.lower(): k for k in tables}
    for name in names:
        found = lowered.get(name.lower())
        if found:
            return found
    return None


def _col(row: dict, *names: str) -> Any:
    lowered = {str(k).lower(): v for k, v in row.items()}
    for name in names:
        value = lowered.get(name.lower())
        if value is not None and value != "":
            return value
    return None


def _rows(conn: sqlite3.Connection, table: str) -> list[dict]:
    try:
        return [dict(r) for r in conn.execute(f"SELECT * FROM {table}").fetchall()]
    except sqlite3.Error:
        return []


def canonical_guid(value: Any) -> str:
    """GUID 归一化为 32 位小写无连字符形态（文本/blob/整数引用兼容）。"""
    if value is None:
        return ""
    if isinstance(value, (bytes, bytearray)):
        raw = bytes(value)
        if len(raw) == 16:
            try:
                return uuid.UUID(bytes_le=raw).hex
            except Exception:
                return raw.hex()
        try:
            return canonical_guid(raw.decode("utf-8", errors="ignore"))
        except Exception:
            return ""
    text = str(value).strip().strip("{}").lower()
    if not text:
        return ""
    nodash = text.replace("-", "")
    if re.fullmatch(r"[0-9a-f]{32}", nodash):
        return nodash
    return text


def _guid_forms(value: Any) -> list[str]:
    """同一 GUID 的目录名候选形态（无连字符/带连字符/原样/大小写）。"""
    canon = canonical_guid(value)
    forms: list[str] = []
    if canon:
        forms.append(canon)
        if re.fullmatch(r"[0-9a-f]{32}", canon):
            forms.append(str(uuid.UUID(hex=canon)))
            forms.append(canon.upper())
    raw = str(value or "").strip()
    if raw and raw not in forms:
        forms.append(raw)
    return forms


def _parse_json_blob(value: Any) -> dict:
    if isinstance(value, dict):
        return value
    if isinstance(value, (bytes, bytearray)):
        try:
            value = bytes(value).decode("utf-8", errors="ignore")
        except Exception:
            return {}
    if not isinstance(value, str) or not value.strip():
        return {}
    try:
        parsed = json.loads(value)
    except (TypeError, ValueError):
        return {}
    return parsed if isinstance(parsed, dict) else {}


def _parse_provider_ids(value: Any, data: dict) -> dict[str, str]:
    providers: dict[str, str] = {}
    raw = value
    if isinstance(raw, (bytes, bytearray)):
        raw = bytes(raw).decode("utf-8", errors="ignore")
    if isinstance(raw, dict):
        providers.update({str(k): str(v) for k, v in raw.items()})
    elif isinstance(raw, str) and raw.strip():
        text = raw.strip()
        if text.startswith("{"):
            parsed = _parse_json_blob(text)
            providers.update({str(k): str(v) for k, v in parsed.items()})
        else:
            for part in re.split(r"[|;]", text):
                if "=" in part:
                    key, val = part.split("=", 1)
                elif ":" in part:
                    key, val = part.split(":", 1)
                else:
                    continue
                providers[key.strip()] = val.strip()
    data_providers = data.get("ProviderIds") if isinstance(data, dict) else None
    if isinstance(data_providers, dict):
        for key, val in data_providers.items():
            providers.setdefault(str(key), str(val))
    return providers


def _tmdb_id_from(providers: dict[str, str]) -> int | None:
    for key, val in providers.items():
        if key.strip().lower() in ("tmdb", "themoviedb", "tmdbid"):
            digits = re.search(r"\d+", str(val))
            if digits:
                return int(digits.group(0))
    return None


def _year_from(value: Any) -> int | None:
    if value is None:
        return None
    if isinstance(value, (int, float)) and 1900 <= int(value) <= 2100:
        return int(value)
    m = re.match(r"(\d{4})", str(value))
    return int(m.group(1)) if m else None


def _emby_datetime(value: Any) -> str:
    """Emby 时间（ISO 串 / .NET ticks / epoch）-> ISO 字符串。"""
    if value is None or value == "":
        return ""
    if isinstance(value, (int, float)):
        number = float(value)
        if number > 1e16:  # .NET ticks（100ns，自 0001-01-01）
            try:
                dt = datetime(1, 1, 1, tzinfo=timezone.utc) + timedelta(
                    microseconds=number / 10)
                return dt.isoformat(timespec="seconds")
            except (OverflowError, ValueError):
                return ""
        if number > 1e9:  # epoch 秒/毫秒
            seconds = number / 1000 if number > 1e12 else number
            try:
                return datetime.fromtimestamp(
                    seconds, tz=timezone.utc).isoformat(timespec="seconds")
            except (OverflowError, ValueError, OSError):
                return ""
        return ""
    text = str(value).strip()
    try:
        dt = datetime.fromisoformat(text.replace("Z", "+00:00"))
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        return dt.astimezone(timezone.utc).isoformat(timespec="seconds")
    except ValueError:
        return text


def _truthy(value: Any) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, (int, float)):
        return value != 0
    return str(value or "").strip().lower() in ("1", "true", "yes")


def _marker_field(marker_type: Any, name: Any) -> str | None:
    """章节标记 -> intro/credits 列名（整数枚举或名称，含 #SA 后缀）。"""
    if isinstance(marker_type, (int, float)):
        return _MARKER_INT_MAP.get(int(marker_type))
    type_text = str(marker_type or "").strip().lower().replace(" ", "")
    if type_text in _MARKER_NAME_MAP:
        return _MARKER_NAME_MAP[type_text]
    name_text = str(name or "").strip()
    if name_text.endswith("#SA"):
        name_text = name_text[:-3]
    name_key = name_text.strip().lower().replace(" ", "")
    return _MARKER_NAME_MAP.get(name_key)


def _item_type(row: dict, data: dict) -> str:
    raw_type = str(_col(row, "type", "Type") or data.get("Type") or "")
    lowered = raw_type.lower()
    if "collectionfolder" in lowered or lowered == "collectionfolder":
        return "library"
    if lowered.endswith("movie") or ".movies.movie" in lowered:
        return "movie"
    if lowered.endswith("series") or ".tv.series" in lowered:
        return "series"
    if lowered.endswith("season") or ".tv.season" in lowered:
        return "season"
    if lowered.endswith("episode") or ".tv.episode" in lowered:
        return "episode"
    simple = str(data.get("Type") or "").strip().lower()
    if simple in ("movie", "series", "season", "episode"):
        return simple
    if simple == "collectionfolder":
        return "library"
    return ""


def _genres_from(row: dict, data: dict, item_values: dict[str, list[dict]],
                 guid: str) -> list[str]:
    genres: list[str] = []
    raw = data.get("Genres")
    if isinstance(raw, list):
        for entry in raw:
            if isinstance(entry, dict):
                name = str(entry.get("Name") or entry.get("name") or "")
            else:
                name = str(entry or "")
            if name and name not in genres:
                genres.append(name)
    if genres:
        return genres
    for value_row in item_values.get(guid, []):
        type_value = _col(value_row, "Type", "type")
        value = str(_col(value_row, "Value", "value") or "")
        clean = str(_col(value_row, "CleanValue", "cleanvalue") or "")
        type_text = str(type_value or "").lower()
        # ItemValues 的 Type 为枚举：字符串含 genre 或数值型时按值形态兜底
        # （流派值是短文本且不像年份/评分；无法确证时只收字符串型 Genre）
        if "genre" in type_text and value and value not in genres:
            genres.append(value)
        elif clean and value and "genre" in type_text:
            genres.append(value)
    return genres


# ---------------------------------------------------------------------------
# 图片定位
# ---------------------------------------------------------------------------

def _metadata_roots(
    emby_db_path: str | Path, metadata_dir: str | None
) -> list[Path]:
    candidates: list[Path] = []
    if metadata_dir:
        base = Path(metadata_dir)
        candidates.extend([
            base, base / "metadata", base / "library",
            base / "metadata" / "library",
        ])
    db_path = Path(emby_db_path)
    candidates.extend([
        db_path.parent / "metadata",
        db_path.parent.parent / "metadata",
        db_path.parent / "metadata" / "library",
        db_path.parent.parent / "metadata" / "library",
    ])
    roots: list[Path] = []
    for candidate in candidates:
        if candidate.is_dir() and candidate not in roots:
            roots.append(candidate)
    return roots


def _build_image_index(roots: list[Path]) -> dict[str, Path]:
    """索引 metadata 下的条目目录：{guid 归一化: 目录}（含分片与 livetv）。"""
    index: dict[str, Path] = {}
    for root in roots:
        scan_roots = [root]
        for sub in ("library", "livetv"):
            if (root / sub).is_dir():
                scan_roots.append(root / sub)
        for scan_root in scan_roots:
            try:
                entries = list(os.scandir(scan_root))
            except OSError:
                continue
            for entry in entries:
                if not entry.is_dir():
                    continue
                name = entry.name
                # 分片目录（2 字符）再深入一层
                if len(name) == 2:
                    try:
                        for child in os.scandir(entry.path):
                            if child.is_dir():
                                index.setdefault(
                                    canonical_guid(child.name), Path(child.path))
                    except OSError:
                        continue
                else:
                    index.setdefault(canonical_guid(name), Path(entry.path))
    return index


def _find_item_images(
    index: dict[str, Path], guid: str,
    extra_guids: tuple[str, ...] | list[str] = (),
) -> tuple[Path | None, Path | None]:
    directory = None
    for candidate in (guid, *extra_guids):
        directory = index.get(canonical_guid(candidate))
        if directory is not None:
            break
    if directory is None:
        return None, None
    poster = backdrop = None
    try:
        files = {p.name.lower(): p for p in directory.iterdir() if p.is_file()}
    except OSError:
        return None, None
    for name in _POSTER_NAMES:
        if name in files:
            poster = files[name]
            break
    for name in _BACKDROP_NAMES:
        if name in files:
            backdrop = files[name]
            break
    return poster, backdrop


# ---------------------------------------------------------------------------
# 分析（plan）构建
# ---------------------------------------------------------------------------

def _load_auth_users(auth_db_path: str | None,
                     emby_db_path: str | Path) -> dict[str, str]:
    """authentication.db Users 表 -> {UserId 归一化: 用户名}。"""
    candidates: list[Path] = []
    if auth_db_path:
        candidates.append(Path(auth_db_path))
    db_path = Path(emby_db_path)
    candidates.extend([
        db_path.parent / "authentication.db",
        db_path.parent.parent / "authentication.db",
    ])
    for candidate in candidates:
        if not candidate.is_file():
            continue
        try:
            conn = _open_ro(candidate)
        except sqlite3.Error:
            continue
        try:
            tables = _discover(conn)
            users_table = _table(tables, "Users", "User")
            if users_table is None:
                continue
            mapping: dict[str, str] = {}
            for row in _rows(conn, users_table):
                user_id = _col(row, "Id", "id", "UserId", "guid")
                name = _col(row, "Name", "name", "Username")
                if user_id is not None and name:
                    mapping[canonical_guid(user_id)] = str(name)
                    mapping[str(user_id)] = str(name)
            if mapping:
                return mapping
        except sqlite3.Error:
            continue
        finally:
            conn.close()
    return {}


def _analyze(
    emby_db_path: str, metadata_dir: str | None = None,
    auth_db_path: str | None = None,
) -> dict:
    """只读分析 Emby 库，构建导入计划与 dry-run 报告。"""
    warnings: list[str] = []
    unmapped: dict[str, list[str]] = {}

    def _unmapped(reason: str, example: str) -> None:
        examples = unmapped.setdefault(reason, [])
        if len(examples) < 5:
            examples.append(example)

    conn = _open_ro(emby_db_path)
    try:
        tables = _discover(conn)
        if _table(tables, "MediaItems") is not None:
            conn.close()
            return _analyze_mediaitems48(
                emby_db_path, metadata_dir, auth_db_path)
        items_table = _table(tables, "TypedBaseItems", "BaseItems", "Items")
        if items_table is None:
            return {
                "report": {
                    "libraries": [],
                    "totals": {"movies": 0, "series": 0, "seasons": 0,
                               "episodes": 0, "playstates": 0,
                               "images_found": 0, "images_missing": 0,
                               "images_local": 0, "images_downloaded": 0,
                               "images_failed": 0, "images_replaced": 0,
                               "images_replacement_failed": 0,
                               "image_bytes_reclaimed": 0},
                    "unmapped": [{"reason": "no_items_table", "examples": []}],
                    "warnings": [
                        "未找到 MediaItems 或 TypedBaseItems 表，无法导入"],
                    "schema": {"tables": sorted(tables), "layout": "unknown"},
                },
                "libraries": [], "items": [], "playstates": [],
                "chapters": {}, "subtitles": {}, "users": {},
            }
        item_rows = _rows(conn, items_table)
        values_table = _table(tables, "ItemValues")
        item_values: dict[str, list[dict]] = {}
        if values_table:
            for row in _rows(conn, values_table):
                item_ref = _col(row, "ItemId", "itemid")
                item_values.setdefault(canonical_guid(item_ref), []).append(row)
        userdatas_table = _table(tables, "UserDatas", "UserData")
        userdata_rows = _rows(conn, userdatas_table) if userdatas_table else []
        if not userdatas_table:
            warnings.append("未找到 UserDatas 表，播放状态未导入")
        chapters_table = _table(tables, "Chapters")
        chapter_rows = _rows(conn, chapters_table) if chapters_table else []
        streams_table = _table(tables, "MediaStreams")
        stream_rows = _rows(conn, streams_table) if streams_table else []
        virtual_table = _table(tables, "VirtualFolders", "VirtualFolder")
        virtual_rows = _rows(conn, virtual_table) if virtual_table else []
    finally:
        conn.close()

    auth_users = _load_auth_users(auth_db_path, emby_db_path)
    roots = _metadata_roots(emby_db_path, metadata_dir)
    image_index = _build_image_index(roots) if roots else {}
    if not roots:
        warnings.append("未找到 Emby metadata 目录，图片将回退 TMDB 抓取")

    # 条目索引：guid 与整数 Id 两种引用形态
    by_guid: dict[str, dict] = {}
    by_int: dict[int, dict] = {}
    parsed_items: dict[str, dict] = {}
    for row in item_rows:
        data = _parse_json_blob(_col(row, "data", "Data"))
        guid = canonical_guid(_col(row, "guid", "Guid", "Id", "id"))
        if not guid:
            _unmapped("no_guid", str(_col(row, "Name") or "?"))
            continue
        entry = {
            "row": row, "data": data, "guid": guid,
            "type": _item_type(row, data),
            "name": str(_col(row, "Name") or data.get("Name") or ""),
            "path": str(_col(row, "Path") or data.get("Path") or ""),
        }
        by_guid[guid] = entry
        parsed_items[guid] = entry
        int_id = _col(row, "Id", "id")
        if isinstance(int_id, int):
            by_int[int_id] = entry

    def _resolve(ref: Any) -> dict | None:
        if ref is None or ref == "":
            return None
        if isinstance(ref, int) and ref in by_int:
            return by_int[ref]
        canon = canonical_guid(ref)
        if canon in by_guid:
            return by_guid[canon]
        text = str(ref)
        if text.isdigit() and int(text) in by_int:
            return by_int[int(text)]
        return None

    # ---- 媒体库 ----------------------------------------------------------
    library_specs: list[dict] = []
    folder_to_libraries: dict[str, list[dict]] = {}

    def _collection_type(entry: dict) -> str:
        data = entry["data"]
        candidates = [
            data.get("CollectionType"),
            (data.get("LibraryOptions") or {}).get("CollectionType")
            if isinstance(data.get("LibraryOptions"), dict) else None,
            _col(entry["row"], "CollectionType"),
        ]
        for value in candidates:
            text = str(value or "").strip().lower()
            if text in ("movies", "tvshows"):
                return text
            if text:
                return "mixed"
        for value_row in item_values.get(entry["guid"], []):
            value = str(_col(value_row, "Value") or "").strip().lower()
            if value in ("movies", "tvshows"):
                return value
        return ""

    def _library_paths(entry: dict) -> list[str]:
        paths: list[str] = []
        if entry["path"]:
            paths.append(entry["path"])
        data = entry["data"]
        options = data.get("LibraryOptions") or {}
        if isinstance(options, dict):
            for info in options.get("PathInfos") or []:
                if isinstance(info, dict) and info.get("Path"):
                    paths.append(str(info["Path"]))
        for raw in data.get("Locations") or []:
            paths.append(str(raw))
        seen: list[str] = []
        for path in paths:
            if path and path not in seen:
                seen.append(path)
        return seen

    virtual_by_name: dict[str, dict] = {}
    for vrow in virtual_rows:
        vname = str(_col(vrow, "Name") or "")
        if vname:
            virtual_by_name[vname.lower()] = vrow

    for entry in parsed_items.values():
        if entry["type"] != "library":
            continue
        name = entry["name"] or "媒体库"
        paths = _library_paths(entry)
        vrow = virtual_by_name.get(name.lower())
        if vrow is not None:
            vpaths = _col(vrow, "Locations", "Path", "Paths")
            if isinstance(vpaths, str) and vpaths.strip().startswith("["):
                try:
                    paths = [str(p) for p in json.loads(vpaths)] or paths
                except (TypeError, ValueError):
                    pass
            elif vpaths:
                paths = [str(vpaths)]
            vtype = str(_col(vrow, "CollectionType") or "").strip().lower()
            collection_type = vtype if vtype in ("movies", "tvshows") else ""
        else:
            collection_type = _collection_type(entry)
        if not paths:
            _unmapped("library_no_path", name)
            warnings.append(f"媒体库「{name}」未探到路径，已跳过")
            continue
        specs = []
        for path in paths:
            spec = {
                "name": name, "path": path,
                "mapped_type": collection_type or "",
                "folder_guid": entry["guid"],
            }
            library_specs.append(spec)
            specs.append(spec)
        folder_to_libraries[entry["guid"]] = specs
    if virtual_rows and not folder_to_libraries:
        for vrow in virtual_rows:
            name = str(_col(vrow, "Name") or "媒体库")
            vtype = str(_col(vrow, "CollectionType") or "").strip().lower()
            raw_paths = _col(vrow, "Locations", "Path", "Paths")
            paths = []
            if isinstance(raw_paths, str) and raw_paths.strip().startswith("["):
                try:
                    paths = [str(p) for p in json.loads(raw_paths)]
                except (TypeError, ValueError):
                    paths = []
            elif raw_paths:
                paths = [str(raw_paths)]
            for path in paths:
                library_specs.append({
                    "name": name, "path": path,
                    "mapped_type": vtype if vtype in ("movies", "tvshows") else "",
                    "folder_guid": "",
                })

    def _library_for(entry: dict) -> dict | None:
        top = _resolve(_col(entry["row"], "TopParentId", "topparentid"))
        candidates: list[dict] = []
        if top is not None and top["guid"] in folder_to_libraries:
            candidates = folder_to_libraries[top["guid"]]
        if not candidates:
            # 沿父级链向上找 CollectionFolder
            current: dict | None = entry
            for _ in range(6):
                if current is None:
                    break
                parent = _resolve(_col(current["row"], "ParentId"))
                if parent is None:
                    break
                if parent["guid"] in folder_to_libraries:
                    candidates = folder_to_libraries[parent["guid"]]
                    break
                current = parent
        if not candidates:
            # 按路径前缀匹配任意库
            candidates = [
                spec for spec in library_specs
                if entry["path"] and entry["path"].startswith(spec["path"])]
        if not candidates:
            return None
        for spec in candidates:
            if entry["path"] and entry["path"].startswith(spec["path"]):
                return spec
        return candidates[0]

    # 推断缺失的 CollectionType
    child_types: dict[str, set[str]] = {}
    for entry in parsed_items.values():
        if entry["type"] in ("movie", "series", "season", "episode"):
            spec = _library_for(entry)
            if spec is not None:
                child_types.setdefault(spec["path"], set()).add(entry["type"])
    for spec in library_specs:
        if spec["mapped_type"]:
            continue
        types = child_types.get(spec["path"], set())
        if types & {"series", "episode"}:
            spec["mapped_type"] = "tvshows"
        elif types == {"movie"}:
            spec["mapped_type"] = "movies"
        else:
            spec["mapped_type"] = "mixed"
        warnings.append(
            f"媒体库「{spec['name']}」未探到 CollectionType，"
            f"按子条目类型推断为 {spec['mapped_type']}")

    # ---- 条目 --------------------------------------------------------------
    plan_items: list[dict] = []
    totals = {"movies": 0, "series": 0, "seasons": 0, "episodes": 0,
              "playstates": 0, "images_found": 0, "images_missing": 0,
              "images_local": 0, "images_downloaded": 0, "images_failed": 0,
              "images_replaced": 0, "images_replacement_failed": 0,
              "image_bytes_reclaimed": 0}
    for entry in parsed_items.values():
        item_type = entry["type"]
        if item_type == "library":
            continue
        if not item_type:
            _unmapped("unknown_type", entry["name"] or entry["guid"])
            continue
        row, data = entry["row"], entry["data"]
        if _truthy(_col(row, "IsVirtualItem")) or _truthy(data.get("IsVirtualItem")):
            _unmapped("virtual_item", entry["name"] or entry["guid"])
            continue
        spec = _library_for(entry)
        if spec is None:
            _unmapped("no_library", entry["name"] or entry["path"])
            continue
        providers = _parse_provider_ids(_col(row, "ProviderIds"), data)
        tmdb_id = _tmdb_id_from(providers)
        year = _year_from(
            _col(row, "ProductionYear") or data.get("ProductionYear")
            or _col(row, "PremiereDate") or data.get("PremiereDate"))
        runtime = _col(row, "RunTimeTicks") or data.get("RunTimeTicks") or 0
        try:
            runtime_ticks = int(float(runtime))
        except (TypeError, ValueError):
            runtime_ticks = 0
        rating = _col(row, "CommunityRating")
        if rating is None:
            rating = data.get("CommunityRating")
        try:
            community_rating = float(rating) if rating is not None else None
        except (TypeError, ValueError):
            community_rating = None
        path = entry["path"]
        if item_type in ("movie", "episode") and not path:
            _unmapped("no_path", entry["name"] or entry["guid"])
            continue
        if not path:
            path = f"emby-import://{entry['guid']}"
        source_path = ""
        if item_type in ("movie", "episode"):
            if path.lower().endswith(".strm"):
                source_path = read_strm_source(path)
            else:
                source_path = path
        poster_file, backdrop_file = _find_item_images(
            image_index, entry["guid"])
        if item_type in ("movie", "series", "episode"):
            if poster_file or backdrop_file:
                totals["images_found"] += 1
            else:
                totals["images_missing"] += 1
        totals["images_local"] += bool(poster_file) + bool(backdrop_file)
        plan_items.append({
            "guid": entry["guid"],
            "library_path": spec["path"],
            "type": item_type,
            "name": entry["name"],
            "path": path,
            "source_path": source_path,
            "year": year,
            "tmdb_id": tmdb_id,
            "overview": str(
                _col(row, "Overview") or data.get("Overview") or ""),
            "genres": _genres_from(row, data, item_values, entry["guid"]),
            "community_rating": community_rating,
            "official_rating": str(
                _col(row, "OfficialRating")
                or data.get("OfficialRating") or ""),
            "runtime_ticks": runtime_ticks,
            "season_no": _to_int_or_none(
                _col(row, "ParentIndexNumber")
                if item_type == "episode"
                else _col(row, "IndexNumber")),
            "episode_no": _to_int_or_none(
                _col(row, "IndexNumber")) if item_type == "episode" else None,
            "parent_ref": _col(row, "ParentId"),
            "series_ref": _col(row, "SeriesId", "ShowId") or data.get("SeriesId"),
            "season_ref": _col(row, "SeasonId") or data.get("SeasonId"),
            "poster_file": str(poster_file) if poster_file else "",
            "backdrop_file": str(backdrop_file) if backdrop_file else "",
        })
        totals[{"movie": "movies", "series": "series",
                "season": "seasons", "episode": "episodes"}[item_type]] += 1

    # ---- 片头标记 ------------------------------------------------------------
    chapters: dict[str, dict[str, int]] = {}
    marker_count = 0

    for row in chapter_rows:
        item_entry = _resolve(_col(row, "ItemId", "itemid"))
        if item_entry is None:
            continue
        field_name = _marker_field(
            _col(row, "MarkerType"), _col(row, "Name"))
        if field_name is None:
            continue
        start = _col(row, "StartPositionTicks", "StartTicks")
        try:
            ticks = int(float(start))
        except (TypeError, ValueError):
            continue
        chapters.setdefault(item_entry["guid"], {})[field_name] = ticks
        marker_count += 1
    if not chapter_rows:
        warnings.append("未找到 Chapters 表或其为空，片头标记未导入")

    # ---- 字幕（MediaStreams 外挂行） -----------------------------------------
    subtitles: dict[str, list[dict]] = {}
    for row in stream_rows:
        stream_type = _col(row, "StreamType", "Type")
        is_subtitle = (
            (isinstance(stream_type, (int, float)) and int(stream_type) == 2)
            or str(stream_type or "").strip().lower() == "subtitle")
        if not is_subtitle:
            continue
        if not _truthy(_col(row, "IsExternal")):
            continue
        sub_path = str(_col(row, "Path") or "")
        if not sub_path:
            continue
        item_entry = _resolve(_col(row, "ItemId", "itemid"))
        if item_entry is None:
            continue
        codec = str(_col(row, "Codec") or "").lower()
        if not codec:
            codec = Path(sub_path).suffix.lower().lstrip(".")
        language = str(_col(row, "Language") or "")
        subtitles.setdefault(item_entry["guid"], []).append({
            "path": sub_path,
            "language": subtitle_language(language) or language,
            "codec": codec or "srt",
        })

    # ---- 播放状态 -------------------------------------------------------------
    playstates: list[dict] = []
    users_seen: dict[str, str] = {}
    for row in userdata_rows:
        item_entry = _resolve(_col(row, "ItemId", "itemid"))
        if item_entry is None:
            _unmapped("playstate_no_item", str(_col(row, "ItemId") or "?"))
            continue
        raw_user = _col(row, "UserId", "userid")
        username = (
            auth_users.get(canonical_guid(raw_user))
            or auth_users.get(str(raw_user or "")) or "")
        users_seen[canonical_guid(raw_user) or str(raw_user or "")] = username
        play_count = _to_int_or_none(_col(row, "PlayCount")) or 0
        position = _to_int_or_none(
            _col(row, "PlaybackPositionTicks", "PositionTicks")) or 0
        played_raw = _col(row, "Played", "IsPlayed")
        if played_raw is not None:
            played = _truthy(played_raw)
        else:
            played = play_count > 0 and position == 0
        playstates.append({
            "item_guid": item_entry["guid"],
            "user_ref": canonical_guid(raw_user) or str(raw_user or ""),
            "username": username,
            "position_ticks": position,
            "play_count": play_count,
            "played": played,
            "favorite": _truthy(_col(row, "IsFavorite")),
            "last_played_at": _emby_datetime(_col(row, "LastPlayedDate")),
        })
    totals["playstates"] = len(playstates)
    if userdata_rows and not auth_users:
        warnings.append(
            "未读到 authentication.db 用户名映射，播放状态将归入 "
            "target_user 或 emby-import 用户")

    library_report = []
    for spec in library_specs:
        count = sum(
            1 for item in plan_items if item["library_path"] == spec["path"])
        library_report.append({
            "name": spec["name"], "path": spec["path"],
            "mapped_type": spec["mapped_type"], "items": count,
        })
    report = {
        "libraries": library_report,
        "totals": totals,
        "unmapped": [
            {"reason": reason, "examples": examples}
            for reason, examples in sorted(unmapped.items())
        ],
        "warnings": warnings,
        "intro_markers": marker_count,
        "subtitle_streams": sum(len(v) for v in subtitles.values()),
        "schema": {"tables": sorted(tables), "layout": "typedbaseitems"},
    }
    return {
        "report": report,
        "libraries": library_specs,
        "items": plan_items,
        "playstates": playstates,
        "chapters": chapters,
        "subtitles": subtitles,
        "users": users_seen,
    }


def _to_int_or_none(value: Any) -> int | None:
    if value is None or value == "":
        return None
    try:
        return int(float(value))
    except (TypeError, ValueError):
        return None


# ---------------------------------------------------------------------------
# Emby 4.8 真实布局（MediaItems）
# ---------------------------------------------------------------------------

_MI48_TYPE_MAP = {5: "movie", 6: "series", 7: "season", 8: "episode"}
_MI48_IGNORE_TYPES = {1, 2, 21, 23, 29}  # root/聚合/流派/人物/工作室
_SUBTITLE_EXTS = {".srt", ".ass", ".ssa", ".vtt", ".sub"}
_VIDEO_EXTS = {
    ".mkv", ".mp4", ".avi", ".mov", ".wmv", ".flv", ".ts", ".m2ts",
    ".webm", ".rmvb", ".mpg", ".mpeg", ".m4v", ".iso",
}


def _select_cols(
    conn: sqlite3.Connection, table: str,
    tables: dict[str, list[str]], wanted: list[str],
) -> list[dict]:
    """按列名清单查表（大小写不敏感；缺失列以 NULL 补齐）。"""
    actual = {c.lower(): c for c in tables.get(table, [])}
    exprs = []
    for name in wanted:
        found = actual.get(name.lower())
        exprs.append(f'"{found}" AS "{name}"' if found else f'NULL AS "{name}"')
    try:
        return [dict(r) for r in conn.execute(
            f"SELECT {', '.join(exprs)} FROM {table}").fetchall()]
    except sqlite3.Error:
        return []


def _parse_images48(value: Any) -> dict[str, str]:
    """解析 MediaItems.Images：多图以 | 分隔，单图为 路径*tag*Type*宽*高*...。"""
    found: dict[str, str] = {}
    for chunk in str(value or "").split("|"):
        chunk = chunk.strip()
        if not chunk:
            continue
        parts = chunk.split("*")
        path = parts[0].strip()
        if not path:
            continue
        img_type = parts[2].strip().lower() if len(parts) > 2 else ""
        if img_type == "primary":
            found.setdefault("poster", path)
        elif img_type == "backdrop":
            found.setdefault("backdrop", path)
        elif not img_type and "poster" not in found and (
                path.startswith(("http://", "https://"))
                or Path(path).suffix.lower() in (".jpg", ".jpeg", ".png", ".webp")):
            found.setdefault("poster", path)
    return found


def _analyze_mediaitems48(
    emby_db_path: str, metadata_dir: str | None = None,
    auth_db_path: str | None = None,
) -> dict:
    """Emby 4.8 MediaItems 布局的只读分析（计划形状与旧布局一致）。"""
    warnings: list[str] = []
    unmapped: dict[str, list[str]] = {}

    def _unmapped(reason: str, example: str) -> None:
        examples = unmapped.setdefault(reason, [])
        if len(examples) < 5:
            examples.append(example)

    conn = _open_ro(emby_db_path)
    try:
        tables = _discover(conn)
        items_table = _table(tables, "MediaItems")
        item_rows = _select_cols(conn, items_table, tables, [
            "Id", "guid", "type", "ParentId", "Path", "Name", "SortName",
            "Overview", "ProductionYear", "PremiereDate", "RunTimeTicks",
            "IndexNumber", "ParentIndexNumber", "SeriesId", "SeriesName",
            "ProviderIds", "Images", "CommunityRating", "OfficialRating",
            "DateCreated", "UserDataKeyId", "IsMovie", "IsSeries",
            "IsVirtualItem",
        ]) if items_table else []
        ancestors_table = _table(tables, "AncestorIds2", "AncestorIds")
        ancestor_rows = _select_cols(
            conn, ancestors_table, tables,
            ["ItemId", "AncestorId", "Distance"]) if ancestors_table else []
        userdatas_table = _table(tables, "UserDatas", "UserData")
        userdata_rows = _rows(conn, userdatas_table) if userdatas_table else []
        if not userdatas_table:
            warnings.append("未找到 UserDatas 表，播放状态未导入")
        chapters_table = _table(tables, "Chapters3", "Chapters")
        chapter_rows = _select_cols(
            conn, chapters_table, tables,
            ["ItemId", "ChapterIndex", "StartPositionTicks", "Name",
             "MarkerType"]) if chapters_table else []
        streams_table = _table(tables, "MediaStreams2", "MediaStreams")
        stream_rows = _select_cols(
            conn, streams_table, tables,
            ["ItemId", "StreamIndex", "StreamType", "Codec", "Language",
             "Path", "IsExternal", "Title"]) if streams_table else []
        links_table = _table(tables, "ItemLinks2", "ItemLinks")
        link_rows = _rows(conn, links_table) if links_table else []
        values_table = _table(tables, "ItemValues")
        value_rows = _rows(conn, values_table) if values_table else []
    finally:
        conn.close()

    auth_users = _load_auth_users(auth_db_path, emby_db_path)
    roots = _metadata_roots(emby_db_path, metadata_dir)
    image_index = _build_image_index(roots) if roots else {}
    if not roots:
        warnings.append(
            "未找到 Emby metadata 目录，图片将回退 Images URL 与 TMDB 抓取")

    # ---- 条目索引 ---------------------------------------------------------
    # 真实 4.8 库：内部引用全是整数 Id（ParentId/SeriesId/AncestorIds2/
    # ItemLinks2/Chapters3/MediaStreams2），全程以整数 Id 映射；
    # guid 为 16 字节 BLOB，仅用于 metadata 图片目录定位，字节序
    # （.NET 小端 bytes_le 与大端 bytes）两种解释都保留作候选。
    by_id: dict[int, dict] = {}
    by_guid48: dict[str, dict] = {}
    entries: list[dict] = []
    for row in item_rows:
        int_id = _to_int_or_none(row.get("Id"))
        if int_id is None:
            _unmapped("no_id", str(row.get("Name") or "?"))
            continue
        raw_guid = row.get("guid")
        guid = canonical_guid(raw_guid) or f"mi-{int_id}"
        guid_candidates = [guid]
        if isinstance(raw_guid, (bytes, bytearray)) and len(raw_guid) == 16:
            alt = uuid.UUID(bytes=bytes(raw_guid)).hex
            if alt != guid:
                guid_candidates.append(alt)
        entry = {
            "id": int_id, "guid": guid, "guid_candidates": guid_candidates,
            "row": row,
            "type_code": _to_int_or_none(row.get("type")),
            "name": str(row.get("Name") or ""),
            "path": str(row.get("Path") or ""),
            "parent_id": _to_int_or_none(row.get("ParentId")),
        }
        by_id[int_id] = entry
        for candidate in guid_candidates:
            by_guid48.setdefault(candidate, entry)
        entries.append(entry)

    def _entry_of(ref: Any) -> dict | None:
        int_ref = _to_int_or_none(ref)
        if int_ref is not None and int_ref in by_id:
            return by_id[int_ref]
        canon = canonical_guid(ref)
        return by_guid48.get(canon) if canon else None

    # ---- ItemLinks2：库链接优先解析 ---------------------------------------
    # 真实 4.8 库：AncestorIds2 祖先链不含 type4 库（只到 type3 库根
    # 目录与 root），库归属靠 ItemLinks2——type4 库条目以
    # (ItemId=库, Type=8, LinkedId=type3 根目录, LinkOrder) 链接其根。
    # 库链接须先于流派等其他链接处理，避免误判。
    lib_root_links: dict[int, list[tuple[int, int]]] = {}
    linked_to_lib: dict[int, int] = {}
    other_link_pairs: list[tuple[int, int]] = []
    for row in link_rows:
        link_item_id = _to_int_or_none(_col(row, "ItemId"))
        linked_id = _to_int_or_none(_col(row, "LinkedId", "LinkedItemId"))
        if link_item_id is None or linked_id is None:
            continue
        link_entry = by_id.get(link_item_id)
        if link_entry is not None and link_entry["type_code"] == 4:
            order = _to_int_or_none(_col(row, "LinkOrder")) or 0
            lib_root_links.setdefault(link_item_id, []).append(
                (order, linked_id))
            linked_to_lib.setdefault(linked_id, link_item_id)
        else:
            other_link_pairs.append((link_item_id, linked_id))

    # ---- 库归属：ItemLinks2 库链接 > 祖先链 > 父链（路径前缀在 _spec_for） --
    ancestors_by_item: dict[int, list[tuple[int, int]]] = {}
    for row in ancestor_rows:
        item_id = _to_int_or_none(row.get("ItemId"))
        ancestor_id = _to_int_or_none(row.get("AncestorId"))
        if item_id is None or ancestor_id is None:
            continue
        distance = _to_int_or_none(row.get("Distance")) or 0
        ancestors_by_item.setdefault(item_id, []).append(
            (distance, ancestor_id))
    for chain in ancestors_by_item.values():
        chain.sort()

    def _lib_via_id(entry_id: int) -> int | None:
        if entry_id in linked_to_lib:
            return linked_to_lib[entry_id]
        target = by_id.get(entry_id)
        if target is not None and target["type_code"] == 4:
            return entry_id
        return None

    def _library_id_of(entry: dict) -> int | None:
        if entry["type_code"] == 4:
            return entry["id"]
        lib_id = _lib_via_id(entry["id"])
        if lib_id is not None:
            return lib_id
        for _distance, ancestor_id in ancestors_by_item.get(entry["id"], []):
            lib_id = _lib_via_id(ancestor_id)
            if lib_id is not None:
                return lib_id
        current: dict | None = entry
        for _ in range(12):
            if current is None or current["parent_id"] is None:
                return None
            lib_id = _lib_via_id(current["parent_id"])
            if lib_id is not None:
                return lib_id
            current = by_id.get(current["parent_id"])
        return None

    # ---- 媒体库与根路径 -----------------------------------------------------
    library_specs: list[dict] = []
    spec_by_lib_id: dict[int, dict] = {}
    for entry in entries:
        if entry["type_code"] != 4:
            continue
        name = entry["name"] or "媒体库"
        # 库根路径：ItemLinks2 链接的 type3 目录 Path（按 LinkOrder），
        # 兜底再看归属本库的 type3 目录
        linked_paths = []
        for _order, linked_id in sorted(lib_root_links.get(entry["id"], [])):
            linked = by_id.get(linked_id)
            if linked is not None and linked["type_code"] == 3 \
                    and linked["path"]:
                linked_paths.append(linked["path"])
        folder_paths = linked_paths or sorted(
            (e["path"] for e in entries
             if e["type_code"] == 3 and e["path"]
             and _library_id_of(e) == entry["id"]),
            key=len)
        lib_roots: list[str] = []
        for path in folder_paths:
            normalized = path.rstrip("/")
            if any(normalized == kept or normalized.startswith(kept + "/")
                   for kept in lib_roots):
                continue
            lib_roots.append(normalized)
        if not lib_roots and entry["path"]:
            lib_roots = [entry["path"].rstrip("/")]
        if not lib_roots:
            item_dirs = [
                str(Path(e["path"]).parent) for e in entries
                if e["type_code"] in _MI48_TYPE_MAP and e["path"]
                and _library_id_of(e) == entry["id"]]
            if item_dirs:
                try:
                    lib_roots = [os.path.commonpath(item_dirs)]
                except ValueError:
                    lib_roots = []
        if not lib_roots:
            lib_roots = [f"emby-import://library-{entry['id']}"]
            warnings.append(
                f"媒体库「{name}」未探到根路径，使用占位路径导入")
        spec = {
            "name": name, "path": lib_roots[0], "paths": lib_roots,
            "mapped_type": "", "folder_guid": entry["guid"],
            "emby_lib_id": entry["id"],
        }
        library_specs.append(spec)
        spec_by_lib_id[entry["id"]] = spec
        if len(lib_roots) > 1:
            warnings.append(
                f"媒体库「{name}」有 {len(lib_roots)} 个根路径，合并为一个库："
                + "、".join(lib_roots))

    def _spec_for(entry: dict) -> dict | None:
        lib_id = _library_id_of(entry)
        if lib_id is not None and lib_id in spec_by_lib_id:
            return spec_by_lib_id[lib_id]
        # 路径前缀兜底（最长根优先）
        best: dict | None = None
        best_len = -1
        for spec in library_specs:
            for root in spec["paths"]:
                if entry["path"] and (
                        entry["path"] == root
                        or entry["path"].startswith(root.rstrip("/") + "/")):
                    if len(root) > best_len:
                        best, best_len = spec, len(root)
        return best

    # ---- 流派：ItemLinks2 非库链接（结构化解析两端）+ ItemValues 兜底 -----
    genres_by_id: dict[int, list[str]] = {}
    for link_item_id, linked_id in other_link_pairs:
        genre_entry: dict | None = None
        target_entry: dict | None = None
        for ref in (link_item_id, linked_id):
            resolved = by_id.get(ref)
            if resolved is None:
                continue
            if resolved["type_code"] == 21:
                genre_entry = resolved
            elif resolved["type_code"] in _MI48_TYPE_MAP:
                target_entry = resolved
        if genre_entry is not None and target_entry is not None:
            names = genres_by_id.setdefault(target_entry["id"], [])
            if genre_entry["name"] and genre_entry["name"] not in names:
                names.append(genre_entry["name"])
    item_values: dict[str, list[dict]] = {}
    for row in value_rows:
        resolved = _entry_of(_col(row, "ItemId", "itemid"))
        if resolved is not None:
            item_values.setdefault(resolved["guid"], []).append(row)

    # ---- 条目计划 -----------------------------------------------------------
    def _resolve_local_image(raw: str, entry: dict, kind: str) -> str:
        if raw:
            candidate = Path(raw)
            if candidate.is_file():
                return str(candidate)
            for root in roots:
                for cand in (root / raw, root / "library" / raw):
                    if cand.is_file():
                        return str(cand)
        poster, backdrop = _find_item_images(
            image_index, entry["guid"],
            tuple(entry.get("guid_candidates", [])[1:]))
        chosen = poster if kind == "poster" else backdrop
        return str(chosen) if chosen else ""

    plan_items: list[dict] = []
    totals = {"movies": 0, "series": 0, "seasons": 0, "episodes": 0,
              "playstates": 0, "images_found": 0, "images_missing": 0,
              "images_local": 0, "images_downloaded": 0, "images_failed": 0,
              "images_replaced": 0, "images_replacement_failed": 0,
              "image_bytes_reclaimed": 0}
    strm_unreadable = 0
    dir_no_media = 0
    for entry in entries:
        type_code = entry["type_code"]
        if type_code in _MI48_IGNORE_TYPES or type_code in (3, 4):
            continue
        item_type = _MI48_TYPE_MAP.get(type_code) if type_code is not None else None
        if item_type is None:
            _unmapped("unknown_type",
                      f"type={type_code} {entry['name'] or entry['guid']}")
            continue
        row = entry["row"]
        if _truthy(row.get("IsVirtualItem")):
            _unmapped("virtual_item", entry["name"] or entry["guid"])
            continue
        spec = _spec_for(entry)
        if spec is None:
            _unmapped("no_library", entry["name"] or entry["path"])
            continue
        providers = _parse_provider_ids(row.get("ProviderIds"), {})
        tmdb_id = _tmdb_id_from(providers)
        year = _year_from(row.get("ProductionYear") or row.get("PremiereDate"))
        runtime_ticks = _to_int_or_none(row.get("RunTimeTicks")) or 0
        try:
            community_rating = (
                float(row["CommunityRating"])
                if row.get("CommunityRating") is not None else None)
        except (TypeError, ValueError):
            community_rating = None
        path = entry["path"]
        if item_type in ("movie", "episode") and not path:
            _unmapped("no_path", entry["name"] or entry["guid"])
            continue
        if not path:
            path = f"emby-import://{entry['guid']}"
        source_path = ""
        if item_type in ("movie", "episode"):
            suffix = Path(path).suffix.lower()
            if suffix == ".strm":
                source_path = read_strm_source(path)
                if not source_path:
                    strm_unreadable += 1
            elif suffix in _VIDEO_EXTS:
                source_path = path
            else:
                # Path 为目录：找目录内首个 STRM/视频文件
                found_media = ""
                try:
                    for child in sorted(os.scandir(path), key=lambda c: c.name):
                        if child.is_file() and Path(child.name).suffix.lower() \
                                in _VIDEO_EXTS | {".strm"}:
                            found_media = child.path
                            break
                except OSError:
                    found_media = ""
                if found_media:
                    path = found_media
                    if path.lower().endswith(".strm"):
                        source_path = read_strm_source(path)
                        if not source_path:
                            strm_unreadable += 1
                    else:
                        source_path = path
                else:
                    dir_no_media += 1
        images = _parse_images48(row.get("Images"))
        poster_url = backdrop_url = ""
        poster_file = backdrop_file = ""
        for kind, raw in (("poster", images.get("poster", "")),
                          ("backdrop", images.get("backdrop", ""))):
            # 本地 metadata 优先：guid 目录定位（双字节序候选）与
            # Images 中的本地路径都先试；http URL 只作下载兜底记录
            is_url = raw.startswith(("http://", "https://"))
            resolved = _resolve_local_image("" if is_url else raw, entry, kind)
            if kind == "poster":
                poster_file = resolved
                poster_url = raw if is_url else ""
            else:
                backdrop_file = resolved
                backdrop_url = raw if is_url else ""
        if item_type in ("movie", "series", "episode"):
            if poster_file or backdrop_file or poster_url or backdrop_url:
                totals["images_found"] += 1
            else:
                totals["images_missing"] += 1
        totals["images_local"] += bool(poster_file) + bool(backdrop_file)
        parent_entry = by_id.get(entry["parent_id"]) \
            if entry["parent_id"] is not None else None
        series_entry = _entry_of(row.get("SeriesId"))
        genres = list(genres_by_id.get(entry["id"], []))
        if not genres:
            genres = _genres_from(row, {}, item_values, entry["guid"])
        plan_items.append({
            "guid": entry["guid"],
            "library_path": spec["path"],
            "type": item_type,
            "name": entry["name"],
            "path": path,
            "source_path": source_path,
            "year": year,
            "tmdb_id": tmdb_id,
            "overview": str(row.get("Overview") or ""),
            "genres": genres,
            "community_rating": community_rating,
            "official_rating": str(row.get("OfficialRating") or ""),
            "runtime_ticks": runtime_ticks,
            "season_no": _to_int_or_none(
                row.get("ParentIndexNumber") if item_type == "episode"
                else row.get("IndexNumber")),
            "episode_no": _to_int_or_none(row.get("IndexNumber"))
            if item_type == "episode" else None,
            "parent_ref": parent_entry["guid"] if parent_entry else None,
            "series_ref": series_entry["guid"] if series_entry else None,
            "season_ref": parent_entry["guid"]
            if parent_entry is not None and parent_entry["type_code"] == 7
            else None,
            "poster_file": poster_file,
            "backdrop_file": backdrop_file,
            "poster_url": poster_url,
            "backdrop_url": backdrop_url,
        })
        totals[{"movie": "movies", "series": "series",
                "season": "seasons", "episode": "episodes"}[item_type]] += 1
    if strm_unreadable:
        warnings.append(
            f"{strm_unreadable} 条 STRM 源路径读取失败（文件不可读或为空），"
            "source_path 留空待扫描补齐")
    if dir_no_media:
        warnings.append(
            f"{dir_no_media} 条电影/集 Path 为目录且未找到媒体文件，"
            "source_path 留空待扫描补齐")

    # 库类型推断（名称含「电影」优先，其次按条目类型占比）
    for spec in library_specs:
        kinds = [i["type"] for i in plan_items
                 if i["library_path"] == spec["path"]]
        if "电影" in spec["name"]:
            spec["mapped_type"] = "movies"
            basis = "按库名含「电影」"
        elif any(k in ("series", "episode") for k in kinds):
            spec["mapped_type"] = "tvshows"
            basis = "按库内剧集条目占比"
        elif kinds:
            spec["mapped_type"] = "movies"
            basis = "按库内电影条目占比"
        else:
            spec["mapped_type"] = "mixed"
            basis = "库内无条目"
        warnings.append(
            f"媒体库「{spec['name']}」类型推断为 {spec['mapped_type']}（{basis}）")

    # ---- 片头标记（Chapters3） ----------------------------------------------
    chapters: dict[str, dict[str, int]] = {}
    marker_count = 0
    for row in chapter_rows:
        item_entry = _entry_of(row.get("ItemId"))
        if item_entry is None:
            continue
        field_name = _marker_field(row.get("MarkerType"), row.get("Name"))
        if field_name is None:
            continue
        ticks = _to_int_or_none(row.get("StartPositionTicks"))
        if ticks is None:
            continue
        chapters.setdefault(item_entry["guid"], {})[field_name] = ticks
        marker_count += 1
    if not chapter_rows:
        warnings.append("未找到 Chapters3 表或其为空，片头标记未导入")

    # ---- 字幕（MediaStreams2 外挂行） ----------------------------------------
    subtitles: dict[str, list[dict]] = {}
    for row in stream_rows:
        sub_path = str(row.get("Path") or "")
        if not sub_path:
            continue
        external = row.get("IsExternal")
        if external is not None and not _truthy(external):
            continue
        stream_type = row.get("StreamType")
        is_subtitle = (
            (isinstance(stream_type, (int, float)) and int(stream_type) == 2)
            or str(stream_type or "").strip().lower() in ("subtitle", "subtitles")
            or Path(sub_path).suffix.lower() in _SUBTITLE_EXTS)
        if not is_subtitle:
            continue
        item_entry = _entry_of(row.get("ItemId"))
        if item_entry is None:
            continue
        codec = str(row.get("Codec") or "").lower()
        if not codec:
            codec = Path(sub_path).suffix.lower().lstrip(".")
        language = str(row.get("Language") or "")
        subtitles.setdefault(item_entry["guid"], []).append({
            "path": sub_path,
            "language": subtitle_language(language) or language,
            "codec": codec or "srt",
        })

    # ---- 播放状态（UserDataKeyId 关联） ---------------------------------------
    def _udkey(value: Any) -> tuple | None:
        # 真实 4.8 库 UserDataKeyId 为整数，按整数相等匹配；
        # 文本数字与整数等价，GUID 形态走归一化兜底
        if value is None or value == "":
            return None
        int_key = _to_int_or_none(value)
        if int_key is not None:
            return ("i", int_key)
        canon = canonical_guid(value)
        return ("g", canon) if canon else None

    key_to_items: dict[tuple, list[dict]] = {}
    for entry in entries:
        key = _udkey(entry["row"].get("UserDataKeyId"))
        if key is not None:
            key_to_items.setdefault(key, []).append(entry)
    playstates: list[dict] = []
    users_seen: dict[str, str] = {}
    for row in userdata_rows:
        targets: list[dict] = []
        key = _col(row, "UserDataKeyId")
        ud_key = _udkey(key)
        if ud_key is not None:
            targets = key_to_items.get(ud_key, [])
        if not targets:
            direct = _entry_of(_col(row, "ItemId", "itemid"))
            if direct is not None:
                targets = [direct]
        if not targets:
            _unmapped("playstate_no_item",
                      str(key if key is not None else _col(row, "ItemId") or "?"))
            continue
        raw_user = _col(row, "userId", "UserId", "userid")
        username = (
            auth_users.get(str(raw_user))
            or auth_users.get(canonical_guid(raw_user)) or "")
        user_ref = str(raw_user) if raw_user is not None else ""
        users_seen[user_ref] = username
        play_count = _to_int_or_none(_col(row, "playCount", "PlayCount")) or 0
        position = _to_int_or_none(_col(
            row, "playbackPositionTicks", "PlaybackPositionTicks",
            "PositionTicks")) or 0
        played_raw = _col(row, "played", "Played", "IsPlayed")
        played = _truthy(played_raw) if played_raw is not None else (
            play_count > 0 and position == 0)
        for target in targets:
            playstates.append({
                "item_guid": target["guid"],
                "user_ref": user_ref,
                "username": username,
                "position_ticks": position,
                "play_count": play_count,
                "played": played,
                "favorite": _truthy(_col(row, "isFavorite", "IsFavorite")),
                "last_played_at": _emby_datetime(_col(
                    row, "LastPlayedDateInt", "LastPlayedDate")),
            })
    totals["playstates"] = len(playstates)
    if userdata_rows and not auth_users:
        warnings.append(
            "未读到 authentication.db 用户名映射，播放状态将归入 "
            "target_user 或 emby-import 用户")

    library_report = []
    for spec in library_specs:
        count = sum(
            1 for item in plan_items if item["library_path"] == spec["path"])
        library_report.append({
            "name": spec["name"], "path": spec["path"],
            "paths": spec["paths"],
            "mapped_type": spec["mapped_type"], "items": count,
        })
    report = {
        "libraries": library_report,
        "totals": totals,
        "unmapped": [
            {"reason": reason, "examples": examples}
            for reason, examples in sorted(unmapped.items())
        ],
        "warnings": warnings,
        "intro_markers": marker_count,
        "subtitle_streams": sum(len(v) for v in subtitles.values()),
        "schema": {"tables": sorted(tables), "layout": "mediaitems48"},
    }
    return {
        "report": report,
        "libraries": library_specs,
        "items": plan_items,
        "playstates": playstates,
        "chapters": chapters,
        "subtitles": subtitles,
        "users": users_seen,
    }


# ---------------------------------------------------------------------------
# 对外接口
# ---------------------------------------------------------------------------

def inspect_emby_library(
    db_path: str, metadata_dir: str | None = None,
    auth_db_path: str | None = None,
) -> dict:
    """只读探查 Emby 库并返回 dry-run 报告（不写任何库）。"""
    plan = _analyze(db_path, metadata_dir, auth_db_path)
    report = dict(plan["report"])
    report["dry_run"] = True
    return report


async def _tmdb_image_fallback(
    meta_client: Any, item: dict, images_dir: Path,
    downloader: Any, download: bool,
    image_size_mode: str = "sized", replace_oversized: bool = False,
    stats: dict[str, int] | None = None, webp: bool = False,
) -> tuple[str, str]:
    tmdb_id = item.get("tmdb_id")
    if meta_client is None or not tmdb_id:
        return "", ""
    try:
        if item["type"] in ("series", "season", "episode"):
            meta = await meta_client.tv_meta(int(tmdb_id))
        else:
            meta = await meta_client.movie_meta(int(tmdb_id))
    except Exception:
        return "", ""
    if meta is None:
        return "", ""
    return await fetch_poster_backdrop(
        meta, images_dir, downloader=downloader, download=download,
        season_no=item.get("season_no") if item["type"] != "series" else None,
        episode_no=item.get("episode_no"),
        fallback_key=item.get("path") or "",
        poster_kind="still" if item["type"] == "episode" else "poster",
        image_size_mode=image_size_mode,
        replace_oversized=replace_oversized, stats=stats, webp=webp)


def _url_image_dest(url: str, images_dir: Path, guid: str, kind: str) -> Path:
    ext = ".png" if url.split("?")[0].lower().endswith(".png") else ".jpg"
    return images_dir / f"emby-{guid}-{kind}{ext}"


def _download_url_image(
    url: str, images_dir: Path, guid: str, kind: str,
    downloader: Any, download: bool,
    image_size_mode: str = "sized", replace_oversized: bool = False,
    dest_override: Path | None = None, webp: bool = False,
) -> dict[str, Any]:
    """下载 Emby Images 中的 http 图片到缓存，返回结构化结果。

    线程安全（每线程自建事件循环），供批量并发下载调用。TMDB URL
    按类型改写展示尺寸（sized 模式），改写尺寸失败回退原图一次；
    ``dest_override`` 用于存量替换时原位覆盖现有文件（DB 路径不变、
    ETag 随 mtime/size 变化）。result 含 rel/status/old_size/
    new_size/bytes_reclaimed；status 语义见 download_image_result。
    """
    empty = {"rel": "", "status": "failed", "old_size": 0,
             "new_size": 0, "bytes_reclaimed": 0}
    if not url or not download:
        return empty
    dest = dest_override or _url_image_dest(url, images_dir, guid, kind)
    try:
        images_dir.mkdir(parents=True, exist_ok=True)
    except OSError:
        return empty
    import asyncio

    try:
        result = asyncio.run(download_image_result(
            url, dest, downloader=downloader, kind=kind,
            image_size_mode=image_size_mode,
            replace_oversized=replace_oversized, webp=webp))
    except Exception:
        logger.debug("导入图片下载失败：%s", url, exc_info=True)
        return empty
    final_name = Path(str(result.get("dest") or dest)).name
    return {
        "rel": f"media-images/{final_name}" if result["ok"] else "",
        "status": str(result["status"]),
        "old_size": int(result["old_size"]),
        "new_size": int(result["new_size"]),
        "bytes_reclaimed": int(result["bytes_reclaimed"]),
    }


def _copy_image(source: str, images_dir: Path, guid: str, kind: str) -> str:
    if not source:
        return ""
    src = Path(source)
    if not src.is_file():
        return ""
    ext = src.suffix.lower() or ".jpg"
    name = f"emby-{guid}-{kind}{ext}"
    dest = images_dir / name
    try:
        images_dir.mkdir(parents=True, exist_ok=True)
        if not (dest.exists() and dest.stat().st_size == src.stat().st_size):
            shutil.copy2(src, dest)
    except OSError:
        logger.debug("导入图片拷贝失败：%s", src, exc_info=True)
        return ""
    return f"media-images/{name}"


def _stream_type_name(value: Any) -> str:
    """Emby MediaStreams2.StreamType -> Emby DTO Type（1/2/3 映射）。"""
    if isinstance(value, (int, float)):
        return {1: "Audio", 2: "Video", 3: "Subtitle"}.get(int(value), "")
    text = str(value or "").strip().lower()
    return {"audio": "Audio", "video": "Video",
            "subtitle": "Subtitle"}.get(text, "")


def _emby_stream_to_dto(row: dict) -> dict | None:
    """MediaStreams2 一行 -> Emby DTO 流（非空字段才写）。"""
    stream_type = _stream_type_name(_col(row, "StreamType", "Type"))
    if not stream_type:
        return None
    stream: dict[str, Any] = {
        "Type": stream_type,
        "Codec": str(_col(row, "Codec") or "").lower(),
        "Index": _to_int_or_none(_col(row, "StreamIndex", "Index")) or 0,
        "IsDefault": _truthy(_col(row, "IsDefault")),
        "IsForced": _truthy(_col(row, "IsForced")),
        "IsExternal": _truthy(_col(row, "IsExternal")),
    }
    for src, dst in (
            ("Language", "Language"), ("ChannelLayout", "ChannelLayout"),
            ("Profile", "Profile"), ("AspectRatio", "AspectRatio"),
            ("Title", "Title")):
        value = str(_col(row, src) or "").strip()
        if value:
            stream[dst] = value
    for src, dst in (
            ("BitRate", "BitRate"), ("Channels", "Channels"),
            ("SampleRate", "SampleRate"), ("Height", "Height"),
            ("Width", "Width"), ("BitDepth", "BitDepth")):
        value = _to_int_or_none(_col(row, src))
        if value:
            stream[dst] = value
    frame_rate = _col(row, "AverageFrameRate", "FrameRate")
    try:
        frame_rate_value = float(frame_rate) if frame_rate else 0.0
    except (TypeError, ValueError):
        frame_rate_value = 0.0
    if frame_rate_value > 0:
        stream["AverageFrameRate"] = frame_rate_value
    path = str(_col(row, "Path") or "").strip()
    if path and stream["IsExternal"]:
        stream["Path"] = path
    return stream


def _streams_total_bitrate(
    streams: list[dict], size_bytes: int | None, runtime_ticks: int
) -> int | None:
    if size_bytes and runtime_ticks > 0:
        return int(size_bytes * 8 / (runtime_ticks / 10_000_000))
    total = sum(
        int(s.get("BitRate") or 0) for s in streams
        if isinstance(s.get("BitRate"), (int, float)))
    return total or None


def import_media_streams(db: Database, emby_db_path: str) -> dict:
    """从 Emby library.db 导入真实媒体流到 ms_media_streams（幂等）。

    匹配口径：MediaStreams2.ItemId -> MediaItems 行（整数 Id），再按
    该行的 guid 候选形态 / 整数 Id 与 ms_items.emby_id 匹配（导入时
    emby_id 存 canonical guid）。匹配不到的 Emby 条目跳过并计数。
    Size/Container/RunTimeTicks 取 MediaItems；总码率优先
    Size*8/时长，其次各流 BitRate 合计。只读打开 Emby 库。
    """
    report: dict[str, Any] = {
        "matched_items": 0, "imported_items": 0, "streams": 0,
        "skipped_unmatched_items": 0, "skipped_unmatched_streams": 0,
        "warnings": [],
    }
    conn = _open_ro(emby_db_path)
    try:
        tables = _discover(conn)
        streams_table = _table(tables, "MediaStreams2", "MediaStreams")
        if streams_table is None:
            report["warnings"].append(
                "未找到 MediaStreams2/MediaStreams 表，媒体流未导入")
            return report
        items_table = _table(tables, "MediaItems", "TypedBaseItems",
                             "BaseItems", "Items")
        emby_items: dict[str, dict] = {}
        if items_table is not None:
            for row in _select_cols(conn, items_table, tables, [
                    "Id", "guid", "Size", "Container", "RunTimeTicks",
                    "Path"]):
                int_id = _to_int_or_none(row.get("Id"))
                keys: list[str] = []
                if int_id is not None:
                    keys.append(str(int_id))
                    keys.append(f"mi-{int_id}")
                raw_guid = row.get("guid")
                canon = canonical_guid(raw_guid)
                if canon:
                    keys.append(canon)
                if isinstance(raw_guid, (bytes, bytearray)) \
                        and len(raw_guid) == 16:
                    alt = uuid.UUID(bytes=bytes(raw_guid)).hex
                    if alt != canon:
                        keys.append(alt)
                for key in keys:
                    emby_items.setdefault(key, row)
        stream_rows = _select_cols(conn, streams_table, tables, [
            "ItemId", "StreamIndex", "StreamType", "Codec", "Language",
            "ChannelLayout", "Profile", "AspectRatio", "BitRate",
            "Channels", "SampleRate", "IsDefault", "IsForced",
            "IsExternal", "Height", "Width", "AverageFrameRate",
            "BitDepth", "Title", "Path"])
    finally:
        conn.close()

    # ms_items.emby_id 索引：原样 + canonical guid + 整数形态
    ms_by_emby: dict[str, dict] = {}
    for row in db.query_all(
            "SELECT id, emby_id, runtime_ticks, path, source_path "
            "FROM ms_items WHERE emby_id <> ''"):
        emby_id = str(row.get("emby_id") or "")
        ms_by_emby.setdefault(emby_id, row)
        canon = canonical_guid(emby_id)
        if canon:
            ms_by_emby.setdefault(canon, row)

    def _ms_for_emby_item(emby_row: dict | None, item_ref: Any) -> dict | None:
        candidates: list[str] = []
        if emby_row is not None:
            int_id = _to_int_or_none(emby_row.get("Id"))
            if int_id is not None:
                candidates.extend([str(int_id), f"mi-{int_id}"])
            raw_guid = emby_row.get("guid")
            canon = canonical_guid(raw_guid)
            if canon:
                candidates.append(canon)
            if isinstance(raw_guid, (bytes, bytearray)) \
                    and len(raw_guid) == 16:
                candidates.append(uuid.UUID(bytes=bytes(raw_guid)).hex)
        ref_text = str(item_ref or "")
        if ref_text:
            candidates.append(ref_text)
            canon = canonical_guid(ref_text)
            if canon:
                candidates.append(canon)
        for key in candidates:
            found = ms_by_emby.get(key)
            if found is not None:
                return found
        return None

    grouped: dict[str, list[dict]] = {}
    for row in stream_rows:
        grouped.setdefault(str(row.get("ItemId") or ""), []).append(row)

    entries: list[dict] = []
    for item_ref, rows in grouped.items():
        emby_row = emby_items.get(item_ref) or emby_items.get(
            canonical_guid(item_ref))
        ms_row = _ms_for_emby_item(emby_row, item_ref)
        if ms_row is None:
            report["skipped_unmatched_items"] += 1
            report["skipped_unmatched_streams"] += len(rows)
            continue
        report["matched_items"] += 1
        streams = []
        for row in rows:
            stream = _emby_stream_to_dto(row)
            if stream is not None:
                streams.append(stream)
        streams.sort(key=lambda s: int(s.get("Index") or 0))
        if not streams:
            continue
        size_bytes = _to_int_or_none((emby_row or {}).get("Size"))
        container = str((emby_row or {}).get("Container") or "").strip()
        if not container:
            path = str((emby_row or {}).get("Path")
                       or ms_row.get("source_path")
                       or ms_row.get("path") or "")
            suffix = Path(path.split("?")[0]).suffix.lower().lstrip(".")
            if suffix and suffix != "strm":
                container = suffix
        runtime_ticks = _to_int_or_none(
            (emby_row or {}).get("RunTimeTicks")) or int(
            ms_row.get("runtime_ticks") or 0)
        entries.append({
            "item_id": int(ms_row["id"]),
            "streams": streams,
            "size_bytes": size_bytes,
            "container": container.lower().lstrip("."),
            "bitrate": _streams_total_bitrate(
                streams, size_bytes, runtime_ticks),
            "source": "emby",
        })
        report["streams"] += len(streams)
    for start in range(0, len(entries), 500):
        report["imported_items"] += db.ms_set_media_streams_batch(
            entries[start:start + 500])
    return report


def import_emby_library(
    db: Database, settings: Any, data_dir: str | Path, emby_db_path: str,
    metadata_dir: str | None = None, target_user: str | None = None,
    dry_run: bool = False, tmdb_client: Any = None,
    auth_db_path: str | None = None, image_downloader: Any = None,
    download_images: bool = True, image_size_mode: str | None = None,
    image_webp: bool | None = None,
) -> dict:
    """正式导入（幂等）；dry_run 时只返回报告不写库。"""
    plan = _analyze(emby_db_path, metadata_dir, auth_db_path)
    report = dict(plan["report"])
    report["dry_run"] = bool(dry_run)
    if dry_run:
        return report

    images_dir = Path(data_dir) / "media-images"
    if image_size_mode is None:
        raw_mode = ""
        try:
            raw_mode = str(settings.get("media_image_size_mode", "") or "") \
                if settings is not None else ""
        except Exception:
            raw_mode = ""
        image_size_mode = normalize_image_size_mode(raw_mode)
    else:
        image_size_mode = normalize_image_size_mode(image_size_mode)
    if image_webp is None:
        image_webp = True
        if settings is not None:
            try:
                image_webp = str(settings.get(
                    "media_image_webp", "1") or "1").strip().lower() \
                    in ("1", "true", "yes", "on")
            except Exception:
                image_webp = True
    meta_client = wrap_meta_client(tmdb_client)
    if meta_client is None and settings is not None:
        try:
            from .tmdb_meta import build_meta_client

            meta_client = build_meta_client(settings)
        except Exception:
            meta_client = None

    # 媒体库：按 (name, path) 复用
    library_ids: dict[str, int] = {}
    for spec in plan["libraries"]:
        existing = db.ms_find_library(spec["name"], spec["path"])
        if existing is None:
            library_id = db.ms_create_library({
                "name": spec["name"], "path": spec["path"],
                "root_paths": spec.get("paths") or [spec["path"]],
                "lib_type": spec["mapped_type"] or "mixed",
            })
        else:
            library_id = int(existing["id"])
            db.ms_update_library(
                library_id, {
                    "lib_type": spec["mapped_type"] or "mixed",
                    "root_paths": spec.get("paths") or [spec["path"]],
                })
        library_ids[spec["path"]] = library_id

    items_by_guid = {item["guid"]: item for item in plan["items"]}
    ms_ids: dict[str, int] = {}

    # 图片计数（按图计：poster/backdrop 各算一张）
    image_counts = {"images_local": 0, "images_downloaded": 0,
                    "images_failed": 0, "images_replaced": 0,
                    "images_replacement_failed": 0,
                    "image_bytes_reclaimed": 0}
    # 待批量下载清单：{guid: {"item": item, "missing": {kind: url}}}
    pending_images: dict[str, dict] = {}

    def _upsert(item: dict, parent_id: int | None) -> int:
        library_id = library_ids[item["library_path"]]
        # 去重以 (library_id, path) 为主键：同 TMDB 不同 path 是不同
        # 版本/文件，必须各自入库；仅 path 为空时才退到 tmdb+类型+季集
        existing = None
        if item["path"]:
            existing = db.ms_find_item_by_path(library_id, item["path"])
        elif item["tmdb_id"]:
            existing = db.ms_find_item_by_tmdb(
                library_id, int(item["tmdb_id"]), item["type"],
                item["season_no"], item["episode_no"])
        # 图片解析：已有库内图片沿用；sized 模式下 URL 来源的超尺寸
        # 存量排队重下展示尺寸覆盖（本地 metadata 拷贝不重下，
        # 本地源更小时直接本地覆盖）；文件已丢失按缺失处理；
        # 其次同步拷贝 metadata 本地文件；仍缺的收集起来批量下载
        resolved: dict[str, str] = {}
        missing: dict[str, str] = {}
        replace: dict[str, dict] = {}
        for kind in ("poster", "backdrop"):
            eff_kind = "still" if (
                kind == "poster" and item["type"] == "episode") else kind
            current = str(existing[f"{kind}_path"] or "") if existing else ""
            local_file = str(item.get(f"{kind}_file") or "")
            url = str(item.get(f"{kind}_url") or "")
            dest = Path(data_dir) / current if current else None
            old_size = 0
            if dest is not None:
                try:
                    old_size = int(dest.stat().st_size) \
                        if dest.is_file() else 0
                except OSError:
                    old_size = 0
            if current and old_size > 0:
                resolved[kind] = current
                if is_oversized_image(dest, eff_kind, image_size_mode):
                    if local_file and Path(local_file).is_file():
                        # 本地源存在：不走网络重下；本地文件更小才覆盖
                        src_size = Path(local_file).stat().st_size
                        if 0 < src_size < old_size:
                            copied = _copy_image(
                                local_file, images_dir, item["guid"], kind)
                            if copied:
                                new_size = (
                                    Path(data_dir) / copied).stat().st_size
                                if copied != current and dest is not None:
                                    try:
                                        dest.unlink()
                                    except OSError:
                                        pass
                                resolved[kind] = copied
                                image_counts["images_replaced"] += 1
                                image_counts["image_bytes_reclaimed"] += \
                                    max(old_size - new_size, 0)
                    elif download_images:
                        replace[kind] = {
                            "url": url, "current_rel": current,
                            "old_size": old_size}
                continue
            copied = _copy_image(
                local_file, images_dir, item["guid"], kind)
            if copied:
                resolved[kind] = copied
                image_counts["images_local"] += 1
            else:
                resolved[kind] = ""
                missing[kind] = url
        poster = resolved["poster"]
        backdrop = resolved["backdrop"]
        markers = plan["chapters"].get(item["guid"], {})
        values = {
            "library_id": library_id,
            "parent_id": parent_id,
            "type": item["type"],
            "name": item["name"] or Path(item["path"]).stem,
            "year": item["year"],
            "tmdb_id": item["tmdb_id"],
            "overview": item["overview"],
            "poster_path": poster,
            "backdrop_path": backdrop,
            "path": item["path"],
            "source_path": item["source_path"],
            "season_no": item["season_no"],
            "episode_no": item["episode_no"],
            "runtime_ticks": item["runtime_ticks"],
            "genres": item["genres"],
            "community_rating": item["community_rating"],
            "official_rating": item["official_rating"],
            "intro_start_ticks": markers.get("intro_start_ticks"),
            "intro_end_ticks": markers.get("intro_end_ticks"),
            "credits_start_ticks": markers.get("credits_start_ticks"),
            "emby_id": item["guid"],
        }
        if existing is not None:
            item_id = int(existing["id"])
            update = dict(values)
            # 已有图片时不被空值覆盖
            if not update["poster_path"]:
                update.pop("poster_path")
            if not update["backdrop_path"]:
                update.pop("backdrop_path")
            db.ms_update_item(item_id, update)
        else:
            item_id = db.ms_upsert_item(values)
        if missing or replace:
            pending_images[item["guid"]] = {
                "item_id": item_id, "item": item, "missing": missing,
                "replace": replace}
        return item_id

    def _resolve_parent(item: dict) -> int | None:
        if item["type"] == "season":
            ref = item.get("series_ref") or item.get("parent_ref")
            parent = items_by_guid.get(canonical_guid(ref))
            return ms_ids.get(parent["guid"]) if parent else None
        if item["type"] == "episode":
            season_ref = item.get("season_ref") or item.get("parent_ref")
            season = items_by_guid.get(canonical_guid(season_ref))
            if season is not None and season["type"] == "season":
                return ms_ids.get(season["guid"])
            series_ref = item.get("series_ref")
            series = items_by_guid.get(canonical_guid(series_ref))
            if series is None:
                parent = items_by_guid.get(canonical_guid(item.get("parent_ref")))
                if parent is not None and parent["type"] == "series":
                    series = parent
            if series is None:
                return None
            series_id = ms_ids.get(series["guid"])
            if series_id is None:
                return None
            # 合成缺失的季条目
            season_no = int(item.get("season_no") or 1)
            synthetic_path = str(
                Path(series["path"]) / f"Season {season_no}")
            existing = db.ms_find_item_by_path(
                library_ids[item["library_path"]], synthetic_path)
            if existing is not None:
                return int(existing["id"])
            return db.ms_upsert_item({
                "library_id": library_ids[item["library_path"]],
                "parent_id": series_id, "type": "season",
                "name": f"Season {season_no}",
                "path": synthetic_path, "season_no": season_no,
                "tmdb_id": series.get("tmdb_id"),
                "year": series.get("year"),
            })
        return None

    for item_type in ("series", "season", "episode", "movie"):
        for item in plan["items"]:
            if item["type"] != item_type:
                continue
            parent_id = _resolve_parent(item)
            ms_ids[item["guid"]] = _upsert(item, parent_id)

    # 字幕：MediaStreams 导入 + 与既有关联去重合并
    subtitle_written = 0
    for guid, subs in plan["subtitles"].items():
        item_id = ms_ids.get(guid)
        if item_id is None:
            continue
        existing = db.ms_list_subtitles(item_id)
        merged = {str(s["path"]): s for s in existing}
        for sub in subs:
            merged.setdefault(sub["path"], sub)
        db.ms_replace_subtitles(item_id, list(merged.values()))
        subtitle_written += len(subs)

    # 真实媒体流：条目已落库（emby_id 已写）后导入，失败不阻塞主导入
    try:
        report["media_streams"] = import_media_streams(db, emby_db_path)
    except Exception:
        logger.exception("Emby 媒体流导入失败（主导入继续）")
        report["media_streams"] = {
            "matched_items": 0, "imported_items": 0, "streams": 0,
            "skipped_unmatched_items": 0, "skipped_unmatched_streams": 0,
            "warnings": ["媒体流导入异常，见日志"],
        }

    # 用户与播放状态
    user_ids: dict[str, int] = {}
    created_users: list[str] = []

    def _user_id_for(username: str) -> int:
        name = (target_user or username or "emby-import").strip() or "emby-import"
        if name in user_ids:
            return user_ids[name]
        existing = db.ms_get_user_by_name(name)
        if existing is None:
            user_id = db.ms_create_user({
                "name": name, "password_hash": "", "is_admin": 0})
            created_users.append(name)
        else:
            user_id = int(existing["id"])
        user_ids[name] = user_id
        return user_id

    imported_states = 0
    for state in plan["playstates"]:
        item_id = ms_ids.get(state["item_guid"])
        if item_id is None:
            continue
        user_id = _user_id_for(state["username"])
        db.ms_upsert_playstate(
            user_id, item_id,
            position_ticks=state["position_ticks"],
            play_count=state["play_count"],
            played=state["played"],
            favorite=state["favorite"],
            last_played_at=state["last_played_at"] or None)
        imported_states += 1

    # ---- 图片批量下载（条目与 playstate 已全部落库后执行） ----------------
    # 第一批：Images 中的 http URL，8 并发；缺失图新下载、超尺寸
    # 存量原位覆盖（改写尺寸失败回退原图一次）。单张失败不阻塞。
    url_tasks: list[tuple[str, str, str, bool]] = []
    for guid, pending in pending_images.items():
        for kind, url in pending["missing"].items():
            if url:
                url_tasks.append((guid, kind, url, False))
        for kind, info in pending.get("replace", {}).items():
            if info.get("url"):
                url_tasks.append((guid, kind, str(info["url"]), True))
    if url_tasks and download_images:
        from concurrent.futures import ThreadPoolExecutor

        def _fetch_url(
                task: tuple[str, str, str, bool]) -> tuple[str, str, bool, dict]:
            guid, kind, url, is_replace = task
            pending = pending_images[guid]
            dest_override = None
            if is_replace:
                dest_override = Path(data_dir) / str(
                    pending["replace"][kind]["current_rel"])
            result = _download_url_image(
                url, images_dir, guid, kind, image_downloader, True,
                image_size_mode=image_size_mode,
                replace_oversized=is_replace, dest_override=dest_override,
                webp=bool(image_webp))
            return guid, kind, is_replace, result

        with ThreadPoolExecutor(max_workers=max(1, int(os.environ.get('TESEE_IMPORT_IMAGE_WORKERS', '8')))) as pool:
            for guid, kind, is_replace, result in pool.map(_fetch_url, url_tasks):
                pending = pending_images[guid]
                rel = str(result["rel"])
                if is_replace:
                    if result["status"] == "replaced":
                        db.ms_update_item(
                            pending["item_id"], {f"{kind}_path": rel})
                        pending["replace"].pop(kind, None)
                        image_counts["images_replaced"] += 1
                        image_counts["image_bytes_reclaimed"] += int(
                            result["bytes_reclaimed"])
                    # kept_oversized：保留旧图，留给第二批 TMDB 兜底再试
                elif rel:
                    db.ms_update_item(
                        pending["item_id"], {f"{kind}_path": rel})
                    pending["missing"].pop(kind, None)
                    image_counts["images_downloaded"] += 1
                else:
                    image_counts["images_failed"] += 1
    # 第二批：仍缺/仍待替换的走 TMDB 兜底，同样 8 并发（元数据抓取+下载）
    tmdb_tasks = [
        pending for pending in pending_images.values()
        if (pending["missing"] or pending.get("replace"))
        and meta_client is not None
        and pending["item"]["type"] in ("movie", "series", "episode")
        and pending["item"].get("tmdb_id")
    ]
    if tmdb_tasks:
        import asyncio
        from concurrent.futures import ThreadPoolExecutor

        def _fetch_tmdb(pending: dict) -> tuple[dict, str, str]:
            item = pending["item"]
            try:
                fetched = asyncio.run(_tmdb_image_fallback(
                    meta_client, item, images_dir, image_downloader,
                    download_images, image_size_mode=image_size_mode,
                    replace_oversized=bool(pending.get("replace")),
                    webp=bool(image_webp)))
            except Exception:
                logger.debug("TMDB 图片兜底失败：%s", item["guid"],
                             exc_info=True)
                fetched = ("", "")
            return pending, fetched[0], fetched[1]

        with ThreadPoolExecutor(max_workers=max(1, int(os.environ.get('TESEE_IMPORT_IMAGE_WORKERS', '8')))) as pool:
            for pending, fetched_poster, fetched_backdrop in pool.map(
                    _fetch_tmdb, tmdb_tasks):
                fetched_map = {"poster": fetched_poster,
                               "backdrop": fetched_backdrop}
                for kind in list(pending["missing"]):
                    rel = fetched_map.get(kind, "")
                    if rel:
                        db.ms_update_item(
                            pending["item_id"], {f"{kind}_path": rel})
                        pending["missing"].pop(kind, None)
                        image_counts["images_downloaded"] += 1
                    elif download_images:
                        image_counts["images_failed"] += 1
                for kind, info in list(pending.get("replace", {}).items()):
                    rel = fetched_map.get(kind, "")
                    if not rel:
                        continue
                    new_dest = Path(data_dir) / rel
                    try:
                        new_size = int(new_dest.stat().st_size)
                    except OSError:
                        new_size = 0
                    old_size = int(info.get("old_size") or 0)
                    if new_size <= 0 or new_size >= old_size:
                        continue
                    db.ms_update_item(
                        pending["item_id"], {f"{kind}_path": rel})
                    if rel != info["current_rel"]:
                        try:
                            (Path(data_dir) / str(
                                info["current_rel"])).unlink()
                        except OSError:
                            pass
                    pending["replace"].pop(kind, None)
                    image_counts["images_replaced"] += 1
                    image_counts["image_bytes_reclaimed"] += \
                        old_size - new_size
    # 两批后仍未替换成功的超尺寸存量计替换失败（旧图保留可用）
    for pending in pending_images.values():
        image_counts["images_replacement_failed"] += len(
            pending.get("replace", {}))

    report["totals"].update(image_counts)
    report["imported"] = {
        "libraries": len(library_ids),
        "items": len(ms_ids),
        "playstates": imported_states,
        "subtitles": subtitle_written,
        "users_created": created_users,
        **image_counts,
    }
    if created_users:
        report["warnings"].append(
            "导入用户无密码（password_hash 为空）："
            + "、".join(created_users)
            + "，需在设置页设置密码后才能登录")
    return report
