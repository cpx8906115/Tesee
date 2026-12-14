"""TMDB 元数据适配层：把 app.tmdb.TMDBClient 的搜索/详情结果归一化为
扫描器与导入器共用的 MediaMeta 结构（标题/简介/年份/海报/背景/流派/
时长/季集信息），并提供图片下载缓存工具。

TMDBClient 本身只返回 TMDBMatch（无简介与图片路径），故本层优先走其
底层 JSON 接口（``_get_json`` + ``_params``）取完整详情；注入的测试
假客户端可实现下列任一形态，均可被适配：

- 高层接口：``movie_meta/tv_meta/season_meta/search_movie_meta/
  search_tv_meta``（已是 MetaClient 形态，直接使用）；
- 详情接口：``get_movie_detail/get_tv_detail/get_season_detail``
  返回 TMDB 原始 JSON dict，搜索走 ``search_movie/search_tv``；
- TMDBClient 本体：``_get_json/_params`` + ``search_*``/``get_*``；
- 仅 TMDBMatch 形态：``get_movie/get_tv/search_*``（无简介/图片，
  流派由 genre_ids 映射中文名）。
"""

from __future__ import annotations

import asyncio
import hashlib
import inspect
import logging
import re
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Awaitable, Callable
from urllib.parse import urlsplit, urlunsplit

logger = logging.getLogger("mymedia.mediaserver.tmdb_meta")

TMDB_IMAGE_BASE = "https://image.tmdb.org/t/p"
POSTER_SIZE = "w500"
BACKDROP_SIZE = "w1280"
STILL_SIZE = "w300"
LOGO_SIZE = "w300"
PROFILE_SIZE = "w185"

#: 图片类型 -> 落盘展示尺寸（TMDB 尺寸段）。导入/扫描下载 TMDB
#: 图片时按此改写 URL，避免 original 原图占满磁盘（实测 29G）。
IMAGE_SIZES = {
    "poster": POSTER_SIZE,
    "backdrop": BACKDROP_SIZE,
    "still": STILL_SIZE,
    "logo": LOGO_SIZE,
    "thumb": "w780",
    "profile": PROFILE_SIZE,
}

#: 省空间档（media_image_size_mode=compact）：更小的展示尺寸，
#: 海报 w342、背景 w780、剧照/Logo w185；存量超新档阈值走同一
#: 替换机制重下。
IMAGE_SIZES_COMPACT = {
    "poster": "w342",
    "backdrop": "w780",
    "still": "w185",
    "logo": "w185",
    "thumb": "w342",
    "profile": PROFILE_SIZE,
}

#: 存量替换阈值（字节）：本地文件超过阈值视为原图尺寸存量，
#: 导入器重跑时用展示尺寸重新下载覆盖（网络重下，不做本地重压缩）。
IMAGE_OVERSIZE_BYTES = {
    "poster": 150 * 1024,
    "backdrop": 400 * 1024,
    "still": 120 * 1024,
    "logo": 120 * 1024,
    "thumb": 200 * 1024,
    "profile": 80 * 1024,
}

#: 省空间档替换阈值：按 w342/w780 落盘的典型体积收紧，存量
#: w500/w1280 文件多会超过新阈值而被重下替换为小档。
IMAGE_OVERSIZE_BYTES_COMPACT = {
    "poster": 80 * 1024,
    "backdrop": 200 * 1024,
    "still": 60 * 1024,
    "logo": 60 * 1024,
    "thumb": 100 * 1024,
    "profile": 80 * 1024,
}


MOVIE_GENRES = {
    28: "动作", 12: "冒险", 16: "动画", 35: "喜剧", 80: "犯罪",
    99: "纪录", 18: "剧情", 10751: "家庭", 14: "奇幻", 36: "历史",
    27: "恐怖", 10402: "音乐", 9648: "悬疑", 10749: "爱情",
    878: "科幻", 10770: "电视电影", 53: "惊悚", 10752: "战争", 37: "西部",
}
TV_GENRES = {
    10759: "动作冒险", 16: "动画", 35: "喜剧", 80: "犯罪", 99: "纪录",
    18: "剧情", 10751: "家庭", 10762: "儿童", 9648: "悬疑",
    10763: "新闻", 10764: "真人秀", 10765: "科幻奇幻", 10766: "肥皂剧",
    10767: "脱口秀", 10768: "战争政治", 37: "西部",
}


@dataclass
class EpisodeMeta:
    episode_no: int
    name: str = ""
    overview: str = ""
    runtime_minutes: int = 0
    still_path: str = ""


@dataclass
class SeasonMeta:
    season_no: int
    name: str = ""
    overview: str = ""
    poster_path: str = ""
    episodes: dict[int, EpisodeMeta] = field(default_factory=dict)


@dataclass
class PersonMeta:
    """演职员条目：TMDB 人物 + 在本作中的角色/职务。"""

    tmdb_id: int
    name: str = ""
    role: str = ""  # 角色名（演员）或职务说明
    kind: str = "Actor"  # Actor/Director/Writer/Creator/Producer
    profile_path: str = ""  # TMDB 头像路径
    order: int = 0


@dataclass
class CollectionMeta:
    """TMDB 合集（belongs_to_collection）：id/名/简介/海报/背景。"""

    tmdb_id: int
    name: str = ""
    overview: str = ""
    poster_path: str = ""
    backdrop_path: str = ""


