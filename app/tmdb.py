"""TMDB 搜索客户端（httpx）+ 匹配打分。

鉴权：api_key 形似 v4 Read Access Token（JWT，``eyJ`` 开头或含两个 ``.``）
时用 ``Authorization: Bearer`` 头；否则用 ``api_key`` 查询参数。
语言固定 ``zh-CN``。网络/HTTP 错误一律返回空列表 / None，不抛异常，
保证 watcher 主流程不被外部服务打断（识别层会记 unmatched）。

搜索结果缓存（归档识别链路）：按 ``媒体类型|规范化标题|年份`` 落库
SQLite（``tmdb_search_cache`` 表，建表幂等），命中跳过网络请求。
- 有结果：TTL 7 天（TMDB 条目元数据变化慢）。
- 成功但无结果：负缓存 TTL 1 小时——新剧可能刚被 TMDB 收录，
  长负缓存会拖慢识别；1 小时足以吸收同批文件的重复搜索。
- 网络/HTTP 失败：不缓存，下次重试，避免把故障固化成「无匹配」。
规范化：小写、去空格与标点、只留字母数字与 CJK（与打分归一化同口径），
故「沧 元 图！」与「沧元图」共享同一缓存键。

缓存后端经 ``set_default_tmdb_cache`` 注册（Database 文件库构造时自动
注册），故 ``TMDBClient(api_key)`` 的既有调用方无需改签名即获缓存；
注入了自定义 httpx client（测试 MockTransport）时不自动用默认缓存，
保证测试隔离，显式传 ``cache=`` 则始终生效，``cache=False`` 强制关闭。
未注入 client 时经 http_pool 共享连接池复用连接（keep-alive）。
"""

from __future__ import annotations

import difflib
import json
import re
import time
from dataclasses import dataclass, field
from typing import Any, Callable

import httpx

from .parser import ParsedMedia

TMDB_CACHE_TTL_SEC = 7 * 24 * 3600.0
TMDB_NEGATIVE_CACHE_TTL_SEC = 3600.0
TMDB_REQUEST_TIMEOUT_SEC = 15.0


@dataclass
class TMDBMatch:
    id: int
    title: str
    original_title: str = ""
    year: int | None = None
    media_type: str = "tv"  # "tv" / "movie"
    genre_ids: list[int] = field(default_factory=list)
    origin_country: list[str] = field(default_factory=list)
    popularity: float = 0.0
    rating: float | None = None
    overview: str = ""
    poster_path: str = ""


def _year_from_date(value: str | None) -> int | None:
    if not value:
        return None
    m = re.match(r"(\d{4})", str(value))
    return int(m.group(1)) if m else None


def _match_from_search(item: dict, media_type: str) -> TMDBMatch:
    if media_type == "tv":
        title = item.get("name") or item.get("title") or ""
        original = item.get("original_name") or item.get("original_title") or ""
        year = _year_from_date(item.get("first_air_date"))
    else:
        title = item.get("title") or item.get("name") or ""
        original = item.get("original_title") or item.get("original_name") or ""
        year = _year_from_date(item.get("release_date"))
    return TMDBMatch(
        id=int(item.get("id") or 0),
        title=str(title),
        original_title=str(original),
        year=year,
        media_type=media_type,
        genre_ids=[int(g) for g in (item.get("genre_ids") or [])],
        origin_country=[str(c) for c in (item.get("origin_country") or [])],
        popularity=float(item.get("popularity") or 0.0),
        rating=(float(item["vote_average"])
                if item.get("vote_average") not in (None, "") else None),
        overview=str(item.get("overview") or ""),
        poster_path=str(item.get("poster_path") or ""),
    )


