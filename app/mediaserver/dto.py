"""Emby DTO 组装：BaseItemDto / UserDto / MediaSource / UserData。

Ticks = 秒 × 10^7。Id 一律字符串；媒体库视图 Id 为 ``lib-{id}``
（与条目数字 Id 区分，客户端原样回传作 ParentId）。
"""

from __future__ import annotations

import hashlib
import json
import mimetypes
import threading
from collections import OrderedDict
from datetime import datetime, timezone
from functools import lru_cache
from pathlib import Path
from typing import Any

from .media_streams import parse_filename_streams

TYPE_MAP = {
    "movie": "Movie",
    "series": "Series",
    "season": "Season",
    "episode": "Episode",
    "person": "Person",
    "folder": "Folder",
    "video": "Video",
    "boxset": "BoxSet",
}
#: 可播放条目类型（MediaSources/MediaStreams/VideoType 输出面）。
PLAYABLE_TYPES = ("movie", "episode", "video")
LIBRARY_ID_PREFIX = "lib-"

# -- DTO 组装缓存（列表热路径提速） --------------------------------------
# 静态 DTO（不含 UserData）按内容指纹缓存：指纹覆盖 item_dto 读取的
# 全部条目字段（含 updated_at）、演职员签名、真实流签名、字幕签名与
# 多版本组签名，任一输入变化即换键失效。不用 db 代际号作失效依据：
# 真实流/字幕/时长写入并不 bump 代际（见 db.ms_set_media_streams_batch
# 等），且 updated_at 仅秒精度，代际/时间戳都不足以保证等价。
# UserData（播放进度/收藏）每请求单独叠加，不进静态缓存；JSON 片段
# 缓存键另含 UserData 值元组，不同用户互不串扰。
# 人物条目（15 万级）走独立小容量缓存，不挤占媒体条目缓存。
# 嵌套结构（People/MediaStreams 等）按不可变共享，物化时只浅拷贝
# 容器层（list/dict），避免 deepcopy 的高成本。
_STATIC_CACHE_MAX = 4096
_PERSON_STATIC_CACHE_MAX = 1024
_JSON_CACHE_MAX = 4096
_PERSON_JSON_CACHE_MAX = 1024
_PEOPLE_CACHE_MAX = 1024
_STREAMS_CACHE_MAX = 4096

_cache_lock = threading.Lock()
_static_dto_cache: OrderedDict = OrderedDict()
_person_static_dto_cache: OrderedDict = OrderedDict()
_item_json_cache: OrderedDict = OrderedDict()
_person_json_cache: OrderedDict = OrderedDict()
_people_dto_cache: OrderedDict = OrderedDict()
_combined_streams_cache: OrderedDict = OrderedDict()
_cache_stats: dict[str, int] = {
    "static_hit": 0, "static_miss": 0,
    "json_hit": 0, "json_miss": 0,
    "people_hit": 0, "people_miss": 0,
    "streams_hit": 0, "streams_miss": 0,
}


def _cache_get(cache: OrderedDict, key: Any) -> Any:
    with _cache_lock:
        value = cache.get(key)
        if value is not None:
            cache.move_to_end(key)
        return value


def _cache_put(cache: OrderedDict, key: Any, value: Any, maxsize: int) -> None:
    with _cache_lock:
        cache[key] = value
        cache.move_to_end(key)
        while len(cache) > maxsize:
            cache.popitem(last=False)


def _stat(name: str) -> None:
    with _cache_lock:
        _cache_stats[name] = _cache_stats.get(name, 0) + 1


def library_view_id(library_id: int) -> str:
    return f"{LIBRARY_ID_PREFIX}{int(library_id)}"


def parse_library_view_id(value: Any) -> int | None:
    text = str(value or "").strip()
    if text.startswith(LIBRARY_ID_PREFIX):
        rest = text[len(LIBRARY_ID_PREFIX):]
        return int(rest) if rest.isdigit() else None
    return None


def emby_datetime(value: Any) -> str:
    """库内 ISO 时间 -> Emby 风格 ``2026-12-10T07:00:00.0000000Z``。"""
    return _emby_datetime_cached(str(value or "").strip())


@lru_cache(maxsize=8192)
def _emby_datetime_cached(text: str) -> str:
    if not text:
        return ""
    try:
        dt = datetime.fromisoformat(text.replace("Z", "+00:00"))
        if dt.tzinfo is None:
            dt = dt.replace(tzinfo=timezone.utc)
        dt = dt.astimezone(timezone.utc)
        return dt.strftime("%Y-%m-%dT%H:%M:%S.0000000Z")
    except ValueError:
        return text


def image_tag(rel_path: str, updated_at: Any = "") -> str:
    if not rel_path:
        return ""
    return _image_tag_cached(rel_path, str(updated_at or ""))