@dataclass
class PersonDetailMeta:
    """TMDB 人物详情：简介/生日/逝世/出生地/部门/头像。"""

    tmdb_id: int
    name: str = ""
    biography: str = ""
    birthday: str = ""
    deathday: str = ""
    place_of_birth: str = ""
    department: str = ""
    profile_path: str = ""


@dataclass
class MediaMeta:
    tmdb_id: int
    media_type: str  # movie / tv
    title: str = ""
    year: int | None = None
    overview: str = ""
    poster_path: str = ""  # TMDB 图片路径，如 /abc.jpg
    backdrop_path: str = ""
    logo_path: str = ""  # images.logos 首选（zh>en>无语言）
    thumb_path: str = ""  # images.backdrops 首选（横版缩略图）
    genres: list[str] = field(default_factory=list)
    runtime_minutes: int = 0
    episode_runtime_minutes: int = 0
    seasons: dict[int, SeasonMeta] = field(default_factory=dict)
    people: list[PersonMeta] = field(default_factory=list)
    # credits 是否成功拉取（区分「拉取失败保留旧链接」与「成功但无人」）
    people_fetched: bool = False
    # 第 4 批：合集/关键词/评分（一趟回填同请求取回）
    collection: CollectionMeta | None = None
    keywords: list[str] = field(default_factory=list)
    vote_average: float | None = None
    vote_count: int | None = None


def _year_from_date(value: Any) -> int | None:
    m = re.match(r"(\d{4})", str(value or ""))
    return int(m.group(1)) if m else None


def _genre_names(raw: Any, media_type: str) -> list[str]:
    names: list[str] = []
    table = TV_GENRES if media_type == "tv" else MOVIE_GENRES
    if isinstance(raw, list):
        for item in raw:
            if isinstance(item, dict):
                name = str(item.get("name") or "").strip()
                if not name and item.get("id") is not None:
                    name = table.get(int(item["id"]), "")
            elif isinstance(item, (int, float)):
                name = table.get(int(item), "")
            else:
                name = str(item or "").strip()
            if name and name not in names:
                names.append(name)
    return names


def meta_from_detail(data: dict, media_type: str) -> MediaMeta | None:
    """TMDB 详情 JSON -> MediaMeta。"""
    if not isinstance(data, dict) or not data.get("id"):
        return None
    if media_type == "tv":
        title = str(data.get("name") or data.get("title") or "")
        year = _year_from_date(data.get("first_air_date"))
    else:
        title = str(data.get("title") or data.get("name") or "")
        year = _year_from_date(data.get("release_date"))
    runtime = int(data.get("runtime") or 0)
    episode_runtime = 0
    run_times = data.get("episode_run_time") or []
    if isinstance(run_times, list) and run_times:
        try:
            episode_runtime = int(run_times[0] or 0)
        except (TypeError, ValueError):
            episode_runtime = 0
    images = data.get("images") if isinstance(
        data.get("images"), dict) else {}

    def _pick_image(entries: Any) -> str:
        rows = [e for e in entries or [] if isinstance(e, dict)
                and str(e.get("file_path") or "")]
        for lang in ("zh", "en", None):
            for entry in rows:
                if entry.get("iso_639_1") == lang:
                    return str(entry["file_path"])
        return str(rows[0]["file_path"]) if rows else ""

    # 关键词：movie 在 keywords.keywords、tv 在 keywords.results
    keywords: list[str] = []
    raw_keywords = data.get("keywords")
    if isinstance(raw_keywords, dict):
        entries = raw_keywords.get("keywords") \
            or raw_keywords.get("results") or []
    elif isinstance(raw_keywords, list):
        entries = raw_keywords
    else:
        entries = []
    for entry in entries or []:
        name = str(entry.get("name") or "").strip() \
            if isinstance(entry, dict) else str(entry or "").strip()
        if name and name not in keywords:
            keywords.append(name)
    collection = None
    raw_collection = data.get("belongs_to_collection")
    if isinstance(raw_collection, dict) and raw_collection.get("id"):
        try:
            collection = CollectionMeta(
                tmdb_id=int(raw_collection["id"]),
                name=str(raw_collection.get("name") or ""),
                overview=str(raw_collection.get("overview") or ""),
                poster_path=str(raw_collection.get("poster_path") or ""),
                backdrop_path=str(
                    raw_collection.get("backdrop_path") or ""))
        except (TypeError, ValueError):
            collection = None
    try:
        vote_average = float(data["vote_average"]) \
            if data.get("vote_average") is not None else None
    except (TypeError, ValueError):
        vote_average = None
    try:
        vote_count = int(data["vote_count"]) \
            if data.get("vote_count") is not None else None
    except (TypeError, ValueError):
        vote_count = None
    meta = MediaMeta(
        tmdb_id=int(data["id"]),
        media_type=media_type,
        title=title,
        year=year,
        overview=str(data.get("overview") or ""),
        poster_path=str(data.get("poster_path") or ""),
        backdrop_path=str(data.get("backdrop_path") or ""),
        logo_path=str(data.get("logo_path") or "")
        or _pick_image(images.get("logos")),
        thumb_path=str(data.get("thumb_path") or "")
        or _pick_image(images.get("backdrops")),
        genres=_genre_names(data.get("genres") or data.get("genre_ids"), media_type),
        runtime_minutes=runtime,
        episode_runtime_minutes=episode_runtime,
        collection=collection,
        keywords=keywords[:30],
        vote_average=vote_average,
        vote_count=vote_count,
    )
    for season in data.get("seasons") or []:
        if not isinstance(season, dict):
            continue
        try:
            season_no = int(season.get("season_number"))
        except (TypeError, ValueError):
            continue
        meta.seasons[season_no] = SeasonMeta(
            season_no=season_no,
            name=str(season.get("name") or ""),
            overview=str(season.get("overview") or ""),
            poster_path=str(season.get("poster_path") or ""),
        )
    return meta