def _match_from_detail(item: dict, media_type: str) -> TMDBMatch:
    match = _match_from_search(item, media_type)
    genres = item.get("genres") or []
    if genres:
        match.genre_ids = [
            int(g["id"]) for g in genres if isinstance(g, dict) and g.get("id") is not None
        ]
    if media_type == "movie" and not match.origin_country:
        countries = item.get("production_countries") or []
        match.origin_country = [
            str(c["iso_3166_1"])
            for c in countries
            if isinstance(c, dict) and c.get("iso_3166_1")
        ]
    return match


# ---------------------------------------------------------------------------
# 搜索结果缓存
# ---------------------------------------------------------------------------

def normalize_cache_title(text: str) -> str:
    """缓存键标题规范化：小写、去空格与标点，只留字母数字与 CJK。"""
    lowered = (text or "").lower()
    return re.sub(r"[^0-9a-z\u4e00-\u9fff]+", "", lowered)


def tmdb_cache_key(media_type: str, title: str, year: int | None) -> str:
    return f"{media_type}|{normalize_cache_title(title)}|{int(year) if year else ''}"


def _match_to_dict(match: TMDBMatch) -> dict:
    return {
        "id": match.id,
        "title": match.title,
        "original_title": match.original_title,
        "year": match.year,
        "media_type": match.media_type,
        "genre_ids": list(match.genre_ids),
        "origin_country": list(match.origin_country),
        "popularity": match.popularity,
        "rating": match.rating,
        "overview": match.overview,
        "poster_path": match.poster_path,
    }


def _match_from_dict(data: dict) -> TMDBMatch:
    return TMDBMatch(
        id=int(data.get("id") or 0),
        title=str(data.get("title") or ""),
        original_title=str(data.get("original_title") or ""),
        year=int(data["year"]) if data.get("year") is not None else None,
        media_type=str(data.get("media_type") or "tv"),
        genre_ids=[int(g) for g in (data.get("genre_ids") or [])],
        origin_country=[str(c) for c in (data.get("origin_country") or [])],
        popularity=float(data.get("popularity") or 0.0),
        rating=(float(data["rating"])
                if data.get("rating") not in (None, "") else None),
        overview=str(data.get("overview") or ""),
        poster_path=str(data.get("poster_path") or ""),
    )


class TMDBSearchCache:
    """SQLite 落库的 TMDB 搜索缓存（后端为 Database 鸭子类型）。

    时钟可注入（测试用）。后端任何异常都降级为未命中/不写入，
    绝不让缓存故障打断识别主流程。
    """

    def __init__(self, db: Any, clock: Callable[[], float] = time.time) -> None:
        self.db = db
        self._clock = clock

    def get(self, media_type: str, title: str,
            year: int | None) -> list[TMDBMatch] | None:
        """命中返回结果列表（负缓存返回 []）；未命中/过期返回 None。"""
        key = tmdb_cache_key(media_type, title, year)
        if not normalize_cache_title(title):
            return None
        try:
            row = self.db.tmdb_cache_get(key)
        except Exception:
            return None
        if not row:
            return None
        if float(row.get("expires_at") or 0) <= self._clock():
            try:
                self.db.tmdb_cache_delete(key)
            except Exception:
                pass
            return None
        try:
            payload = json.loads(str(row.get("payload_json") or "[]"))
        except (TypeError, ValueError):
            return None
        if not isinstance(payload, list):
            return None
        return [_match_from_dict(item) for item in payload if isinstance(item, dict)]

    def put(self, media_type: str, title: str, year: int | None,
            matches: list[TMDBMatch]) -> None:
        if not normalize_cache_title(title):
            return
        now = self._clock()
        negative = not matches
        ttl = TMDB_NEGATIVE_CACHE_TTL_SEC if negative else TMDB_CACHE_TTL_SEC
        try:
            self.db.tmdb_cache_set(
                tmdb_cache_key(media_type, title, year),
                media_type,
                normalize_cache_title(title),
                int(year) if year else None,
                json.dumps([_match_to_dict(m) for m in matches], ensure_ascii=False),
                negative,
                now + ttl,
                now,
            )
            self.db.tmdb_cache_prune_expired(now)
        except Exception:
            pass