@lru_cache(maxsize=8192)
def _image_tag_cached(rel_path: str, updated_at: str) -> str:
    digest = hashlib.sha1(
        f"{rel_path}|{updated_at}".encode("utf-8")).hexdigest()
    return digest[:16]


def parse_genres(item: dict) -> list[str]:
    raw = item.get("genres_json")
    if isinstance(raw, list):
        return [str(g) for g in raw if str(g)]
    return list(_parse_genres_cached(str(raw or "[]")))


@lru_cache(maxsize=4096)
def _parse_genres_cached(raw: str) -> tuple[str, ...]:
    try:
        parsed = json.loads(raw)
    except (TypeError, ValueError):
        return ()
    if isinstance(parsed, list):
        return tuple(str(g) for g in parsed if str(g))
    return ()


def parse_json_list(raw: Any) -> list[str]:
    if isinstance(raw, list):
        return [str(v) for v in raw if str(v).strip()]
    return list(_parse_genres_cached(str(raw or "[]")))


def user_data(item: dict, playstate: dict | None = None) -> dict:
    """UserData：优先用查询附带的 ps_* 字段，其次用显式 playstate。"""
    if playstate is None and "ps_position_ticks" in item:
        playstate = {
            "position_ticks": item.get("ps_position_ticks"),
            "play_count": item.get("ps_play_count"),
            "played": item.get("ps_played"),
            "favorite": item.get("ps_favorite"),
            "last_played_at": item.get("ps_last_played_at"),
        }
    ps = playstate or {}
    position = int(ps.get("position_ticks") or 0)
    played = bool(int(ps.get("played") or 0))
    runtime = int(item.get("runtime_ticks") or 0)
    if played:
        percentage = 100.0
    elif runtime > 0 and position > 0:
        percentage = round(min(100.0, position / runtime * 100), 2)
    else:
        percentage = 0.0
    data: dict[str, Any] = {
        "PlaybackPositionTicks": position,
        "PlayCount": int(ps.get("play_count") or 0),
        "IsFavorite": bool(int(ps.get("favorite") or 0)),
        "Played": played,
        "PlayedPercentage": percentage,
    }
    last_played = emby_datetime(ps.get("last_played_at"))
    if last_played:
        data["LastPlayedDate"] = last_played
    return data


def container_of(item: dict) -> str:
    return _container_of_cached(
        str(item.get("source_path") or ""), str(item.get("path") or ""))


@lru_cache(maxsize=8192)
def _container_of_cached(source_path: str, path: str) -> str:
    source = source_path or path
    suffix = Path(source.split("?")[0]).suffix.lower().lstrip(".")
    if suffix in ("mp4", "mkv", "avi", "mov", "wmv", "m4v", "ts", "webm"):
        return suffix
    path_suffix = Path(path).suffix.lower().lstrip(".")
    if path_suffix and path_suffix != "strm":
        return path_suffix
    return "mkv"


# -- 内容指纹（缓存键素材，覆盖 DTO 读取的全部输入） ----------------------

_ITEM_FP_FIELDS = (
    "type", "id", "name", "sort_name", "overview", "runtime_ticks",
    "path", "child_count", "recursive_item_count", "parent_id",
    "library_id", "year", "added_at", "tmdb_id", "community_rating",
    "official_rating", "poster_path", "updated_at", "backdrop_path",
    "logo_path", "thumb_path",
    "season_no", "series_id", "series_name", "episode_no", "season_name",
    "series_poster_path", "series_updated_at", "series_backdrop_path",
    "source_path", "file_size", "keywords_json", "custom_tags_json",
    "collection_tmdb_id", "collection_name", "vote_count",
    "person_birthday", "person_deathday", "person_place_of_birth",
    "person_department", "member_count", "item_count",
)


def _genres_key(item: dict) -> tuple:
    raw = item.get("genres_json")
    if isinstance(raw, list):
        return (1, tuple(str(g) for g in raw))
    return (0, str(raw or "[]"))


def _item_fingerprint(item: dict) -> tuple:
    """条目静态字段指纹（item_dto/media_source/container_of 读取面）。"""
    return tuple(item.get(f) for f in _ITEM_FP_FIELDS) + (_genres_key(item),)


def _people_signature(people: list[dict] | None) -> tuple:
    """演职员签名（people_dto 读取面，顺序敏感）。"""
    return tuple(
        (p.get("person_id") or p.get("id"), p.get("name"), p.get("role"),
         p.get("kind"), p.get("poster_path"),
         p.get("person_updated_at") or p.get("updated_at"))
        for p in people or [])


