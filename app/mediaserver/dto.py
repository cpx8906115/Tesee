"""Emby DTO 组装：BaseItemDto / UserDto / MediaSource / UserData。

Ticks = 秒 × 10^7。Id 一律字符串；媒体库视图 Id 为 ``lib-{id}``
（与条目数字 Id 区分，客户端原样回传作 ParentId）。
"""

from __future__ import annotations

import hashlib
import json
import mimetypes
from datetime import datetime, timezone
from pathlib import Path
from typing import Any

TYPE_MAP = {
    "movie": "Movie",
    "series": "Series",
    "season": "Season",
    "episode": "Episode",
    "person": "Person",
}
LIBRARY_ID_PREFIX = "lib-"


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
    text = str(value or "").strip()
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
    digest = hashlib.sha1(
        f"{rel_path}|{updated_at or ''}".encode("utf-8")).hexdigest()
    return digest[:16]


def parse_genres(item: dict) -> list[str]:
    raw = item.get("genres_json")
    if isinstance(raw, list):
        return [str(g) for g in raw if str(g)]
    try:
        parsed = json.loads(str(raw or "[]"))
    except (TypeError, ValueError):
        return []
    if isinstance(parsed, list):
        return [str(g) for g in parsed if str(g)]
    return []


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
    source = str(item.get("source_path") or item.get("path") or "")
    suffix = Path(source.split("?")[0]).suffix.lower().lstrip(".")
    if suffix in ("mp4", "mkv", "avi", "mov", "wmv", "m4v", "ts", "webm"):
        return suffix
    path_suffix = Path(str(item.get("path") or "")).suffix.lower().lstrip(".")
    if path_suffix and path_suffix != "strm":
        return path_suffix
    return "mkv"


def media_source(
    item: dict, token: str = "", subtitles: list[dict] | None = None
) -> dict:
    """PlaybackInfo 的 MediaSource（直链直出，不转码）。"""
    item_id = str(item.get("id"))
    streams: list[dict] = [
        {"Type": "Video", "Codec": "h264", "Index": 0, "IsDefault": True},
        {"Type": "Audio", "Codec": "aac", "Index": 1, "IsDefault": True},
    ]
    for offset, sub in enumerate(subtitles or []):
        stream_index = 2 + offset
        ext = str(sub.get("codec") or "srt").lower().lstrip(".")
        delivery = (
            f"/Videos/{item_id}/{item_id}/Subtitles/{stream_index}"
            f"/Stream.{ext}")
        if token:
            delivery += f"?api_key={token}"
        streams.append({
            "Type": "Subtitle",
            "Codec": ext,
            "Index": stream_index,
            "Language": str(sub.get("language") or ""),
            "IsExternal": True,
            "DeliveryMethod": "External",
            "DeliveryUrl": delivery,
            "Path": str(sub.get("path") or ""),
        })
    direct_url = f"/Videos/{item_id}/stream?Static=true"
    if token:
        direct_url += f"&api_key={token}"
    return {
        "Id": item_id,
        "Name": str(item.get("name") or ""),
        "Path": str(item.get("source_path") or item.get("path") or ""),
        "Protocol": "Http",
        "Container": container_of(item),
        "SupportsDirectStream": True,
        "SupportsDirectPlay": True,
        "SupportsTranscoding": False,
        "DirectStreamUrl": direct_url,
        "RunTimeTicks": int(item.get("runtime_ticks") or 0),
        "MediaStreams": streams,
    }


def people_dto(people: list[dict] | None) -> list[dict]:
    """演职员链接行 -> Emby People 数组（Name/Id/Role/Type/PrimaryImageTag）。"""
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


def item_dto(
    item: dict, server_id: str, playstate: dict | None = None,
    token: str = "", subtitles: list[dict] | None = None,
    include_media_sources: bool = False,
    people: list[dict] | None = None,
) -> dict:
    """ms_items 行 -> BaseItemDto。"""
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
        "IsFolder": item_type in ("series", "season"),
        "MediaType": "" if is_person else "Video",
        "LocationType": "FileSystem",
        "ChildCount": int(item.get("child_count") or 0),
        "RecursiveItemCount": int(item.get("recursive_item_count") or 0),
        "Genres": parse_genres(item),
        "UserData": user_data(item, playstate),
        "ImageTags": {},
        "BackdropImageTags": [],
    }
    if people is not None and not is_person:
        dto["People"] = people_dto(people)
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
    poster = str(item.get("poster_path") or "")
    if poster:
        tag = image_tag(poster, item.get("updated_at"))
        dto["ImageTags"] = {"Primary": tag}
        if is_person:
            dto["PrimaryImageTag"] = tag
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
    if item_type in ("movie", "episode"):
        dto["VideoType"] = "VideoFile"
        dto["CanDownload"] = True
    if include_media_sources and item_type in ("movie", "episode"):
        dto["MediaSources"] = [media_source(item, token, subtitles)]
    return dto


def library_dto(library: dict, server_id: str, child_count: int = 0,
                recursive_count: int = 0) -> dict:
    """ms_libraries 行 -> CollectionFolder DTO（Views 条目）。"""
    lib_type = str(library.get("lib_type") or "mixed").lower()
    collection_type = lib_type if lib_type in ("movies", "tvshows") else ""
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
        "ImageTags": {},
        "BackdropImageTags": [],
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
    guessed, _enc = mimetypes.guess_type(str(path))
    return guessed or "image/jpeg"