#: cast 保留上限（按 TMDB order）。
CAST_LIMIT = 20
#: crew job -> Emby PersonType 映射（未列出的职务不收录）。
_CREW_KIND_BY_JOB = {
    "director": "Director",
    "writer": "Writer",
    "screenplay": "Writer",
    "creator": "Creator",
    "producer": "Producer",
    "executive producer": "Producer",
}


def _person_from_raw(raw: dict, role: str, kind: str,
                     order: int) -> PersonMeta | None:
    try:
        tmdb_id = int(raw.get("id") or 0)
    except (TypeError, ValueError):
        return None
    name = str(raw.get("name") or raw.get("original_name") or "").strip()
    if not tmdb_id or not name:
        return None
    return PersonMeta(
        tmdb_id=tmdb_id, name=name, role=str(role or ""),
        kind=kind, profile_path=str(raw.get("profile_path") or ""),
        order=int(order or 0))


def parse_credits(
    data: Any, media_type: str,
    created_by: Any = None,
) -> list[PersonMeta]:
    """TMDB credits JSON -> PersonMeta 列表。

    cast 按 order 取前 20（aggregate_credits 的 roles 取首个角色名）；
    crew 只收 Director/Writer/Creator/Producer；剧集 created_by
    （详情字段）并入 Creator。按 (tmdb_id, kind, role) 去重，
    sort_order 演员在前（order 原序），职员随后。
    """
    people: list[PersonMeta] = []
    seen: set[tuple[int, str, str]] = set()

    def _add(person: PersonMeta | None) -> None:
        if person is None:
            return
        key = (person.tmdb_id, person.kind, person.role)
        if key in seen:
            return
        seen.add(key)
        people.append(person)

    if isinstance(data, dict):
        cast = [c for c in (data.get("cast") or []) if isinstance(c, dict)]
        cast.sort(key=lambda c: (
            int(c.get("order") or 0)
            if str(c.get("order") or "").lstrip("-").isdigit() else 0))
        cast_added = 0
        for raw in cast:
            if cast_added >= CAST_LIMIT:
                break
            role = str(raw.get("character") or "")
            if not role:
                roles = raw.get("roles") or []
                if roles and isinstance(roles[0], dict):
                    role = str(roles[0].get("character") or "")
            try:
                order = int(raw.get("order") or 0)
            except (TypeError, ValueError):
                order = 0
            before = len(people)
            _add(_person_from_raw(raw, role, "Actor", order))
            if len(people) > before:
                cast_added += 1
        crew_order = CAST_LIMIT
        for raw in (data.get("crew") or []):
            if not isinstance(raw, dict):
                continue
            kind = _CREW_KIND_BY_JOB.get(
                str(raw.get("job") or "").strip().lower())
            if kind is None:
                jobs = raw.get("jobs") or []
                for job_entry in jobs:
                    if isinstance(job_entry, dict):
                        kind = _CREW_KIND_BY_JOB.get(
                            str(job_entry.get("job") or "").strip().lower())
                        if kind:
                            break
            if kind is None:
                continue
            crew_order += 1
            _add(_person_from_raw(
                raw, str(raw.get("job") or kind), kind, crew_order))
    if media_type == "tv" and isinstance(created_by, list):
        for raw in created_by:
            if isinstance(raw, dict):
                _add(_person_from_raw(raw, "Creator", "Creator", CAST_LIMIT + 100))
    people.sort(key=lambda p: (p.order, p.name))
    for index, person in enumerate(people):
        person.order = index
    return people


def season_from_detail(data: dict) -> SeasonMeta | None:
    """TMDB 季详情 JSON -> SeasonMeta（含集名/简介/时长/剧照）。"""
    if not isinstance(data, dict):
        return None
    try:
        season_no = int(data.get("season_number"))
    except (TypeError, ValueError):
        return None
    season = SeasonMeta(
        season_no=season_no,
        name=str(data.get("name") or ""),
        overview=str(data.get("overview") or ""),
        poster_path=str(data.get("poster_path") or ""),
    )
    for ep in data.get("episodes") or []:
        if not isinstance(ep, dict):
            continue
        try:
            ep_no = int(ep.get("episode_number"))
        except (TypeError, ValueError):
            continue
        season.episodes[ep_no] = EpisodeMeta(
            episode_no=ep_no,
            name=str(ep.get("name") or ""),
            overview=str(ep.get("overview") or ""),
            runtime_minutes=int(ep.get("runtime") or 0),
            still_path=str(ep.get("still_path") or ""),
        )
    return season


def person_detail_from_json(data: Any) -> PersonDetailMeta | None:
    """TMDB /person/{id} JSON -> PersonDetailMeta。"""
    if not isinstance(data, dict) or not data.get("id"):
        return None
    try:
        tmdb_id = int(data["id"])
    except (TypeError, ValueError):
        return None
    return PersonDetailMeta(
        tmdb_id=tmdb_id,
        name=str(data.get("name") or ""),
        biography=str(data.get("biography") or ""),
        birthday=str(data.get("birthday") or ""),
        deathday=str(data.get("deathday") or ""),
        place_of_birth=str(data.get("place_of_birth") or ""),
        department=str(data.get("known_for_department") or ""),
        profile_path=str(data.get("profile_path") or ""),
    )