def _media_fingerprint(media_info: dict | None) -> tuple | None:
    """真实媒体信息指纹。DB 行（带 item_id）的 streams 由
    streams_json 解析而来，直接以原文为键（精确且便宜）；
    手工构造的 media_info 用流数组全部键值元组（输出流透传
    全部键，须全覆盖；值不可哈希时 repr 兜底）。"""
    if not media_info:
        return None
    streams_json = media_info.get("streams_json")
    if isinstance(streams_json, str) and "item_id" in media_info:
        streams_key: tuple = ("json", streams_json)
    else:
        streams = media_info.get("streams") or []
        if streams:
            try:
                streams_key = tuple(
                    tuple(s.items()) if isinstance(s, dict)
                    else (("raw", repr(s)),)
                    for s in streams)
                hash(streams_key)
            except TypeError:
                streams_key = (("repr", repr(streams)),)
        else:
            streams_key = ()
    return (media_info.get("updated_at"), media_info.get("size_bytes"),
            media_info.get("container"), media_info.get("bitrate"),
            streams_key)


def _subs_signature(subtitles: list[dict] | None) -> tuple:
    """外挂字幕签名（_combined_streams 读取面）。"""
    return tuple(
        (s.get("path"), s.get("codec"), s.get("language"))
        for s in subtitles or [])


def _versions_signature(versions: list[dict]) -> tuple:
    return tuple(
        (_item_fingerprint(v["item"]),
         _media_fingerprint(v.get("media_info")),
         _subs_signature(v.get("subtitles")),
         str(v.get("name") or ""))
        for v in versions)


def _normalize_real_streams(streams: list[dict] | None) -> list[dict]:
    """真实流清洗：补齐 Type/Codec/Index/IsDefault，索引冲突时顺延。"""
    out: list[dict] = []
    used: set[int] = set()
    for raw in streams or []:
        if not isinstance(raw, dict):
            continue
        stream = dict(raw)
        stream_type = str(stream.get("Type") or "")
        if stream_type not in ("Video", "Audio", "Subtitle"):
            continue
        stream["Codec"] = str(stream.get("Codec") or "").lower()
        try:
            index = int(stream.get("Index"))
        except (TypeError, ValueError):
            index = len(out)
        while index in used:
            index += 1
        used.add(index)
        stream["Index"] = index
        stream["IsDefault"] = bool(stream.get("IsDefault"))
        stream["IsForced"] = bool(stream.get("IsForced"))
        stream["IsExternal"] = bool(stream.get("IsExternal"))
        out.append(stream)
    if out and not any(s.get("IsDefault") for s in out):
        for stream in out:
            if stream["Type"] in ("Video", "Audio"):
                stream["IsDefault"] = True
    out.sort(key=lambda s: int(s.get("Index") or 0))
    return out


def _combined_streams(
    item: dict, subtitles: list[dict] | None,
    media_info: dict | None, token: str, url_item_id: str = "",
) -> tuple[list[dict], dict[int, dict]]:
    """组装流数组并返回 {外挂字幕流 Index: 字幕行} 映射。

    真实流优先；真实流中的外挂字幕与 ms_subtitles 同路径时复用其
    Index 并补 DeliveryUrl，不重复追加；其余外挂字幕 Index 从
    现有最大索引 +1 起。无真实流时用文件名解析兜底。
    url_item_id 为字幕 DeliveryUrl 首段条目 id（多版本副版本时
    为主条目 id，URL 形如 /Videos/{主}/{版本}/Subtitles/...）。
    """
    item_id = str(item.get("id"))
    url_id = str(url_item_id or item_id)
    real = _normalize_real_streams(
        (media_info or {}).get("streams") if media_info else None)
    streams = real if real else parse_filename_streams(item)
    by_path: dict[str, dict] = {}
    for stream in streams:
        if stream["Type"] == "Subtitle" and stream.get("IsExternal"):
            path = str(stream.get("Path") or "")
            if path:
                by_path[path] = stream
    next_index = max(
        (int(s.get("Index") or 0) for s in streams), default=-1) + 1
    mapping: dict[int, dict] = {}
    for sub in subtitles or []:
        sub_path = str(sub.get("path") or "")
        ext = str(sub.get("codec") or "srt").lower().lstrip(".")
        existing = by_path.get(sub_path) if sub_path else None
        if existing is not None:
            stream_index = int(existing["Index"])
            delivery = (
                f"/Videos/{url_id}/{item_id}/Subtitles/{stream_index}"
                f"/Stream.{ext}")
            if token:
                delivery += f"?api_key={token}"
            existing["DeliveryMethod"] = "External"
            existing["DeliveryUrl"] = delivery
            if not existing.get("Language"):
                existing["Language"] = str(sub.get("language") or "")
            mapping[stream_index] = sub
            continue
        stream_index = next_index
        next_index += 1
        delivery = (
            f"/Videos/{url_id}/{item_id}/Subtitles/{stream_index}"
            f"/Stream.{ext}")
        if token:
            delivery += f"?api_key={token}"
        streams.append({
            "Type": "Subtitle",
            "Codec": ext,
            "Index": stream_index,
            "Language": str(sub.get("language") or ""),
            "IsDefault": False,
            "IsForced": False,
            "IsExternal": True,
            "DeliveryMethod": "External",
            "DeliveryUrl": delivery,
            "Path": sub_path,
        })
        mapping[stream_index] = sub
    streams.sort(key=lambda s: int(s.get("Index") or 0))
    return streams, mapping


