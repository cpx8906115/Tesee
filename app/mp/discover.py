"""榜单发现：TMDB 多榜单 + 豆瓣热门/最新/高分，标注在库/已订阅，一键建订阅。

TMDB 复用现有设置 ``tmdb_api_key``；豆瓣走公开 JSON 接口
（movie.douban.com/j/search_subjects），单榜失败时该榜降级隐藏/保留旧数据。
豆瓣条目无 tmdb_id，一键订阅时先按标题在 TMDB 搜索解析，解析不到则
按标题建订阅（订阅引擎本身支持无 tmdb_id 的标题订阅）。
"""

from __future__ import annotations

import asyncio
import logging
import re
from dataclasses import dataclass, field
from datetime import datetime, timedelta, timezone
from typing import Any
from zoneinfo import ZoneInfo

import httpx

from ..http_pool import get_shared_client
from . import models
from .common import poster_url, sget_bool, sget_secret
from .subs_service import subscribed_tmdb_keys

logger = logging.getLogger("mymedia.mp.discover")

DISCOVER_CACHE_TTL_SEC = 10 * 60
DISCOVER_ERROR_RETRY_SEC = 60
DISCOVER_REQUEST_TIMEOUT_SEC = 8.0
DISCOVER_TOTAL_TIMEOUT_SEC = 25.0
DISCOVER_ENRICH_TIMEOUT_SEC = 3.0
# A2 错峰：检查间隔 10 分钟 -> 60 秒（每轮仅 17 行缓存视图查询），
# 配合每榜到期偏移（见 discover_board_offset_sec）与只刷到期榜，
# 17 榜不再同刻齐发外部请求/写库，与 warm 快照 60 秒节流重存
# 也不再固定同相位（检查周期与快照周期错开见 main 侧相位偏移）。
DISCOVER_REFRESH_CHECK_SEC = 60
#: 每榜到期偏移上限（秒）：expires = fetched + TTL + [0, 上限] 内
#: 确定性偏移，榜单刷新摊到 5 分钟窗口；数据最大年龄约 15 分钟。
DISCOVER_BOARD_OFFSET_MAX_SEC = 300
TMDB_BOARD_PAGES = 3
DOUBAN_PAGE_LIMIT = 50
DOUBAN_PAGE_STARTS = (0, 50)

TMDB_MOVIE_BOARDS = (
    "trending_day", "trending_week", "popular",
    "now_playing", "upcoming", "top_rated",
)
TMDB_TV_BOARDS = (
    "trending_day", "trending_week", "popular", "on_the_air", "top_rated",
)
DOUBAN_BOARDS = ("hot", "new", "top")
DOUBAN_TAGS = {"hot": "热门", "new": "最新", "top": "豆瓣高分"}
# BOARDS 保留为 TMDB 全榜并集（旧引用兼容）；按来源/类型取榜用 boards_for。
BOARDS = (
    "trending_day", "trending_week", "popular",
    "now_playing", "upcoming", "on_the_air", "top_rated",
)
BOARD_LABELS = {
    "trending_day": "今日热门",
    "trending_week": "本周热门",
    "popular": "热门推荐",
    "now_playing": "正在上映",
    "upcoming": "即将上映",
    "on_the_air": "正在播出",
    "top_rated": "高分榜",
    "hot": "豆瓣热门",
    "new": "豆瓣最新",
    "top": "豆瓣高分",
}


def boards_for(source: str, media_type: str) -> tuple[str, ...]:
    """某来源+类型下的榜单键列表（豆瓣三 tag，TMDB 按类型区分）。"""
    if source == "douban":
        return DOUBAN_BOARDS
    return TMDB_TV_BOARDS if media_type == "tv" else TMDB_MOVIE_BOARDS
TMDB_BASE = "https://api.themoviedb.org/3"
DOUBAN_URL = "https://movie.douban.com/j/search_subjects"
DOUBAN_HEADERS = {
    "User-Agent": (
        "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) "
        "AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.0 Mobile/15E148 Safari/604.1"
    ),
    "Referer": "https://movie.douban.com/",
}


class DiscoverError(Exception):
    """榜单拉取失败（消息不含凭据）。"""