def meta_from_match(match: Any) -> MediaMeta | None:
    """TMDBMatch -> MediaMeta（无简介/图片的降级形态）。"""
    if match is None:
        return None
    media_type = str(getattr(match, "media_type", "tv") or "tv")
    return MediaMeta(
        tmdb_id=int(getattr(match, "id", 0) or 0),
        media_type=media_type,
        title=str(getattr(match, "title", "") or ""),
        year=getattr(match, "year", None),
        genres=_genre_names(list(getattr(match, "genre_ids", []) or []), media_type),
    )


class MetaClient:
    """统一元数据客户端接口（扫描器/导入器只依赖本类的方法）。"""

    def __init__(self, client: Any) -> None:
        self.client = client

    async def _call(self, name: str, *args: Any) -> Any:
        fn = getattr(self.client, name, None)
        if not callable(fn):
            return None
        result = fn(*args)
        if inspect.isawaitable(result):
            result = await result
        return result

    async def _detail_json(self, media_type: str, tmdb_id: int) -> dict | None:
        detail_name = "get_tv_detail" if media_type == "tv" else "get_movie_detail"
        data = await self._call(detail_name, int(tmdb_id))
        if isinstance(data, dict):
            return data
        get_json = getattr(self.client, "_get_json", None)
        params_fn = getattr(self.client, "_params", None)
        if callable(get_json) and callable(params_fn):
            params = params_fn()
            if isinstance(params, dict):
                # 同请求附带 images+keywords（logo/thumb/关键词来源），
                # 不另发请求；语言限定 zh/en/无语言，避免图片列表膨胀。
                params = {**params,
                          "append_to_response": "images,keywords",
                          "include_image_language": "zh,en,null"}
            data = get_json(f"/{media_type}/{int(tmdb_id)}", params)
            if inspect.isawaitable(data):
                data = await data
            return data if isinstance(data, dict) else None
        return None

    async def _credits_json(
        self, media_type: str, tmdb_id: int
    ) -> dict | None:
        """拉 credits 原始 JSON；剧集优先 aggregate_credits，失败回落 credits。"""
        for name in ("get_credits", "credits"):
            data = await self._call(name, media_type, int(tmdb_id))
            if isinstance(data, dict):
                return data
        get_json = getattr(self.client, "_get_json", None)
        params_fn = getattr(self.client, "_params", None)
        if callable(get_json) and callable(params_fn):
            paths = (
                [f"/tv/{int(tmdb_id)}/aggregate_credits",
                 f"/tv/{int(tmdb_id)}/credits"]
                if media_type == "tv"
                else [f"/movie/{int(tmdb_id)}/credits"])
            for path in paths:
                try:
                    data = get_json(path, params_fn())
                    if inspect.isawaitable(data):
                        data = await data
                except Exception:
                    data = None
                if isinstance(data, dict) and (
                        data.get("cast") is not None
                        or data.get("crew") is not None):
                    return data
        return None

    async def credits(
        self, media_type: str, tmdb_id: int,
        created_by: Any = None,
    ) -> list[PersonMeta] | None:
        """演职员列表；拉取失败返回 None（调用方保留旧链接/下轮重试）。"""
        data = await self._credits_json(media_type, int(tmdb_id))
        if data is None:
            return None
        return parse_credits(data, media_type, created_by=created_by)

    async def _attach_people(
        self, meta: MediaMeta | None, detail: dict | None = None
    ) -> MediaMeta | None:
        if meta is None:
            return None
        created_by = (detail or {}).get("created_by") \
            if isinstance(detail, dict) else None
        try:
            people = await self.credits(
                meta.media_type, meta.tmdb_id, created_by=created_by)
        except Exception:
            people = None
        if people is not None:
            meta.people = people
            meta.people_fetched = True
        return meta

    async def is_missing(self, media_type: str, tmdb_id: int) -> bool:
        """TMDB 详情确认 404（条目已删除/合并）：终局状态，不再重试。"""
        fn = getattr(self.client, "detail_http_status", None)
        if not callable(fn):
            return False
        try:
            status = fn(media_type, int(tmdb_id))
            if inspect.isawaitable(status):
                status = await status
            return int(status or 0) == 404
        except Exception:
            return False

    async def movie_meta(self, tmdb_id: int) -> MediaMeta | None:
        data = await self._detail_json("movie", tmdb_id)
        if data:
            return await self._attach_people(
                meta_from_detail(data, "movie"), data)
        return meta_from_match(await self._call("get_movie", int(tmdb_id)))

    async def tv_meta(self, tmdb_id: int) -> MediaMeta | None:
        data = await self._detail_json("tv", tmdb_id)
        if data:
            return await self._attach_people(
                meta_from_detail(data, "tv"), data)
        return meta_from_match(await self._call("get_tv", int(tmdb_id)))

    async def person_detail(
            self, tmdb_id: int) -> PersonDetailMeta | None:
        """人物详情（简介/生日/头像）；失败返回 None 供下轮重试。"""
        for name in ("get_person_detail", "person_detail"):
            data = await self._call(name, int(tmdb_id))
            if isinstance(data, PersonDetailMeta):
                return data
            if isinstance(data, dict):
                return person_detail_from_json(data)
        get_json = getattr(self.client, "_get_json", None)
        params_fn = getattr(self.client, "_params", None)
        if callable(get_json) and callable(params_fn):
            try:
                data = get_json(f"/person/{int(tmdb_id)}", params_fn())
                if inspect.isawaitable(data):
                    data = await data
            except Exception:
                return None
            return person_detail_from_json(data)
        return None

    async def season_meta(self, tmdb_id: int, season_no: int) -> SeasonMeta | None:
        data = await self._call("get_season_detail", int(tmdb_id), int(season_no))
        if isinstance(data, dict):
            return season_from_detail(data)
        get_json = getattr(self.client, "_get_json", None)
        params_fn = getattr(self.client, "_params", None)
        if callable(get_json) and callable(params_fn):
            data = get_json(
                f"/tv/{int(tmdb_id)}/season/{int(season_no)}", params_fn())
            if inspect.isawaitable(data):
                data = await data
            if isinstance(data, dict):
                return season_from_detail(data)
        return None

    async def _search_meta(
        self, media_type: str, title: str, year: int | None,
        parsed: Any = None,
    ) -> MediaMeta | None:
        search_name = "search_tv" if media_type == "tv" else "search_movie"
        matches = await self._call(search_name, title, year)
        if not matches:
            return None
        best = None
        if parsed is not None:
            try:
                from ..tmdb import pick_best

                best, score = pick_best(list(matches), parsed)
                if best is None or score < 0.5:
                    return None
            except Exception:
                best = None
        if best is None:
            best = matches[0]
        tmdb_id = int(getattr(best, "id", 0) or 0)
        if not tmdb_id and isinstance(best, dict):
            tmdb_id = int(best.get("id") or 0)
            if tmdb_id:
                meta = meta_from_detail(best, media_type)
                if meta is not None:
                    return meta
        if not tmdb_id:
            return None
        detail = await (
            self.tv_meta(tmdb_id) if media_type == "tv"
            else self.movie_meta(tmdb_id))
        return detail or meta_from_match(best)

    async def search_movie_meta(
        self, title: str, year: int | None = None, parsed: Any = None
    ) -> MediaMeta | None:
        return await self._search_meta("movie", title, year, parsed)

    async def search_tv_meta(
        self, title: str, year: int | None = None, parsed: Any = None
    ) -> MediaMeta | None:
        return await self._search_meta("tv", title, year, parsed)