def _combined_streams_cached(
    item: dict, subtitles: list[dict] | None,
    media_info: dict | None, token: str, url_item_id: str = "",
) -> tuple[list[dict], dict[int, dict]]:
    """_combined_streams 的缓存版：返回流字典的浅拷贝，缓存内
    原件不外泄（调用方改写 DeliveryUrl 等字段不污染缓存）。"""
    key = (
        str(item.get("id")), str(url_item_id or item.get("id") or ""),
        str(token or ""), _media_fingerprint(media_info),
        _subs_signature(subtitles),
        str(item.get("source_path") or ""), str(item.get("path") or ""),
    )
    try:
        hash(key)
    except TypeError:
        return _combined_streams(item, subtitles, media_info, token,
                                 url_item_id)
    hit = _cache_get(_combined_streams_cache, key)
    if hit is not None:
        _stat("streams_hit")
        streams, mapping = hit
        return [dict(s) for s in streams], dict(mapping)
    _stat("streams_miss")
    streams, mapping = _combined_streams(
        item, subtitles, media_info, token, url_item_id)
    _cache_put(_combined_streams_cache, key,
               ([dict(s) for s in streams], dict(mapping)),
               _STREAMS_CACHE_MAX)
    return streams, mapping


def media_streams_for(
    item: dict, subtitles: list[dict] | None = None,
    media_info: dict | None = None, token: str = "",
    url_item_id: str = "",
) -> list[dict]:
    """条目有效流数组（真实流 > 文件名兜底，外挂字幕已合并）。"""
    streams, _mapping = _combined_streams_cached(
        item, subtitles, media_info, token, url_item_id)
    return streams


def subtitle_for_stream_index(
    item: dict, subtitles: list[dict] | None,
    media_info: dict | None, stream_index: int,
) -> dict | None:
    """按流 Index 反查外挂字幕行（字幕下载端点用，与 DTO 同口径）。"""
    _streams, mapping = _combined_streams_cached(
        item, subtitles, media_info, "")
    return mapping.get(int(stream_index))


def media_source(
    item: dict, token: str = "", subtitles: list[dict] | None = None,
    media_info: dict | None = None, name: str = "",
    url_item_id: str = "", source_id: str = "",
) -> dict:
    """PlaybackInfo 的 MediaSource（直链直出，不转码）。

    media_info 为 ms_media_streams 行（真实流/Size/Container/Bitrate）；
    无真实流时文件名解析兜底。Size/Bitrate 有值才写。
    多版本：name 带来源区分；url_item_id 为 DirectStreamUrl 的
    条目 id（主条目），source_id 非空时 URL 带 MediaSourceId
    指向本版本行，字幕 DeliveryUrl 同步用 url_item_id 首段。
    """
    item_id = str(item.get("id"))
    info = media_info or {}
    streams = media_streams_for(
        item, subtitles, media_info, token, url_item_id)
    direct_url = f"/Videos/{url_item_id or item_id}/stream?Static=true"
    if source_id:
        direct_url += f"&MediaSourceId={source_id}"
    if token:
        direct_url += f"&api_key={token}"
    container = str(info.get("container") or "").lower().lstrip(".")
    if not container:
        container = container_of(item)
    size_bytes = info.get("size_bytes") or item.get("file_size")
    try:
        size_bytes = int(size_bytes) if size_bytes else 0
    except (TypeError, ValueError):
        size_bytes = 0
    runtime_ticks = int(item.get("runtime_ticks") or 0)
    bitrate = info.get("bitrate")
    try:
        bitrate = int(bitrate) if bitrate else 0
    except (TypeError, ValueError):
        bitrate = 0
    if not bitrate and size_bytes > 0 and runtime_ticks > 0:
        bitrate = int(size_bytes * 8 / (runtime_ticks / 10_000_000))
    if not bitrate:
        bitrate = sum(
            int(s.get("BitRate") or 0) for s in streams
            if isinstance(s.get("BitRate"), (int, float)))
    source: dict[str, Any] = {
        "Id": item_id,
        "Name": str(name or item.get("name") or ""),
        "Path": str(item.get("source_path") or item.get("path") or ""),
        "Protocol": "Http",
        "Container": container,
        "SupportsDirectStream": True,
        "SupportsDirectPlay": True,
        "SupportsTranscoding": False,
        "DirectStreamUrl": direct_url,
        "RunTimeTicks": runtime_ticks,
        "MediaStreams": streams,
    }
    if size_bytes > 0:
        source["Size"] = size_bytes
    if bitrate > 0:
        source["Bitrate"] = bitrate
    return source