@dataclass
class DiscoverItem:
    source: str  # tmdb / douban
    media_type: str  # movie / tv
    title: str
    tmdb_id: str = ""
    douban_id: str = ""
    year: str = ""
    poster_path: str = ""
    poster_url: str = ""
    vote_average: float | None = None
    overview: str = ""
    in_library: bool = False
    subscribed: bool = False
    sub_id: int | None = None
    raw: dict = field(default_factory=dict, repr=False)

    @property
    def poster_srcset(self) -> str:
        path = str(self.poster_path or "")
        if path.startswith("/"):
            return (
                f"https://image.tmdb.org/t/p/w342{path} 342w, "
                f"https://image.tmdb.org/t/p/w500{path} 500w"
            )
        return ""

    @property
    def overview_display(self) -> str:
        text = str(self.overview or "").strip()
        return "" if text.startswith(("http://", "https://")) else text

    @property
    def vote_display(self) -> str:
        """评分展示文案：0、缺失或非法值统一显示「暂无评分」。"""
        try:
            vote = float(self.vote_average) if self.vote_average not in (None, "") else 0.0
        except (TypeError, ValueError):
            vote = 0.0
        return f"{vote:.1f}" if vote > 0 else "暂无评分"

    def to_dict(self) -> dict:
        return {
            "source": self.source,
            "media_type": self.media_type,
            "media_label": "剧集" if self.media_type == "tv" else "电影",
            "title": self.title,
            "tmdb_id": self.tmdb_id,
            "douban_id": self.douban_id,
            "year": self.year,
            "poster_path": self.poster_path,
            "poster_url": self.poster_url,
            "poster_srcset": self.poster_srcset,
            "vote_average": self.vote_average,
            "vote_display": self.vote_display,
            "has_rating": self.vote_display != "暂无评分",
            "overview": self.overview,
            "overview_display": self.overview_display,
            "in_library": self.in_library,
            "subscribed": self.subscribed,
            "sub_id": self.sub_id,
        }


def _year_of(value: Any) -> str:
    match = re.match(r"(\d{4})", str(value or ""))
    return match.group(1) if match else ""


def parse_tmdb_results(payload: dict, media_type: str) -> list[DiscoverItem]:
    """解析 TMDB 榜单/搜索响应为 DiscoverItem 列表（纯函数）。"""
    items: list[DiscoverItem] = []
    for raw in (payload or {}).get("results") or []:
        if not isinstance(raw, dict):
            continue
        title = str(raw.get("title") or raw.get("name") or "").strip()
        tmdb_id = str(raw.get("id") or "")
        if not title or not tmdb_id:
            continue
        poster = str(raw.get("poster_path") or "")
        vote = raw.get("vote_average")
        items.append(
            DiscoverItem(
                source="tmdb",
                media_type=media_type,
                title=title,
                tmdb_id=tmdb_id,
                year=_year_of(raw.get("release_date") or raw.get("first_air_date")),
                poster_path=poster,
                poster_url=poster_url(poster),
                vote_average=float(vote) if vote not in (None, "") else None,
                overview=str(raw.get("overview") or "")[:300],
                raw=raw,
            )
        )
    return items


def parse_douban_subjects(payload: dict, media_type: str) -> list[DiscoverItem]:
    """解析豆瓣 search_subjects 响应（纯函数）。"""
    items: list[DiscoverItem] = []
    for raw in (payload or {}).get("subjects") or []:
        if not isinstance(raw, dict):
            continue
        title = str(raw.get("title") or "").strip()
        if not title:
            continue
        rate = raw.get("rate")
        cover = str(raw.get("cover") or "")
        items.append(
            DiscoverItem(
                source="douban",
                media_type=media_type,
                title=title,
                douban_id=str(raw.get("id") or ""),
                poster_path=cover,
                poster_url=cover,
                vote_average=float(rate) if rate not in (None, "") else None,
                overview=str(raw.get("url") or ""),
                raw=raw,
            )
        )
    return items