def wrap_meta_client(client: Any) -> MetaClient | None:
    """把任意形态的 TMDB 客户端包装为 MetaClient；None 原样返回。"""
    if client is None:
        return None
    if isinstance(client, MetaClient):
        return client
    if all(callable(getattr(client, name, None)) for name in (
            "movie_meta", "tv_meta", "season_meta",
            "search_movie_meta", "search_tv_meta")):
        return client  # 已是高层接口形态（测试假客户端可直接实现）
    return MetaClient(client)


def build_meta_client(settings: Any) -> MetaClient | None:
    """按设置中的 TMDB API Key 构建生产元数据客户端；未配置返回 None。"""
    api_key = ""
    try:
        getter = getattr(settings, "get_secret", None)
        api_key = str(getter("tmdb_api_key", "") if callable(getter) else "")
    except Exception:
        api_key = ""
    if not api_key:
        try:
            api_key = str(settings.get("tmdb_api_key", "") or "")
        except Exception:
            api_key = ""
    if not api_key.strip():
        return None
    from ..tmdb import TMDBClient

    return MetaClient(TMDBClient(api_key.strip()))


# ---------------------------------------------------------------------------
# 图片下载缓存
# ---------------------------------------------------------------------------

def normalize_image_size_mode(value: Any) -> str:
    """图片尺寸模式归一化：original/compact 原样，其余一律 sized。"""
    mode = str(value or "").strip().lower()
    return mode if mode in ("original", "compact") else "sized"


def image_size_for_kind(
    kind: str, fallback: str = POSTER_SIZE, mode: str = "sized",
) -> str:
    sizes = IMAGE_SIZES_COMPACT \
        if normalize_image_size_mode(mode) == "compact" else IMAGE_SIZES
    return sizes.get(str(kind or "").strip().lower(), fallback)


def oversize_threshold(kind: str, mode: str = "sized") -> int:
    table = IMAGE_OVERSIZE_BYTES_COMPACT \
        if normalize_image_size_mode(mode) == "compact" \
        else IMAGE_OVERSIZE_BYTES
    return table.get(
        str(kind or "").strip().lower(), table["poster"])


def rewrite_tmdb_image_url(
    url: str, kind: str = "poster", mode: str = "sized",
) -> str:
    """把 TMDB 图片 URL 的尺寸段改写为展示尺寸；非 TMDB 域名不改写。

    ``mode="original"`` 时原样返回（回退旧行为）。只改
    ``image.tmdb.org/t/p/<size>/...`` 的尺寸段，路径其余部分与
    查询串保持不变。
    """
    text = str(url or "").strip()
    if not text or normalize_image_size_mode(mode) == "original":
        return text
    try:
        parts = urlsplit(text)
    except ValueError:
        return text
    if (parts.hostname or "").lower() != "image.tmdb.org":
        return text
    segments = parts.path.split("/")
    # ['', 't', 'p', '<size>', '<file>', ...]
    if len(segments) < 5 or segments[1] != "t" or segments[2] != "p" \
            or not segments[3]:
        return text
    segments[3] = image_size_for_kind(kind, mode=mode)
    return urlunsplit(parts._replace(path="/".join(segments)))


def _kind_for_size(size: str) -> str:
    return "backdrop" if str(size or "") == BACKDROP_SIZE else "poster"