def people_dto(people: list[dict] | None) -> list[dict]:
    """演职员链接行 -> Emby People 数组（Name/Id/Role/Type/PrimaryImageTag）。

    结果按演职员签名缓存（同剧多集共享一份构建）；返回条目级拷贝，
    调用方改写不污染缓存。"""
    return [dict(p) for p in _people_dto_shared(people)]


def _people_dto_shared(
    people: list[dict] | None, signature: tuple | None = None,
) -> list[dict]:
    """people_dto 的共享版（缓存原件，调用方按不可变使用）。"""
    if not people:
        return []
    if signature is None:
        try:
            signature = _people_signature(people)
            hash(signature)
        except (TypeError, AttributeError):
            return _build_people_dto(people)
    hit = _cache_get(_people_dto_cache, signature)
    if hit is not None:
        _stat("people_hit")
        return hit
    _stat("people_miss")
    built = _build_people_dto(people)
    _cache_put(_people_dto_cache, signature, built, _PEOPLE_CACHE_MAX)
    return built


def _build_people_dto(people: list[dict] | None) -> list[dict]:
    out: list[dict] = []
    for person in people or []:
        person_id = int(person.get("person_id") or person.get("id") or 0)
        if not person_id:
            continue
        entry: dict[str, Any] = {
            "Name": str(person.get("name") or ""),
            "Id": str(person_id),
            "Role": str(person.get("role") or ""),
            "Type": str(person.get("kind") or "Actor"),
        }
        poster = str(person.get("poster_path") or "")
        if poster:
            entry["PrimaryImageTag"] = image_tag(
                poster, person.get("person_updated_at")
                or person.get("updated_at"))
        out.append(entry)
    return out


def _static_cache_key(
    item: dict, server_id: str, token: str,
    subtitles: list[dict] | None, include_media_sources: bool,
    people: list[dict] | None, media_info: dict | None,
    include_media_streams: bool, versions: list[dict] | None,
) -> tuple | None:
    """静态 DTO 缓存键：(条目 id, 变体签名, 全部输入指纹)。

    变体签名对应 Fields 映射出的输出面（MediaSources/MediaStreams/
    People 是否输出）；token 仅在输出含流 URL 时入键。指纹不可
    哈希（如字段为异类容器）时返回 None 走直算。"""
    item_type = str(item.get("type") or "movie")
    item_id = int(item.get("id") or 0)
    if item_id <= 0:
        return None
    is_person = item_type == "person"
    playable = item_type in PLAYABLE_TYPES
    sources_eff = bool(include_media_sources and playable)
    streams_eff = bool(
        not sources_eff and include_media_streams and playable)
    people_present = people is not None and not is_person
    multi = bool(sources_eff and versions and len(versions) > 1)
    uses_media = (sources_eff and not multi) or streams_eff
    key = (
        item_id, str(server_id), item_type,
        sources_eff, streams_eff, people_present,
        _item_fingerprint(item),
        _people_signature(people) if people_present else None,
        _versions_signature(versions) if multi else None,
        _media_fingerprint(media_info) if uses_media else None,
        _subs_signature(subtitles) if uses_media else None,
        str(token or "") if (sources_eff or streams_eff) else "",
    )
    try:
        hash(key)
    except TypeError:
        return None
    return key