class TMDBDiscoverClient:
    """TMDB 榜单客户端（trending / top_rated / search / details）。"""

    def __init__(
        self,
        api_key: str,
        client: httpx.AsyncClient | None = None,
        base_url: str = TMDB_BASE,
    ) -> None:
        self.api_key = (api_key or "").strip()
        self._client = client
        self.base_url = (base_url or TMDB_BASE).rstrip("/")

    @classmethod
    def from_settings(cls, settings: Any, client: httpx.AsyncClient | None = None) -> "TMDBDiscoverClient":
        return cls(sget_secret(settings, "tmdb_api_key"), client=client)

    def _headers(self) -> dict[str, str]:
        headers = {"Accept": "application/json"}
        if self.api_key.startswith("eyJ") or self.api_key.count(".") >= 2:
            headers["Authorization"] = f"Bearer {self.api_key}"
        return headers

    def _params(self, extra: dict | None = None) -> dict:
        params: dict[str, Any] = {"language": "zh-CN"}
        if self.api_key and not (self.api_key.startswith("eyJ") or self.api_key.count(".") >= 2):
            params["api_key"] = self.api_key
        if extra:
            params.update(extra)
        return params

    async def _get(self, path: str, params: dict | None = None) -> dict:
        if not self.api_key:
            raise DiscoverError("TMDB API Key 尚未配置")
        url = f"{self.base_url}{path}"
        try:
            client = self._client or get_shared_client(
                "tmdb-discover", timeout=DISCOVER_REQUEST_TIMEOUT_SEC
            )
            resp = await client.get(url, params=self._params(params), headers=self._headers())
        except httpx.HTTPError:
            raise DiscoverError("TMDB 网络请求失败") from None
        if resp.status_code == 401:
            raise DiscoverError("TMDB API Key 无效")
        if resp.status_code >= 400:
            raise DiscoverError(f"TMDB 接口错误（HTTP {resp.status_code}）")
        try:
            data = resp.json()
        except ValueError:
            raise DiscoverError("TMDB 返回了非 JSON 响应") from None
        return data if isinstance(data, dict) else {}

    def _board_path(self, media_type: str, board: str) -> str:
        if board == "trending_day":
            return f"/trending/{media_type}/day"
        if board == "trending_week":
            return f"/trending/{media_type}/week"
        if board == "popular":
            return f"/{media_type}/popular"
        if board == "now_playing" and media_type == "movie":
            return "/movie/now_playing"
        if board == "upcoming" and media_type == "movie":
            return "/movie/upcoming"
        if board == "on_the_air" and media_type == "tv":
            return "/tv/on_the_air"
        if board == "top_rated":
            return f"/{media_type}/top_rated"
        raise DiscoverError(f"未知榜单 {board}")

    async def board(self, media_type: str, board: str) -> list[DiscoverItem]:
        media_type = media_type if media_type in ("movie", "tv") else "movie"
        path = self._board_path(media_type, board)
        first = await self._get(path, {"page": 1})
        items = parse_tmdb_results(first, media_type)
        try:
            total_pages = int(first.get("total_pages") or 1)
        except (TypeError, ValueError):
            total_pages = 1
        extra_pages = [
            page for page in range(2, TMDB_BOARD_PAGES + 1) if page <= total_pages
        ]
        if extra_pages:
            payloads = await asyncio.gather(
                *(self._get(path, {"page": page}) for page in extra_pages),
                return_exceptions=True,
            )
            for payload in payloads:
                if isinstance(payload, dict):
                    items.extend(parse_tmdb_results(payload, media_type))
        seen: set[str] = set()
        deduped: list[DiscoverItem] = []
        for item in items:
            if item.tmdb_id in seen:
                continue
            seen.add(item.tmdb_id)
            deduped.append(item)
        return deduped

    async def search(self, title: str, media_type: str) -> list[DiscoverItem]:
        media_type = media_type if media_type in ("movie", "tv") else "movie"
        data = await self._get(
            f"/search/{media_type}",
            {"query": title, "page": 1, "include_adult": "false"},
        )
        return parse_tmdb_results(data, media_type)

    async def season_episode_counts(self, tmdb_id: str, media_type: str = "tv") -> dict[int, int]:
        """剧集每季集数（缺集扫描的预期集数）；失败返回 {}。"""
        if media_type != "tv" or not str(tmdb_id or "").strip():
            return {}
        try:
            data = await self._get(f"/tv/{tmdb_id}")
        except DiscoverError:
            return {}
        counts: dict[int, int] = {}
        for season in data.get("seasons") or []:
            if not isinstance(season, dict):
                continue
            number = int(season.get("season_number") or 0)
            count = int(season.get("episode_count") or 0)
            if number > 0 and count > 0:
                counts[number] = count
        return counts


class DoubanClient:
    """豆瓣热门（公开 JSON 接口）。失败抛 DiscoverError，由调用方降级。"""

    def __init__(self, client: httpx.AsyncClient | None = None, url: str = DOUBAN_URL) -> None:
        self._client = client
        self.url = url

    async def _fetch_page(
        self, media_type: str, tag: str, page_start: int, sort: str = "recommend"
    ) -> list[DiscoverItem]:
        params = {
            "type": media_type,
            "tag": tag,
            "sort": sort,
            "page_limit": DOUBAN_PAGE_LIMIT,
            "page_start": int(page_start),
        }
        try:
            client = self._client or get_shared_client(
                "douban-discover",
                timeout=DISCOVER_REQUEST_TIMEOUT_SEC,
                follow_redirects=True,
            )
            resp = await client.get(self.url, params=params, headers=DOUBAN_HEADERS)
        except httpx.HTTPError:
            raise DiscoverError("豆瓣接口网络请求失败") from None
        if resp.status_code >= 400:
            raise DiscoverError(f"豆瓣接口错误（HTTP {resp.status_code}）")
        try:
            data = resp.json()
        except ValueError:
            raise DiscoverError("豆瓣接口返回了非 JSON 响应") from None
        return parse_douban_subjects(data if isinstance(data, dict) else {}, media_type)

    async def board(self, media_type: str, board: str) -> list[DiscoverItem]:
        media_type = media_type if media_type in ("movie", "tv") else "movie"
        tag = DOUBAN_TAGS.get(board)
        if tag is None:
            raise DiscoverError(f"未知榜单 {board}")
        sort = "recommend"
        if media_type == "tv" and board in ("new", "top"):
            # 豆瓣电视剧没有「最新/豆瓣高分」标签（实测返回空），
            # 改用热门标签 + sort=time（最新）/rank（高分）实现同等榜单。
            tag = "热门"
            sort = "time" if board == "new" else "rank"
        items = await self._fetch_page(media_type, tag, DOUBAN_PAGE_STARTS[0], sort)
        if not items:
            raise DiscoverError("豆瓣榜单为空")
        for page_start in DOUBAN_PAGE_STARTS[1:]:
            try:
                items.extend(
                    await self._fetch_page(media_type, tag, page_start, sort)
                )
            except DiscoverError:
                break
        seen: set[str] = set()
        deduped: list[DiscoverItem] = []
        for item in items:
            key = item.douban_id or item.title
            if key in seen:
                continue
            seen.add(key)
            deduped.append(item)
        return deduped

    async def hot(self, media_type: str, limit: int = 20) -> list[DiscoverItem]:
        return await self.board(media_type, "hot")