def image_url(
    tmdb_path: str, size: str = POSTER_SIZE,
    kind: str | None = None, mode: str = "sized",
) -> str:
    path = str(tmdb_path or "").strip()
    if not path:
        return ""
    effective_kind = kind or _kind_for_size(size)
    if path.startswith(("http://", "https://")):
        return rewrite_tmdb_image_url(path, effective_kind, mode)
    effective_size = image_size_for_kind(effective_kind, size, mode=mode) \
        if kind else size
    return (f"{TMDB_IMAGE_BASE}/{effective_size}"
            f"{path if path.startswith('/') else '/' + path}")


def original_image_url(tmdb_path: str) -> str:
    """原图 URL（改写尺寸下载失败时的回退目标）。"""
    path = str(tmdb_path or "").strip()
    if not path:
        return ""
    if path.startswith(("http://", "https://")):
        return path
    return (f"{TMDB_IMAGE_BASE}/original"
            f"{path if path.startswith('/') else '/' + path}")


def is_oversized_image(dest: Path, kind: str, mode: str = "sized") -> bool:
    """本地图片是否超过该档位的展示尺寸阈值（original 模式恒 False）。"""
    if normalize_image_size_mode(mode) == "original":
        return False
    threshold = oversize_threshold(kind, mode)
    try:
        return dest.is_file() and dest.stat().st_size > threshold
    except OSError:
        return False


def image_cache_name(
    kind: str, tmdb_id: int | None, media_type: str = "",
    season_no: int | None = None, episode_no: int | None = None,
    fallback_key: str = "",
) -> str:
    """图片缓存文件名（稳定命名：同条目重复扫描命中同一文件）。"""
    if tmdb_id:
        base = f"tmdb-{media_type or 'item'}-{int(tmdb_id)}"
        if season_no is not None:
            base += f"-s{int(season_no):02d}"
        if episode_no is not None:
            base += f"e{int(episode_no):02d}"
    else:
        digest = hashlib.sha1(
            str(fallback_key or "").encode("utf-8")).hexdigest()[:12]
        base = f"item-{digest}"
    return f"{base}-{kind}.jpg"


async def _fetch_bytes(url: str, downloader: Any) -> bytes | None:
    if downloader is not None:
        result = downloader(url)
        if inspect.isawaitable(result):
            result = await result
        if isinstance(result, (bytes, bytearray)) and result:
            return bytes(result)
        return None
    try:
        from ..http_pool import get_shared_client

        client = get_shared_client("media-images", timeout=20.0)
        resp = await client.get(url)
        if resp.status_code == 200 and resp.content:
            return resp.content
    except Exception:
        logger.debug("图片下载失败：%s", url, exc_info=True)
    return None


WEBP_QUALITY = 80
_webp_supported_cache: bool | None = None


def webp_supported() -> bool:
    """Pillow 是否可用且支持 WebP 编码（结果缓存；无 Pillow 时 False）。"""
    global _webp_supported_cache
    if _webp_supported_cache is None:
        try:
            from PIL import features

            _webp_supported_cache = bool(features.check("webp"))
        except Exception:
            _webp_supported_cache = False
    return _webp_supported_cache


def to_webp_bytes(data: bytes, quality: int = WEBP_QUALITY) -> bytes | None:
    """把图片字节转 WebP（质量 80）；不支持/解码失败返回 None。

    透明图保留 alpha；其余转 RGB。转换在内存完成，不落盘。
    """
    if not data or not webp_supported():
        return None
    try:
        import io

        from PIL import Image

        with Image.open(io.BytesIO(data)) as img:
            if img.mode in ("RGBA", "LA") or (
                    img.mode == "P" and "transparency" in img.info):
                out_img = img.convert("RGBA")
            else:
                out_img = img.convert("RGB")
            buf = io.BytesIO()
            out_img.save(buf, format="WEBP", quality=int(quality),
                         method=4)
            return buf.getvalue() or None
    except Exception:
        logger.debug("WebP 转换失败", exc_info=True)
        return None


def _existing_image_dest(dest: Path, webp: bool) -> Path:
    """缓存命中判定：WebP 开启时优先 .webp，其次原后缀文件。"""
    if webp and dest.suffix.lower() != ".webp":
        webp_dest = dest.with_suffix(".webp")
        try:
            if webp_dest.is_file() and webp_dest.stat().st_size > 0:
                return webp_dest
        except OSError:
            pass
    return dest