def _build_static_dto(
    item: dict, server_id: str, token: str = "",
    subtitles: list[dict] | None = None,
    include_media_sources: bool = False,
    people: list[dict] | None = None,
    media_info: dict | None = None,
    include_media_streams: bool = False,
    versions: list[dict] | None = None,
    people_signature: tuple | None = None,
) -> dict:
    """静态 DTO 构建（UserData 占位 None，物化时叠加）。

    versions 为多版本组（主版本在首位，每项含 item/media_info/
    subtitles/name）：MediaSources 输出全部版本，顶层
    MediaStreams 用主版本流；单版本或未传时保持旧口径。
    """
    item_type = str(item.get("type") or "movie")
    item_id = int(item.get("id") or 0)
    year = item.get("year")
    is_person = item_type == "person"
    dto: dict[str, Any] = {
        "Id": str(item_id),
        "Name": str(item.get("name") or ""),
        "ServerId": server_id,
        "Type": TYPE_MAP.get(item_type, "Movie"),
        "SortName": str(item.get("sort_name") or item.get("name") or ""),
        "Overview": str(item.get("overview") or ""),
        "RunTimeTicks": int(item.get("runtime_ticks") or 0),
        "Path": str(item.get("path") or ""),
        "IsFolder": item_type in ("series", "season", "folder", "boxset"),
        "MediaType": "" if is_person or item_type in ("folder", "boxset") else "Video",
        "LocationType": "FileSystem",
        "ChildCount": int(item.get("child_count") or 0),
        "RecursiveItemCount": int(item.get("recursive_item_count") or 0),
        "Genres": parse_genres(item),
        "UserData": None,
        "ImageTags": {},
        "BackdropImageTags": [],
    }
    if people is not None and not is_person:
        dto["People"] = _people_dto_shared(people, people_signature)
    parent_id = item.get("parent_id")
    if parent_id:
        dto["ParentId"] = str(int(parent_id))
    elif item.get("library_id"):
        dto["ParentId"] = library_view_id(int(item["library_id"]))
    if year:
        dto["ProductionYear"] = int(year)
        dto["PremiereDate"] = f"{int(year):04d}-01-01T00:00:00.0000000Z"
    if item.get("added_at"):
        dto["DateCreated"] = emby_datetime(item.get("added_at"))
    if item.get("tmdb_id"):
        dto["ProviderIds"] = {"Tmdb": str(int(item["tmdb_id"]))}
    if item.get("community_rating") is not None:
        dto["CommunityRating"] = float(item["community_rating"])
    if item.get("official_rating"):
        dto["OfficialRating"] = str(item["official_rating"])
    # 第 4 批：标签（自定义+关键词）/票数/合集/人物资料
    tags = parse_json_list(item.get("custom_tags_json"))
    for keyword in parse_json_list(item.get("keywords_json")):
        if keyword not in tags:
            tags.append(keyword)
    if tags:
        dto["Tags"] = tags
        dto["TagItems"] = [{"Name": t, "Id": t} for t in tags]
    if item.get("vote_count") is not None:
        dto["VoteCount"] = int(item["vote_count"])
    if item_type == "boxset":
        dto["ChildCount"] = int(
            item.get("member_count") or item.get("child_count") or 0)
        dto["RecursiveItemCount"] = int(
            item.get("item_count")
            or item.get("recursive_item_count") or 0)
    if is_person:
        if item.get("person_birthday"):
            dto["BirthDate"] = (
                f"{item['person_birthday']}T00:00:00.0000000Z")
            dto["PremiereDate"] = dto["BirthDate"]
        if item.get("person_deathday"):
            dto["DeathDate"] = (
                f"{item['person_deathday']}T00:00:00.0000000Z")
            dto["EndDate"] = dto["DeathDate"]
        if item.get("person_place_of_birth"):
            dto["PlaceOfBirth"] = str(item["person_place_of_birth"])
        if item.get("person_department"):
            dto["Department"] = str(item["person_department"])
    image_tags: dict[str, str] = {}
    poster = str(item.get("poster_path") or "")
    if poster:
        tag = image_tag(poster, item.get("updated_at"))
        image_tags["Primary"] = tag
        if is_person:
            dto["PrimaryImageTag"] = tag
    for kind, field_name in (("Logo", "logo_path"), ("Thumb", "thumb_path")):
        rel = str(item.get(field_name) or "")
        if rel:
            image_tags[kind] = image_tag(rel, item.get("updated_at"))
    dto["ImageTags"] = image_tags
    backdrop = str(item.get("backdrop_path") or "")
    if backdrop:
        dto["BackdropImageTags"] = [image_tag(backdrop, item.get("updated_at"))]
    if item_type == "season":
        if item.get("season_no") is not None:
            dto["IndexNumber"] = int(item["season_no"])
        series_id = item.get("series_id") or parent_id
        if series_id:
            dto["SeriesId"] = str(int(series_id))
        if item.get("series_name"):
            dto["SeriesName"] = str(item["series_name"])
    if item_type == "episode":
        if item.get("episode_no") is not None:
            dto["IndexNumber"] = int(item["episode_no"])
        if item.get("season_no") is not None:
            dto["ParentIndexNumber"] = int(item["season_no"])
        if parent_id:
            dto["SeasonId"] = str(int(parent_id))
        if item.get("season_name"):
            dto["SeasonName"] = str(item["season_name"])
        if item.get("series_id"):
            dto["SeriesId"] = str(int(item["series_id"]))
        if item.get("series_name"):
            dto["SeriesName"] = str(item["series_name"])
        if item.get("series_poster_path"):
            dto["SeriesPrimaryImageTag"] = image_tag(
                str(item["series_poster_path"]), item.get("series_updated_at"))
            dto["SeriesPrimaryImageItemId"] = str(int(item["series_id"]))
        if item.get("series_backdrop_path"):
            dto["ParentBackdropItemId"] = str(int(item["series_id"]))
            dto["ParentBackdropImageTags"] = [image_tag(
                str(item["series_backdrop_path"]),
                item.get("series_updated_at"))]
    if item_type in PLAYABLE_TYPES:
        dto["VideoType"] = "VideoFile"
        dto["CanDownload"] = True
    if include_media_sources and item_type in PLAYABLE_TYPES:
        if versions and len(versions) > 1:
            sources = [
                media_source(
                    v["item"], token, v.get("subtitles"),
                    v.get("media_info"), name=str(v.get("name") or ""),
                    url_item_id=str(item_id),
                    source_id=str(v["item"].get("id")))
                for v in versions]
            dto["MediaSources"] = sources
            dto["MediaStreams"] = sources[0]["MediaStreams"]
        else:
            source = media_source(item, token, subtitles, media_info)
            dto["MediaSources"] = [source]
            dto["MediaStreams"] = source["MediaStreams"]
    elif include_media_streams and item_type in PLAYABLE_TYPES:
        dto["MediaStreams"] = media_streams_for(
            item, subtitles, media_info, token)
    return dto