def _chunks(values: list, size: int = 500) -> list[list]:
    return [values[i:i + size] for i in range(0, len(values), size)]


async def enrich_items(
    db: Any,
    items: list[DiscoverItem],
    emby: Any | None = None,
) -> list[DiscoverItem]:
    """标注是否已在库（本地媒体库按 tmdb_id 匹配）与是否已订阅（tesee_subs）。

    A2 优化：只查本页条目——ms_items 按本页 tmdb_id 走
    idx_ms_items_tmdb 索引 IN 查询（旧实现全量拉 14522 行
    movie/series 再逐行建 dict + 归一化标题表，NAS 热 309-703ms）。
    豆瓣条目无 tmdb_id：已在库按本页标题精确名 IN 查询后归一化
    比对（标点/空格变体不再命中，豆瓣标题与库内名通常一致）；
    已订阅标题表只在有无 tmdb_id 条目时才建（订阅表本身很小）。
    Emby 全库索引仅作本地库为空/不可用时的兜底（旧语义）。
    """
    from .common import normalize_title

    tmdb_ids: list[int] = []
    for item in items:
        try:
            value = int(str(item.tmdb_id).strip())
        except (TypeError, ValueError):
            continue
        if value > 0 and value not in tmdb_ids:
            tmdb_ids.append(value)
    title_items = [item for item in items if not item.tmdb_id]

    library: dict[tuple[str, str], dict] = {}
    library_by_title: dict[str, dict] = {}
    local_failed = False
    try:
        for chunk in _chunks(tmdb_ids):
            marks = ", ".join("?" for _ in chunk)
            rows = db.query_all(
                "SELECT type, tmdb_id, name FROM ms_items "
                f"WHERE tmdb_id IN ({marks}) "
                "AND type IN ('movie', 'series')", tuple(chunk))
            for row in rows:
                media_type = "movie" if row["type"] == "movie" else "tv"
                library.setdefault(
                    (media_type, str(row["tmdb_id"])),
                    {"Name": row.get("name") or ""})
    except Exception:
        library = {}
        local_failed = True

    emby_library: dict[tuple[str, str], dict] | None = None
    if emby is not None and (local_failed or not library):
        # 本页零命中不等于本地库为空：先廉价探活，本地有数据就
        # 信本地（与旧语义一致），为空/查询失败才走 Emby 全库索引。
        local_has_rows = False
        if not local_failed:
            try:
                local_has_rows = db.query_one(
                    "SELECT 1 AS x FROM ms_items "
                    "WHERE type IN ('movie', 'series') AND tmdb_id > 0 "
                    "LIMIT 1") is not None
            except Exception:
                local_has_rows = False
        if not local_has_rows:
            try:
                emby_library = await emby.tmdb_index()
            except Exception:
                emby_library = None
    if emby_library:
        library = emby_library
        if title_items:
            for entry in library.values():
                library_by_title.setdefault(
                    normalize_title(str(entry.get("Name") or "")), entry)
    elif title_items and not local_failed:
        titles = sorted({item.title for item in title_items if item.title})
        try:
            for chunk in _chunks(titles):
                marks = ", ".join("?" for _ in chunk)
                rows = db.query_all(
                    "SELECT name FROM ms_items "
                    f"WHERE name IN ({marks}) "
                    "AND type IN ('movie', 'series')", tuple(chunk))
                for row in rows:
                    name = str(row.get("name") or "")
                    library_by_title.setdefault(
                        normalize_title(name), {"Name": name})
        except Exception:
            library_by_title = {}

    # 已订阅：本页 tmdb_id 走 idx_tesee_subs_tmdb；标题兜底仅
    # 无 tmdb_id 条目时扫订阅表（小表）。同键多订阅口径与旧版
    # 一致：tmdb 键后写覆盖、标题键先到先得（均按 id 序）。
    subs: dict[tuple[str, str], int] = {}
    subs_by_title: dict[str, int] = {}
    try:
        for chunk in _chunks([str(v) for v in tmdb_ids]):
            marks = ", ".join("?" for _ in chunk)
            rows = db.query_all(
                "SELECT id, media_type, tmdb_id FROM tesee_subs "
                f"WHERE tmdb_id IN ({marks}) ORDER BY id", tuple(chunk))
            for row in rows:
                subs[(str(row.get("media_type") or ""),
                      str(row.get("tmdb_id") or ""))] = int(row["id"])
        if title_items:
            for row in db.query_all(
                    "SELECT id, title FROM tesee_subs ORDER BY id"):
                subs_by_title.setdefault(
                    normalize_title(row.get("title")), int(row["id"]))
    except Exception:
        from ..tesee import models as tesee_models

        subs = subscribed_tmdb_keys(db)
        if title_items:
            for sub in tesee_models.list_subs(db):
                subs_by_title.setdefault(normalize_title(sub.title), sub.id)

    for item in items:
        if item.tmdb_id:
            key = (item.media_type, str(item.tmdb_id))
            item.in_library = key in library
            item.sub_id = subs.get(key)
            item.subscribed = item.sub_id is not None
        else:
            norm = normalize_title(item.title)
            item.in_library = norm in library_by_title
            item.sub_id = subs_by_title.get(norm)
            item.subscribed = item.sub_id is not None
    return items