_default_cache: TMDBSearchCache | None = None


def set_default_tmdb_cache(db_or_cache: Any) -> None:
    """注册默认缓存后端（Database 或 TMDBSearchCache；None 清除）。"""
    global _default_cache
    if db_or_cache is None:
        _default_cache = None
    elif isinstance(db_or_cache, TMDBSearchCache):
        _default_cache = db_or_cache
    else:
        _default_cache = TMDBSearchCache(db_or_cache)


def clear_default_tmdb_cache() -> None:
    set_default_tmdb_cache(None)


def get_default_tmdb_cache() -> TMDBSearchCache | None:
    return _default_cache


_CACHE_UNSET = object()


class TMDBClient:
    """TMDB API 客户端。可注入 httpx.AsyncClient（测试用 MockTransport）。

    ``cache``：TMDBSearchCache / Database 显式启用；``False`` 关闭；
    缺省时仅在未注入 client（生产路径）且已注册默认缓存时启用。
    """

    def __init__(
        self,
        api_key: str,
        client: httpx.AsyncClient | None = None,
        base_url: str = "https://api.themoviedb.org/3",
        cache: Any = _CACHE_UNSET,
    ) -> None:
        self.api_key = (api_key or "").strip()
        self._client = client
        self.base_url = (base_url or "https://api.themoviedb.org/3").rstrip("/")
        if cache is _CACHE_UNSET:
            self._cache = _default_cache if client is None else None
        elif cache is False or cache is None:
            self._cache = None
        elif isinstance(cache, TMDBSearchCache):
            self._cache = cache
        else:
            self._cache = TMDBSearchCache(cache)

    # -- 内部 ----------------------------------------------------------
    def _is_bearer_token(self) -> bool:
        key = self.api_key
        return key.startswith("eyJ") or key.count(".") >= 2

    def _headers(self) -> dict[str, str]:
        headers = {"Accept": "application/json"}
        if self.api_key and self._is_bearer_token():
            headers["Authorization"] = f"Bearer {self.api_key}"
        return headers

    def _params(self, extra: dict | None = None) -> dict:
        params: dict = {"language": "zh-CN"}
        if self.api_key and not self._is_bearer_token():
            params["api_key"] = self.api_key
        if extra:
            params.update(extra)
        return params

    async def _get_json_status(self, path: str, params: dict) -> tuple[dict | None, bool]:
        """返回 (data, ok)：ok=False 表示网络/HTTP 失败（区别于成功空结果）。"""
        url = f"{self.base_url}{path}"
        try:
            if self._client is not None:
                resp = await self._client.get(url, params=params, headers=self._headers())
            else:
                from .http_pool import get_shared_client

                client = get_shared_client(
                    "tmdb", timeout=TMDB_REQUEST_TIMEOUT_SEC)
                resp = await client.get(url, params=params, headers=self._headers())
            if resp.status_code != 200:
                return None, False
            data = resp.json()
            return (data if isinstance(data, dict) else None), isinstance(data, dict)
        except Exception:
            return None, False

    async def _get_json(self, path: str, params: dict) -> dict | None:
        data, _ok = await self._get_json_status(path, params)
        return data

    async def detail_http_status(self, media_type: str, tmdb_id: int) -> int:
        """详情接口 HTTP 状态码（网络异常返回 0）：区分 404 终局与瞬时失败。"""
        url = f"{self.base_url}/{media_type}/{int(tmdb_id)}"
        try:
            if self._client is not None:
                resp = await self._client.get(
                    url, params=self._params(), headers=self._headers())
            else:
                from .http_pool import get_shared_client

                client = get_shared_client(
                    "tmdb", timeout=TMDB_REQUEST_TIMEOUT_SEC)
                resp = await client.get(
                    url, params=self._params(), headers=self._headers())
            return int(resp.status_code)
        except Exception:
            return 0

    # -- 搜索 ------------------------------------------------------------
    async def _search(self, media_type: str, title: str,
                      year: int | None = None) -> list[TMDBMatch]:
        cache = self._cache
        if cache is not None:
            cached = cache.get(media_type, title, year)
            if cached is not None:
                return cached
        params = self._params({"query": title, "include_adult": "false"})
        if year:
            year_param = "first_air_date_year" if media_type == "tv" else "primary_release_year"
            params[year_param] = int(year)
        data, ok = await self._get_json_status(f"/search/{media_type}", params)
        if not ok or data is None:
            return []  # 失败不缓存，下次重试
        matches = [
            _match_from_search(item, media_type)
            for item in (data.get("results") or [])
        ]
        if cache is not None:
            cache.put(media_type, title, year, matches)
        return matches

    async def search_tv(self, title: str, year: int | None = None) -> list[TMDBMatch]:
        return await self._search("tv", title, year)

    async def search_movie(self, title: str, year: int | None = None) -> list[TMDBMatch]:
        return await self._search("movie", title, year)

    # -- 详情 ------------------------------------------------------------
    async def get_tv(self, id: int) -> TMDBMatch | None:  # noqa: A002 - 契约参数名
        data = await self._get_json(f"/tv/{int(id)}", self._params())
        if not data or not data.get("id"):
            return None
        return _match_from_detail(data, "tv")

    async def get_movie(self, id: int) -> TMDBMatch | None:  # noqa: A002 - 契约参数名
        data = await self._get_json(f"/movie/{int(id)}", self._params())
        if not data or not data.get("id"):
            return None
        return _match_from_detail(data, "movie")