def _materialize_dto(static: dict, userdata: dict) -> dict:
    """静态 DTO + 本请求 UserData -> 可交付 DTO。

    容器层浅拷贝（list/dict/MediaSource 字典），叶子字典
    （People/MediaStreams 条目）按不可变共享，调用方增删列表
    元素不污染缓存。键序与直算一致（UserData 占位原位替换）。"""
    out: dict[str, Any] = {}
    for key_name, value in static.items():
        if key_name == "UserData":
            out[key_name] = userdata
        elif key_name == "MediaSources":
            sources = []
            for source in value:
                copied = dict(source)
                copied["MediaStreams"] = list(
                    source.get("MediaStreams") or [])
                sources.append(copied)
            out[key_name] = sources
        elif isinstance(value, list):
            out[key_name] = list(value)
        elif isinstance(value, dict):
            out[key_name] = dict(value)
        else:
            out[key_name] = value
    return out


def _get_static_dto(
    item: dict, server_id: str, token: str,
    subtitles: list[dict] | None, include_media_sources: bool,
    people: list[dict] | None, media_info: dict | None,
    include_media_streams: bool, versions: list[dict] | None,
    key: tuple | None = None,
) -> tuple[tuple | None, dict]:
    """取静态 DTO（缓存命中或直算回填），返回 (缓存键, 静态 DTO)。

    key 预先算好时传入，避免重复指纹计算。"""
    if key is None:
        key = _static_cache_key(
            item, server_id, token, subtitles, include_media_sources,
            people, media_info, include_media_streams, versions)
    if key is None:
        return None, _build_static_dto(
            item, server_id, token, subtitles, include_media_sources,
            people, media_info, include_media_streams, versions)
    is_person = str(item.get("type") or "movie") == "person"
    cache = _person_static_dto_cache if is_person else _static_dto_cache
    maxsize = _PERSON_STATIC_CACHE_MAX if is_person else _STATIC_CACHE_MAX
    hit = _cache_get(cache, key)
    if hit is not None:
        _stat("static_hit")
        return key, hit
    _stat("static_miss")
    static = _build_static_dto(
        item, server_id, token, subtitles, include_media_sources,
        people, media_info, include_media_streams, versions,
        people_signature=key[7])
    _cache_put(cache, key, static, maxsize)
    return key, static


def item_dto(
    item: dict, server_id: str, playstate: dict | None = None,
    token: str = "", subtitles: list[dict] | None = None,
    include_media_sources: bool = False,
    people: list[dict] | None = None,
    media_info: dict | None = None,
    include_media_streams: bool = False,
    versions: list[dict] | None = None,
) -> dict:
    """ms_items 行 -> BaseItemDto（静态部分走内容指纹缓存，
    UserData 每请求叠加，输出与直算逐字段一致）。"""
    userdata = user_data(item, playstate)
    _key, static = _get_static_dto(
        item, server_id, token, subtitles, include_media_sources,
        people, media_info, include_media_streams, versions)
    return _materialize_dto(static, userdata)


def _dumps_dto(dto: dict) -> bytes:
    """与 Starlette JSONResponse.render 同口径序列化（字节等价）。"""
    return json.dumps(
        dto, ensure_ascii=False, allow_nan=False,
        separators=(",", ":")).encode("utf-8")