async def resolve_douban_item(
    tmdb: Any | None, title: str, media_type: str
) -> DiscoverItem | None:
    """豆瓣条目按标题在 TMDB 解析出 tmdb_id（取首个结果）；失败返回 None。"""
    if tmdb is None or not str(title or "").strip():
        return None
    try:
        results = await tmdb.search(str(title).strip(), media_type)
    except Exception:
        return None
    return results[0] if results else None


# ---------------------------------------------------------------------------
# 缓存与后台刷新
# ---------------------------------------------------------------------------

def _utc_now() -> datetime:
    return datetime.now(timezone.utc)


def _iso(dt: datetime) -> str:
    return dt.astimezone(timezone.utc).isoformat(timespec="seconds")


def _parse_time(value: Any) -> datetime | None:
    text = str(value or "").strip()
    if not text:
        return None
    try:
        parsed = datetime.fromisoformat(text.replace("Z", "+00:00"))
    except ValueError:
        return None
    if parsed.tzinfo is None:
        parsed = parsed.replace(tzinfo=timezone.utc)
    return parsed


DISCOVER_DISPLAY_TZ = ZoneInfo("Asia/Shanghai")


def format_discover_cache_time(
    value: Any, *, now: datetime | None = None
) -> str:
    """把缓存 UTC 时间格式化为 Asia/Shanghai 本地友好文案。"""
    parsed = _parse_time(value)
    if parsed is None:
        return ""
    local = parsed.astimezone(DISCOVER_DISPLAY_TZ)
    current = (now or _utc_now()).astimezone(DISCOVER_DISPLAY_TZ)
    clock = local.strftime("%H:%M")
    if local.date() == current.date():
        return f"更新于 {clock}"
    if local.year == current.year:
        return f"更新于 {local.month}月{local.day}日 {clock}"
    return f"更新于 {local.year}年{local.month}月{local.day}日 {clock}"


def normalize_discover_params(
    media_type: Any = "movie", board: Any = "trending_week", source: Any = "tmdb"
) -> tuple[str, str, str]:
    media = str(media_type or "movie").lower()
    if media not in ("movie", "tv"):
        media = "movie"
    source_name = str(source or "tmdb").lower()
    if source_name not in ("tmdb", "douban"):
        source_name = "tmdb"
    board_name = str(board or "").lower()
    if board_name not in boards_for(source_name, media):
        board_name = "hot" if source_name == "douban" else "trending_week"
    return media, board_name, source_name


def cache_board_for(source: str, board: str) -> str:
    """缓存键：豆瓣旧键 hot 继续有效，新 tag 用各自键；TMDB 用榜单键。"""
    if source == "douban":
        return board if board in DOUBAN_BOARDS else "hot"
    return board