async def download_image_result(
    tmdb_path: str, dest: Path, size: str = POSTER_SIZE,
    downloader: Callable[[str], Awaitable[bytes | None] | bytes | None] | None = None,
    kind: str | None = None, image_size_mode: str = "sized",
    replace_oversized: bool = False, webp: bool = False,
) -> dict[str, Any]:
    """下载图片到 dest 并返回结构化结果。

    status：``cached``（已有且不需替换）/ ``downloaded``（新下载）/
    ``replaced``（超尺寸存量已被展示尺寸覆盖）/ ``kept_oversized``
    （替换失败或新图不更小，保留旧图）/ ``failed``（无可用图片）。
    ``ok`` 表示 dest 最终有可用图片。sized/compact 模式下改写尺寸
    下载失败时回退原图 URL 一次；替换先下载成功才覆盖，失败不丢
    旧图。覆盖经 tmp+replace 落盘，mtime/size 变化使图片端点
    ETag 随之变化。

    ``webp=True`` 且 Pillow 支持 WebP 时：新下载字节转 WebP
    （质量 80），转后更小才以 .webp 落盘（结果 ``dest`` 为实际
    文件路径，调用方据此拼相对路径）；已有 .webp 缓存直接命中；
    已有 .jpg 缓存视为命中（存量转换走批量任务）。Pillow 无
    WebP 支持时静默降级为原格式。
    """
    mode = normalize_image_size_mode(image_size_mode)
    effective_kind = kind or _kind_for_size(size)
    use_webp = bool(webp) and webp_supported()
    existing = _existing_image_dest(dest, use_webp)
    old_size = 0
    try:
        if existing.is_file():
            old_size = int(existing.stat().st_size)
    except OSError:
        old_size = 0
    replacing = bool(
        old_size > 0 and replace_oversized
        and is_oversized_image(existing, effective_kind, mode))
    if old_size > 0 and not replacing:
        return {"ok": True, "status": "cached", "old_size": old_size,
                "new_size": old_size, "bytes_reclaimed": 0,
                "dest": str(existing), "converted_webp": False}
    primary = image_url(tmdb_path, size, kind=effective_kind, mode=mode)
    if not primary:
        return {"ok": old_size > 0,
                "status": "kept_oversized" if old_size > 0 else "failed",
                "old_size": old_size, "new_size": old_size,
                "bytes_reclaimed": 0, "dest": str(existing),
                "converted_webp": False}
    candidates = [primary]
    if mode in ("sized", "compact"):
        fallback = original_image_url(tmdb_path)
        if fallback and fallback != primary:
            candidates.append(fallback)
    data: bytes | None = None
    for url in candidates:
        data = await _fetch_bytes(url, downloader)
        if data:
            break
    if not data:
        return {"ok": old_size > 0,
                "status": "kept_oversized" if old_size > 0 else "failed",
                "old_size": old_size, "new_size": old_size,
                "bytes_reclaimed": 0, "dest": str(existing),
                "converted_webp": False}
    final_dest = dest
    converted = False
    if use_webp:
        webp_data = to_webp_bytes(data)
        if webp_data and len(webp_data) < len(data):
            data = webp_data
            final_dest = dest.with_suffix(".webp")
            converted = True
    if replacing and len(data) >= old_size:
        # 新图不比旧图小：保留旧图，避免无收益的覆盖与反复重下
        return {"ok": True, "status": "kept_oversized",
                "old_size": old_size, "new_size": old_size,
                "bytes_reclaimed": 0, "dest": str(existing),
                "converted_webp": False}
    try:
        final_dest.parent.mkdir(parents=True, exist_ok=True)
        tmp = final_dest.with_suffix(final_dest.suffix + ".tmp")
        tmp.write_bytes(data)
        tmp.replace(final_dest)
        if final_dest != existing and existing.is_file():
            # WebP 落盘后移除同名旧格式文件，避免双份占用
            try:
                existing.unlink()
            except OSError:
                pass
    except OSError:
        logger.debug("图片落盘失败：%s", final_dest, exc_info=True)
        return {"ok": old_size > 0,
                "status": "kept_oversized" if old_size > 0 else "failed",
                "old_size": old_size, "new_size": old_size,
                "bytes_reclaimed": 0, "dest": str(existing),
                "converted_webp": False}
    return {
        "ok": True,
        "status": "replaced" if replacing else "downloaded",
        "old_size": old_size,
        "new_size": len(data),
        "bytes_reclaimed": max(old_size - len(data), 0) if replacing else 0,
        "dest": str(final_dest),
        "converted_webp": converted,
    }




async def _fetch_cached_image(
    src: str, cache_kind: str, size_kind: str,
    meta: MediaMeta | None, images_dir: Path,
    downloader: Any = None, download: bool = True,
    season_no: int | None = None, episode_no: int | None = None,
    fallback_key: str = "", image_size_mode: str = "sized",
    replace_oversized: bool = False,
    stats: dict[str, int] | None = None, webp: bool = False,
) -> str:
    """单张 TMDB 图片下载/缓存命中，返回 media-images 相对路径。"""
    if not src:
        return ""
    name = image_cache_name(
        cache_kind, meta.tmdb_id if meta else None,
        meta.media_type if meta else "", season_no, episode_no,
        fallback_key)
    dest = images_dir / name
    existing = _existing_image_dest(dest, bool(webp))
    exists = existing.exists() and existing.stat().st_size > 0
    if exists and not (
            download and replace_oversized
            and is_oversized_image(existing, size_kind, image_size_mode)):
        return f"media-images/{existing.name}"
    if not download:
        return f"media-images/{existing.name}" if exists else ""
    result = await download_image_result(
        src, dest, size=image_size_for_kind(size_kind, mode=image_size_mode),
        downloader=downloader, kind=size_kind,
        image_size_mode=image_size_mode,
        replace_oversized=replace_oversized, webp=webp)
    if stats is not None:
        if result["status"] == "replaced":
            stats["images_replaced"] = int(
                stats.get("images_replaced", 0)) + 1
            stats["image_bytes_reclaimed"] = int(
                stats.get("image_bytes_reclaimed", 0)) + int(
                    result["bytes_reclaimed"])
        elif result["status"] == "kept_oversized":
            stats["images_replacement_failed"] = int(
                stats.get("images_replacement_failed", 0)) + 1
    await asyncio.sleep(0)
    return (f"media-images/{Path(str(result.get('dest') or name)).name}"
            if result["ok"] else "")