# ---------------------------------------------------------------------------
# 打分
# ---------------------------------------------------------------------------
def _normalize_title(text: str) -> str:
    """归一化标题：小写、去空格与标点，只留字母数字与 CJK（与缓存键同口径）。"""
    return normalize_cache_title(text)


def _title_similarity(parsed_title: str, match: TMDBMatch) -> float:
    target = _normalize_title(parsed_title)
    if not target:
        return 0.0
    best = 0.0
    for candidate in (match.title, match.original_title):
        cand = _normalize_title(candidate)
        if not cand:
            continue
        if cand == target:
            return 1.0
        ratio = difflib.SequenceMatcher(None, target, cand).ratio()
        # 包含关系（标题带副标题/季名时常见）给保底分
        if (target in cand or cand in target) and min(len(target), len(cand)) >= 2:
            ratio = max(ratio, 0.85)
        best = max(best, ratio)
    return best


def _score(match: TMDBMatch, parsed: ParsedMedia) -> float:
    title_sim = _title_similarity(parsed.title, match)

    if parsed.year is not None and match.year is not None:
        diff = abs(parsed.year - match.year)
        year_score = 1.0 if diff == 0 else (0.5 if diff == 1 else 0.0)
    else:
        year_score = 0.5  # 任一方缺年份：中性

    hint = parsed.media_type_hint
    if hint is None and parsed.episode is not None:
        hint = "tv"
    if hint is not None:
        type_score = 1.0 if match.media_type == hint else 0.0
    else:
        type_score = 0.5

    score = 0.65 * title_sim + 0.20 * year_score + 0.15 * type_score
    return max(0.0, min(1.0, score))


def pick_best(
    matches: list[TMDBMatch], parsed: ParsedMedia
) -> tuple[TMDBMatch | None, float]:
    """从候选中挑最佳匹配，返回 (match, 0..1 置信度)；无候选返回 (None, 0.0)。

    打分 = 0.65×标题相似度（中文名与 original_title 均比）+ 0.20×年份吻合
    + 0.15×类型吻合；同分时以 popularity 作决胜。是否采用由调用方按阈值判定。
    """
    if not matches:
        return None, 0.0
    scored = [(_score(m, parsed), m.popularity, m) for m in matches]
    scored.sort(key=lambda item: (item[0], item[1]), reverse=True)
    best_score, _, best = scored[0]
    return best, best_score