def discover_cache_view(
    db: Any,
    source: str,
    media_type: str,
    board: str,
    *,
    now: datetime | None = None,
) -> dict[str, Any]:
    """读取缓存并计算新鲜度；无缓存时返回 empty 视图。"""
    media_type, board, source = normalize_discover_params(media_type, board, source)
    cache_board = cache_board_for(source, board)
    row = models.get_discover_cache(db, source, media_type, cache_board)
    current = now or _utc_now()
    if not row:
        return {
            "source": source,
            "media_type": media_type,
            "board": board,
            "cache_board": cache_board,
            "items": [],
            "status": "empty",
            "error": "",
            "fetched_at": "",
            "fetched_at_display": "",
            "attempted_at": "",
            "expires_at": "",
            "fresh": False,
            "stale": False,
            "retry_due": True,
            "age_sec": None,
        }
    fetched = _parse_time(row.get("fetched_at"))
    expires = _parse_time(row.get("expires_at"))
    age = (current - fetched).total_seconds() if fetched else None
    fresh = bool(
        row.get("status") == "ok"
        and fetched
        and age is not None
        and age < DISCOVER_CACHE_TTL_SEC
    )
    retry_due = True
    if expires:
        retry_due = current >= expires
    elif fresh:
        retry_due = False
    return {
        "source": source,
        "media_type": media_type,
        "board": board,
        "cache_board": cache_board,
        "items": list(row.get("items") or []),
        "status": str(row.get("status") or "empty"),
        "error": str(row.get("error") or ""),
        "fetched_at": str(row.get("fetched_at") or ""),
        "fetched_at_display": format_discover_cache_time(
            row.get("fetched_at"), now=current
        ),
        "attempted_at": str(row.get("attempted_at") or ""),
        "expires_at": str(row.get("expires_at") or ""),
        "fresh": fresh,
        "stale": bool(row.get("items") and not fresh),
        "retry_due": retry_due,
        "age_sec": age,
    }


def _item_from_dict(raw: dict[str, Any]) -> DiscoverItem:
    return DiscoverItem(
        source=str(raw.get("source") or "tmdb"),
        media_type=str(raw.get("media_type") or "movie"),
        title=str(raw.get("title") or ""),
        tmdb_id=str(raw.get("tmdb_id") or ""),
        douban_id=str(raw.get("douban_id") or ""),
        year=str(raw.get("year") or ""),
        poster_path=str(raw.get("poster_path") or ""),
        poster_url=str(raw.get("poster_url") or ""),
        vote_average=raw.get("vote_average"),
        overview=str(raw.get("overview") or ""),
        in_library=bool(raw.get("in_library")),
        subscribed=bool(raw.get("subscribed")),
        sub_id=raw.get("sub_id"),
    )


_enrich_cache: dict[tuple, tuple[float, list[dict[str, Any]]]] = {}
_enrich_locks: dict[tuple, Any] = {}
ENRICH_CACHE_TTL_SEC = 300.0


def _enrich_cache_key(db: Any, cached_items: list[dict[str, Any]]) -> tuple:
    """标注缓存键：条目指纹 + 结构代际 + 订阅表指纹（增删即失效）。"""
    import hashlib
    import json as _json

    fingerprint = hashlib.sha256(_json.dumps(
        [[i.get("tmdb_id"), i.get("title"), i.get("media_type")]
         for i in cached_items if isinstance(i, dict)],
        ensure_ascii=False).encode()).hexdigest()
    gen_fn = getattr(db, "ms_structure_generation", None)
    generation = int(gen_fn()) if callable(gen_fn) else 0
    subs_fp: Any = None
    try:
        row = db.query_one(
            "SELECT COUNT(*) AS c, COALESCE(MAX(id),0) AS mx "
            "FROM tesee_subs")
        subs_fp = (int(row["c"]), int(row["mx"])) if row else None
    except Exception:
        subs_fp = None
    return (id(db), fingerprint, generation, subs_fp)


async def enrich_cached_items(
    db: Any,
    cached_items: list[dict[str, Any]],
    emby: Any | None = None,
    *,
    timeout: float = DISCOVER_ENRICH_TIMEOUT_SEC,
) -> list[dict[str, Any]]:
    """对缓存条目做本地标注；Emby 慢时超时回落未标注数据。"""
    items = [_item_from_dict(item) for item in cached_items if isinstance(item, dict)]
    if not items:
        return []
    import copy as _copy
    import time as _time

    key = _enrich_cache_key(db, cached_items)
    hit = _enrich_cache.get(key)
    if hit is not None and _time.monotonic() - hit[0] < ENRICH_CACHE_TTL_SEC:
        return _copy.deepcopy(hit[1])
    lock = _enrich_locks.get(key)
    if lock is None:
        lock = asyncio.Lock()
        _enrich_locks[key] = lock
    async with lock:
        hit = _enrich_cache.get(key)
        if hit is not None and \
                _time.monotonic() - hit[0] < ENRICH_CACHE_TTL_SEC:
            return _copy.deepcopy(hit[1])
        try:
            enriched = await asyncio.wait_for(
                enrich_items(db, items, emby=emby), timeout=timeout)
        except Exception:
            enriched = items
        result = [item.to_dict() for item in enriched]
        if len(_enrich_cache) > 64:
            _enrich_cache.clear()
        _enrich_cache[key] = (_time.monotonic(), _copy.deepcopy(result))
        return result