def item_dto_json_bytes(
    item: dict, server_id: str, playstate: dict | None = None,
    token: str = "", subtitles: list[dict] | None = None,
    include_media_sources: bool = False,
    people: list[dict] | None = None,
    media_info: dict | None = None,
    include_media_streams: bool = False,
    versions: list[dict] | None = None,
) -> bytes:
    """单条 DTO 的 JSON 片段（列表响应拼接用）。

    片段按 (静态缓存键, UserData 值元组) 缓存：同条目同播放
    状态的重复列表请求零序列化；不同用户 UserData 不同即
    不同键，不串扰。字节与 item_dto 后经 JSONResponse 渲染
    完全一致。"""
    userdata = user_data(item, playstate)
    key = _static_cache_key(
        item, server_id, token, subtitles, include_media_sources,
        people, media_info, include_media_streams, versions)
    if key is None:
        _none, static = _get_static_dto(
            item, server_id, token, subtitles, include_media_sources,
            people, media_info, include_media_streams, versions)
        return _dumps_dto(_materialize_dto(static, userdata))
    userdata_key = (
        userdata["PlaybackPositionTicks"], userdata["PlayCount"],
        userdata["IsFavorite"], userdata["Played"],
        userdata["PlayedPercentage"], userdata.get("LastPlayedDate", ""))
    json_key = (key, userdata_key)
    is_person = str(item.get("type") or "movie") == "person"
    cache = _person_json_cache if is_person else _item_json_cache
    maxsize = _PERSON_JSON_CACHE_MAX if is_person else _JSON_CACHE_MAX
    hit = _cache_get(cache, json_key)
    if hit is not None:
        _stat("json_hit")
        return hit
    _stat("json_miss")
    _key, static = _get_static_dto(
        item, server_id, token, subtitles, include_media_sources,
        people, media_info, include_media_streams, versions, key=key)
    body = _dumps_dto(_materialize_dto(static, userdata))
    _cache_put(cache, json_key, body, maxsize)
    return body


def library_dto(library: dict, server_id: str, child_count: int = 0,
                recursive_count: int = 0, cover_tag: str = "") -> dict:
    """ms_libraries 行 -> CollectionFolder DTO（Views 条目）。

    cover_tag 为库封面（蒙太奇）tag：有封面时 ImageTags/Backdrop
    带 Primary/Backdrop，播放器据此取 /Items/{lib}/Images/Primary。
    """
    lib_type = str(library.get("lib_type") or "mixed").lower()
    collection_type = lib_type if lib_type in (
        "movies", "tvshows", "homevideos") else ""
    return {
        "Id": library_view_id(int(library.get("id") or 0)),
        "Name": str(library.get("name") or ""),
        "ServerId": server_id,
        "Type": "CollectionFolder",
        "CollectionType": collection_type,
        "IsFolder": True,
        "LocationType": "FileSystem",
        "Path": str(library.get("path") or ""),
        "ChildCount": int(child_count),
        "RecursiveItemCount": int(recursive_count),
        "ImageTags": {"Primary": cover_tag} if cover_tag else {},
        "BackdropImageTags": [cover_tag] if cover_tag else [],
        "UserData": {
            "PlaybackPositionTicks": 0, "PlayCount": 0,
            "IsFavorite": False, "Played": False, "PlayedPercentage": 0.0,
        },
    }


def user_dto(user: dict, server_id: str) -> dict:
    """ms_users 行 -> Emby UserDto。"""
    is_admin = bool(int(user.get("is_admin") or 0))
    has_password = bool(str(user.get("password_hash") or ""))
    return {
        "Name": str(user.get("name") or ""),
        "ServerId": server_id,
        "Id": str(int(user.get("id") or 0)),
        "HasPassword": has_password,
        "HasConfiguredPassword": has_password,
        "HasConfiguredEasyPassword": False,
        "EnableAutoLogin": False,
        "Configuration": {
            "PlayDefaultAudioTrack": True,
            "SubtitleLanguagePreference": "",
            "DisplayMissingEpisodes": False,
            "GroupedFolders": [],
            "SubtitleMode": "Default",
            "DisplayCollectionsView": False,
            "EnableLocalPassword": False,
            "OrderedViews": [],
            "LatestItemsExcludes": [],
            "MyMediaExcludes": [],
            "HidePlayedInLatest": True,
            "RememberAudioSelections": True,
            "RememberSubtitleSelections": True,
            "EnableNextEpisodeAutoPlay": True,
        },
        "Policy": {
            "IsAdministrator": is_admin,
            "IsHidden": False,
            "IsDisabled": False,
            "EnableRemoteAccess": True,
            "EnableLiveTvAccess": False,
            "EnableMediaPlayback": True,
            "EnableAudioPlaybackTranscoding": False,
            "EnableVideoPlaybackTranscoding": False,
            "EnablePlaybackRemuxing": False,
            "EnableContentDeletion": False,
            "EnableContentDownloading": True,
            "EnableSyncTranscoding": False,
            "EnableMediaConversion": False,
            "EnableAllDevices": True,
            "EnableAllChannels": True,
            "EnableAllFolders": True,
            "InvalidLoginAttemptCount": 0,
            "LoginAttemptsBeforeLockout": -1,
            "MaxActiveSessions": 0,
            "EnablePublicSharing": False,
            "BlockedMediaFolders": [],
            "BlockedChannels": [],
            "RemoteClientBitrateLimit": 0,
            "AuthenticationProviderId": "",
            "PasswordResetProviderId": "",
        },
    }


def image_media_type(path: Path) -> str:
    if str(path).lower().endswith(".webp"):
        return "image/webp"
    guessed, _enc = mimetypes.guess_type(str(path))
    return guessed or "image/jpeg"