async def fetch_poster_backdrop(
    meta: MediaMeta | None, images_dir: Path,
    downloader: Any = None, download: bool = True,
    season_no: int | None = None, episode_no: int | None = None,
    poster_path: str = "", backdrop_path: str | None = None,
    fallback_key: str = "", poster_kind: str = "poster",
    image_size_mode: str = "sized", replace_oversized: bool = False,
    stats: dict[str, int] | None = None, webp: bool = False,
    want_poster: bool = True, want_backdrop: bool = True,
) -> tuple[str, str]:
    """下载海报/背景并返回 (poster_rel, backdrop_rel) 相对路径。

    相对路径形如 ``media-images/tmdb-movie-1-poster.jpg``；未下载或
    失败时对应项为空串。``download=False`` 时只返回已存在的缓存文件。
    ``poster_kind="still"`` 时海报位按单集剧照尺寸（w300）下载
    （缓存文件名仍为 poster 位，保持存量命名不变）。
    ``replace_oversized=True``（导入器重跑存量替换）时超尺寸缓存
    用展示尺寸重下覆盖；``stats`` 可选收集 images_replaced /
    images_replacement_failed / image_bytes_reclaimed 计数。
    ``want_poster/want_backdrop=False``（图像策略关/来源非 TMDB）
    时不下载也不返回缓存，对应项为空串。

    ``backdrop_path=None``（默认）用 meta 的背景图；显式传 ``""``
    表示跳过背景下载——季/集条目背景由端点回落父级剧背景，
    不再为每集重复下载一份剧级背景副本（曾产生约 9k 个
    无引用背景文件，图片治理轮次根因修复）。
    """
    poster_src = (poster_path or (meta.poster_path if meta else "")) \
        if want_poster else ""
    backdrop_src = ((meta.backdrop_path if meta else "")
                    if backdrop_path is None else backdrop_path) \
        if want_backdrop else ""
    common = dict(
        downloader=downloader, download=download, season_no=season_no,
        episode_no=episode_no, fallback_key=fallback_key,
        image_size_mode=image_size_mode,
        replace_oversized=replace_oversized, stats=stats, webp=webp)
    poster = await _fetch_cached_image(
        poster_src, "poster", poster_kind, meta, images_dir, **common)
    backdrop = await _fetch_cached_image(
        backdrop_src, "backdrop", "backdrop", meta, images_dir, **common)
    return poster, backdrop


async def fetch_logo_thumb(
    meta: MediaMeta | None, images_dir: Path,
    downloader: Any = None, download: bool = True,
    fallback_key: str = "", image_size_mode: str = "sized",
    webp: bool = False, want_logo: bool = True,
    want_thumb: bool = True,
) -> tuple[str, str]:
    """下载 TMDB logo/thumb 并返回 (logo_rel, thumb_rel)。

    来源为详情 append_to_response=images 解析出的
    meta.logo_path/thumb_path（高层假客户端可直接填这两个
    字段）；meta 无图或 want_*=False 时对应项为空串。
    logo 按 w300、thumb 按 w780（compact 档 w185/w342）。
    """
    common = dict(
        downloader=downloader, download=download,
        fallback_key=fallback_key, image_size_mode=image_size_mode,
        webp=webp)
    logo = await _fetch_cached_image(
        meta.logo_path if meta and want_logo else "",
        "logo", "logo", meta, images_dir, **common)
    thumb = await _fetch_cached_image(
        meta.thumb_path if meta and want_thumb else "",
        "thumb", "thumb", meta, images_dir, **common)
    return logo, thumb


async def fetch_person_poster(
    person: PersonMeta, images_dir: Path,
    downloader: Any = None, download: bool = True,
    image_size_mode: str = "sized", webp: bool = False,
) -> str:
    """下载人物头像（w185）并返回相对路径；无头像/失败返回空串。"""
    if not person.profile_path:
        return ""
    name = image_cache_name("poster", person.tmdb_id, "person")
    dest = images_dir / name
    existing = _existing_image_dest(dest, bool(webp))
    if existing.exists() and existing.stat().st_size > 0:
        return f"media-images/{existing.name}"
    if not download:
        return ""
    result = await download_image_result(
        person.profile_path, dest, size=PROFILE_SIZE,
        downloader=downloader, kind="profile",
        image_size_mode=image_size_mode, webp=webp)
    if not result["ok"]:
        return ""
    return f"media-images/{Path(str(result.get('dest') or name)).name}"


async def fetch_collection_images(
    collection: CollectionMeta, images_dir: Path,
    downloader: Any = None, download: bool = True,
    image_size_mode: str = "sized", webp: bool = False,
) -> tuple[str, str]:
    """下载合集海报/背景，返回相对路径（缓存名 tmdb-collection-*）。"""
    shim = MediaMeta(
        tmdb_id=collection.tmdb_id, media_type="collection",
        title=collection.name, poster_path=collection.poster_path,
        backdrop_path=collection.backdrop_path)
    return await fetch_poster_backdrop(
        shim, images_dir, downloader=downloader, download=download,
        image_size_mode=image_size_mode, webp=webp)


async def store_people(
    db: Any, item_id: int, people: list[PersonMeta],
    images_dir: Path, downloader: Any = None, download: bool = True,
    image_size_mode: str = "sized", webp: bool = False,
) -> int:
    """人物落库：upsert 人物（含头像下载）+ 替换条目链接，返回链接数。"""
    links: list[dict[str, Any]] = []
    for person in people or []:
        poster = await fetch_person_poster(
            person, images_dir, downloader=downloader, download=download,
            image_size_mode=image_size_mode, webp=webp)
        person_id = db.ms_upsert_person(
            person.tmdb_id, person.name, poster_path=poster)
        links.append({
            "person_id": person_id, "role": person.role,
            "kind": person.kind, "sort_order": person.order,
        })
        await asyncio.sleep(0)
    return db.ms_set_item_people(int(item_id), links)