def discover_refresh_targets(settings: Any) -> list[tuple[str, str, str]]:
    targets: list[tuple[str, str, str]] = []
    for media_type in ("movie", "tv"):
        for board in boards_for("tmdb", media_type):
            targets.append(("tmdb", media_type, board))
    if sget_bool(settings, "mp_discover_douban_enabled", True):
        for media_type in ("movie", "tv"):
            for board in DOUBAN_BOARDS:
                targets.append(("douban", media_type, board))
    return targets


def discover_board_offset_sec(source: str, media_type: str,
                              board: str) -> int:
    """每榜确定性到期偏移 [0, DISCOVER_BOARD_OFFSET_MAX_SEC] 秒。

    同榜恒定（crc32 键哈希，不用进程随机 hash）：各榜 expires
    摊开、相位跨重启保持，刷新不再 17 榜同刻齐发。
    """
    import zlib

    key = f"{source}|{media_type}|{board}".encode("utf-8")
    return zlib.crc32(key) % (DISCOVER_BOARD_OFFSET_MAX_SEC + 1)


def discover_due_targets(
    db: Any, settings: Any, *, now: datetime | None = None
) -> list[tuple[str, str, str]]:
    """已过期且到重试时间的榜单（错峰后通常只是子集）。"""
    due: list[tuple[str, str, str]] = []
    for source, media_type, board in discover_refresh_targets(settings):
        view = discover_cache_view(db, source, media_type, board, now=now)
        if not view["fresh"] and view["retry_due"]:
            due.append((source, media_type, board))
    return due


async def refresh_discover_if_due(
    db: Any,
    settings: Any,
    *,
    tmdb: Any,
    douban: Any,
    now: datetime | None = None,
) -> bool:
    """只刷到期榜单（A2 错峰：旧实现一榜到期连带全 17 榜）；
    无到期返回 False 不发请求。"""
    due = discover_due_targets(db, settings, now=now)
    if not due:
        return False
    await refresh_discover_cache(
        db, settings, tmdb=tmdb, douban=douban, targets=due)
    return True


async def _fetch_one(
    source: str,
    media_type: str,
    board: str,
    *,
    tmdb: Any,
    douban: Any,
) -> list[DiscoverItem]:
    if source == "douban":
        board_fn = getattr(douban, "board", None)
        if callable(board_fn):
            return await board_fn(media_type, board)
        return await douban.hot(media_type)
    return await tmdb.board(media_type, board)


async def refresh_discover_cache(
    db: Any,
    settings: Any,
    *,
    tmdb: Any,
    douban: Any,
    targets: list[tuple[str, str, str]] | None = None,
    total_timeout: float = DISCOVER_TOTAL_TIMEOUT_SEC,
) -> dict[str, Any]:
    """并发刷新榜单缓存；单请求超时由客户端控制、整榜有总预算，失败保留旧数据。"""
    selected = targets or discover_refresh_targets(settings)
    tmdb_configured = bool(sget_secret(settings, "tmdb_api_key")) or bool(
        getattr(tmdb, "api_key", "")
    ) or not isinstance(tmdb, TMDBDiscoverClient)
    tasks: dict[asyncio.Task, tuple[str, str, str]] = {}
    results: dict[str, dict[str, Any]] = {}

    semaphore = asyncio.Semaphore(3)

    async def run_one(source: str, media_type: str, board: str) -> list[DiscoverItem]:
        # 单 HTTP 请求超时由客户端控制（8s）；整榜多页合并用总预算。
        # 并发上限 3：避免 17 个榜同刻齐发外部请求。
        async with semaphore:
            return await asyncio.wait_for(
                _fetch_one(source, media_type, board, tmdb=tmdb, douban=douban),
                timeout=total_timeout,
            )

    for source, media_type, board in selected:
        key = models.discover_cache_key(source, media_type, board)
        if source == "tmdb" and not tmdb_configured:
            now = _utc_now()
            models.save_discover_cache(
                db,
                source=source,
                media_type=media_type,
                board=board,
                status="error",
                error="TMDB API Key 尚未配置",
                attempted_at=_iso(now),
                expires_at=_iso(now + timedelta(seconds=DISCOVER_ERROR_RETRY_SEC)),
            )
            results[key] = {"status": "error", "error": "TMDB API Key 尚未配置", "count": 0}
            continue
        task = asyncio.create_task(run_one(source, media_type, board))
        tasks[task] = (source, media_type, board)

    def _save_error(source: str, media_type: str, board: str,
                    error: str) -> None:
        now = _utc_now()
        models.save_discover_cache(
            db,
            source=source,
            media_type=media_type,
            board=board,
            status="error",
            error=error,
            attempted_at=_iso(now),
            expires_at=_iso(now + timedelta(seconds=DISCOVER_ERROR_RETRY_SEC)),
        )
        results[models.discover_cache_key(source, media_type, board)] = {
            "status": "error", "error": error, "count": 0}

    def _save_ok(source: str, media_type: str, board: str,
                 found: list[DiscoverItem]) -> None:
        now = _utc_now()
        payload = [item.to_dict() for item in found]
        models.save_discover_cache(
            db,
            source=source,
            media_type=media_type,
            board=board,
            items=payload,
            status="ok",
            error="",
            fetched_at=_iso(now),
            attempted_at=_iso(now),
            # 每榜到期偏移错峰（见 discover_board_offset_sec）
            expires_at=_iso(now + timedelta(
                seconds=DISCOVER_CACHE_TTL_SEC
                + discover_board_offset_sec(source, media_type, board))),
        )
        results[models.discover_cache_key(source, media_type, board)] = {
            "status": "ok", "error": "", "count": len(payload)}

    if tasks:
        # 完成即保存：先完成的榜先落库，status 轮询更早 ready，
        # 不再等全部榜完成（或整轮超时）才保存。
        pending = set(tasks.keys())
        loop = asyncio.get_event_loop()
        deadline = loop.time() + total_timeout + 5
        while pending:
            remaining = deadline - loop.time()
            if remaining <= 0:
                break
            done, pending = await asyncio.wait(
                pending, timeout=remaining,
                return_when=asyncio.FIRST_COMPLETED)
            if not done:
                break
            for task in done:
                source, media_type, board = tasks[task]
                try:
                    found = task.result()
                except asyncio.TimeoutError:
                    _save_error(source, media_type, board,
                                "榜单请求超时，暂时不可用")
                except Exception as exc:
                    _save_error(source, media_type, board,
                                str(exc)[:300] or "榜单暂时不可用")
                else:
                    _save_ok(source, media_type, board, found)
        for task in pending:
            task.cancel()
        if pending:
            await asyncio.gather(*pending, return_exceptions=True)
            for task in pending:
                source, media_type, board = tasks[task]
                _save_error(source, media_type, board,
                            "榜单请求超时，暂时不可用")
    ok_count = sum(1 for item in results.values() if item.get("status") == "ok")
    return {
        "ok": ok_count > 0,
        "refreshed": ok_count,
        "failed": len(results) - ok_count,
        "results": results,
        "finished_at": _iso(_utc_now()),
    }


def schedule_discover_refresh(
    request: Any, *, force: bool = False,
    targets: list[tuple[str, str, str]] | None = None,
) -> bool:
    """把刷新放入后台任务；按榜单键去重（页面只刷当前榜，
    不再看一个榜刷全部 17 个榜）。targets=None 时刷全部到期榜。"""
    state = request.app.state
    if getattr(state, "discover_loop_refreshing", False):
        return False
    tasks_map: dict[str, asyncio.Task] = getattr(
        state, "discover_refresh_tasks", None) or {}
    state.discover_refresh_tasks = tasks_map
    if targets:
        keys = [models.discover_cache_key(*t) for t in targets]
        todo = [t for t, k in zip(targets, keys)
                if not (tasks_map.get(k) is not None
                        and not tasks_map[k].done())]
        if not todo:
            return False
    else:
        if any(t is not None and not t.done() for t in tasks_map.values()):
            return False
        todo = None
        keys = ["__all__"]

    async def runner() -> None:
        try:
            from .web import _douban, _settings, _tmdb

            await refresh_discover_cache(
                state.db,
                _settings(request),
                tmdb=_tmdb(request),
                douban=_douban(request),
                targets=todo,
            )
        except asyncio.CancelledError:
            raise
        except Exception:
            logger.exception("发现榜单后台刷新失败")

    task = asyncio.create_task(runner())
    for key in keys:
        tasks_map[key] = task
    state.discover_refresh_task = task
    return True


def discover_refreshing(request: Any) -> bool:
    if getattr(request.app.state, "discover_loop_refreshing", False):
        return True
    tasks_map = getattr(request.app.state, "discover_refresh_tasks", None) or {}
    if any(t is not None and not t.done() for t in tasks_map.values()):
        return True
    task = getattr(request.app.state, "discover_refresh_task", None)
    return bool(task is not None and not task.done())
