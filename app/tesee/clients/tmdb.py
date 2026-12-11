"""TMDB 客户端：搜索、详情（含剧集季/集数）、海报 URL。

设置键 ``tmdb_api_key``（加密存取）。支持 v3 api_key 查询参数与 v4
Bearer token（eyJ 开头自动识别）。缺 key 时抛 not_configured。
"""

from __future__ import annotations

import re
from typing import Any

import httpx

try:
    from ..errors import ClientError
except Exception:  # pragma: no cover
    try:
        from app.errors import ClientError  # type: ignore
    except Exception:

        class ClientError(Exception):  # type: ignore[no-redef]
            def __init__(self, message: str, kind: str = "unknown", retryable: bool | None = None,
                         status_code: int | None = None, provider_code: Any = None,
                         provider: str = "") -> None:
                self.kind = kind
                self.message = message or kind
                self.retryable = (kind in ("network", "throttle")) if retryable is None else bool(retryable)
                self.status_code = status_code
                self.provider_code = provider_code
                self.provider = provider
                super().__init__(self.message)


try:
    from .common import RateLimiter  # type: ignore
except Exception:  # pragma: no cover
    import asyncio
    import time

    class RateLimiter:  # type: ignore[no-redef]
        def __init__(self, min_interval: float = 3.0) -> None:
            self.min_interval = max(0.0, float(min_interval))
            self._last = 0.0
            self._lock: asyncio.Lock | None = None

        async def acquire(self) -> None:
            if self.min_interval <= 0:
                return
            if self._lock is None:
                self._lock = asyncio.Lock()
            async with self._lock:
                now = time.monotonic()
                wait = self._last + self.min_interval - now
                if wait > 0:
                    await asyncio.sleep(wait)
                self._last = time.monotonic()


PROVIDER = "tmdb"
BASE = "https://api.themoviedb.org/3"
IMAGE_BASE = "https://image.tmdb.org/t/p"


def _err(kind: str, message: str, **kw: Any) -> ClientError:
    return ClientError(message, kind=kind, provider=PROVIDER, **kw)


def _sget(settings: Any, key: str, default: str = "", secret: bool = False) -> str:
    if settings is None:
        return default
    if isinstance(settings, dict):
        val = settings.get(key, default)
        return default if val is None else str(val)
    fn = getattr(settings, "get_secret", None) if secret else getattr(settings, "get", None)
    if fn is None:
        fn = getattr(settings, "get", None)
    if fn is None:
        return default
    try:
        val = fn(key, default)
    except TypeError:
        val = fn(key)
    return default if val is None else str(val)


def _sget_float(settings: Any, key: str, default: float) -> float:
    raw = _sget(settings, key, "")
    try:
        return float(raw) if raw != "" else default
    except (TypeError, ValueError):
        return default


def _first(d: Any, *keys: str, default: Any = None) -> Any:
    if not isinstance(d, dict):
        return default
    for key in keys:
        if key in d and d[key] is not None:
            return d[key]
    return default


def _as_int(value: Any, default: int = 0) -> int:
    try:
        return int(float(value))
    except (TypeError, ValueError):
        return default


def _year_of(item: dict) -> str:
    date = str(_first(item, "release_date", "first_air_date", default="") or "")
    match = re.match(r"(\d{4})", date)
    return match.group(1) if match else ""


def _normalize_item(item: dict, media_type: str = "") -> dict:
    item_type = str(_first(item, "media_type", default=media_type) or media_type or "")
    title = str(_first(item, "title", "name", default="") or "")
    return {
        "tmdb_id": str(_first(item, "id", default="") or ""),
        "id": _as_int(item.get("id"), 0),
        "media_type": item_type,
        "title": title,
        "name": title,
        "original_title": str(_first(item, "original_title", "original_name", default="") or ""),
        "year": _year_of(item),
        "poster_path": str(item.get("poster_path") or ""),
        "backdrop_path": str(item.get("backdrop_path") or ""),
        "overview": str(item.get("overview") or ""),
        "popularity": item.get("popularity"),
        "vote_average": item.get("vote_average"),
        "release_date": str(_first(item, "release_date", "first_air_date", default="") or ""),
        "raw": item,
    }


class TMDBClient:
    """TMDB 客户端（异步）。

    响应缓存：search/details 结果按 (路径, 参数) 缓存
    ``tmdb_cache_ttl_sec`` 秒（默认 3600，0=关闭），上限 512 条
    FIFO 淘汰；命中不发请求、不占限速。订阅回填/发现页重复
    查询同一条目时直接命中。错误响应不缓存。
    """

    _CACHE_MAX = 512

    def __init__(self, settings: Any, client: httpx.AsyncClient | None = None,
                 transport: httpx.AsyncBaseTransport | None = None, timeout: float = 15.0) -> None:
        self.settings = settings
        self._own_client = client is None
        self.client = client or httpx.AsyncClient(timeout=httpx.Timeout(timeout), transport=transport,
                                                  follow_redirects=True, trust_env=False)
        self._limiter = RateLimiter(_sget_float(settings, "tmdb_min_interval_sec", 0.1))
        self._cache: dict[tuple, tuple[float, dict]] = {}
        self.cache_hits = 0
        self.cache_misses = 0

    def _cache_ttl(self) -> float:
        return max(0.0, _sget_float(self.settings, "tmdb_cache_ttl_sec", 3600.0))

    def _cache_get(self, key: tuple) -> dict | None:
        import copy
        import time

        ttl = self._cache_ttl()
        if ttl <= 0:
            return None
        hit = self._cache.get(key)
        if hit is None:
            self.cache_misses += 1
            return None
        ts, body = hit
        if time.monotonic() - ts > ttl:
            self._cache.pop(key, None)
            self.cache_misses += 1
            return None
        self.cache_hits += 1
        return copy.deepcopy(body)

    def _cache_put(self, key: tuple, body: dict) -> None:
        import copy
        import time

        if self._cache_ttl() <= 0:
            return
        if len(self._cache) >= self._CACHE_MAX:
            self._cache.pop(next(iter(self._cache)), None)
        self._cache[key] = (time.monotonic(), copy.deepcopy(body))

    async def aclose(self) -> None:
        if self._own_client:
            await self.client.aclose()

    async def __aenter__(self) -> "TMDBClient":
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    def _api_key(self) -> str:
        key = _sget(self.settings, "tmdb_api_key", "", secret=True).strip()
        if not key:
            raise _err("not_configured", "TMDB API Key 尚未配置")
        return key

    async def _request(self, path: str, params: dict | None = None) -> dict:
        key = self._api_key()
        cache_key = (path, tuple(sorted((params or {}).items())))
        cached = self._cache_get(cache_key)
        if cached is not None:
            return cached
        await self._limiter.acquire()
        final_params = dict(params or {})
        headers = {"Accept": "application/json"}
        if key.startswith("eyJ") and key.count(".") >= 2:
            headers["Authorization"] = f"Bearer {key}"
        else:
            final_params["api_key"] = key
        try:
            response = await self.client.get(f"{BASE}{path}", params=final_params, headers=headers)
        except httpx.TimeoutException:
            raise _err("network", "TMDB 请求超时")
        except httpx.HTTPError:
            raise _err("network", "TMDB 网络请求失败")
        if response.status_code == 401:
            raise _err("auth", "TMDB API Key 无效", status_code=401)
        if response.status_code == 429:
            raise _err("throttle", "TMDB 请求过于频繁（429）", status_code=429)
        if response.status_code == 404:
            raise _err("invalid", "TMDB 未找到该条目", status_code=404)
        if response.status_code >= 500:
            raise _err("network", f"TMDB 服务异常（HTTP {response.status_code}）",
                       status_code=response.status_code)
        try:
            body = response.json()
        except ValueError:
            raise _err("invalid", "TMDB 返回了非 JSON 响应", status_code=response.status_code)
        if response.status_code >= 400:
            message = str(_first(body, "status_message", "message", default="") or "")
            raise _err("invalid", f"TMDB 接口错误：{message or response.status_code}",
                       status_code=response.status_code)
        out = body if isinstance(body, dict) else {"data": body}
        self._cache_put(cache_key, out)
        return out

    async def search(self, query: str, media_type: str = "") -> list[dict]:
        """搜索影视：media_type 为 tv/movie 走对应端点，否则 multi（过滤 person）。"""
        query = str(query or "").strip()
        if not query:
            return []
        mt = str(media_type or "").lower()
        if mt in ("tv", "movie"):
            path = f"/search/{mt}"
        else:
            path = "/search/multi"
            mt = ""
        body = await self._request(path, {"query": query, "language": "zh-CN", "page": 1,
                                          "include_adult": "false"})
        results = body.get("results") if isinstance(body.get("results"), list) else []
        out: list[dict] = []
        for item in results:
            if not isinstance(item, dict):
                continue
            item_type = str(item.get("media_type") or mt or "")
            if item_type == "person":
                continue
            out.append(_normalize_item(item, item_type))
        return out

    async def details(self, tmdb_id: Any, media_type: str) -> dict:
        """条目详情；tv 含 number_of_episodes 与 seasons[]（每季 episode_count）。"""
        mt = str(media_type or "").lower()
        if mt not in ("tv", "movie"):
            raise _err("invalid", "TMDB media_type 必须是 tv 或 movie")
        item_id = str(tmdb_id or "").strip()
        if not item_id:
            raise _err("invalid", "TMDB id 为空")
        body = await self._request(f"/{mt}/{item_id}", {"language": "zh-CN"})
        out = _normalize_item(body, mt)
        out["genres"] = [g.get("name") for g in body.get("genres") or [] if isinstance(g, dict)]
        out["status"] = str(body.get("status") or "")
        if mt == "tv":
            seasons: list[dict] = []
            for season in body.get("seasons") or []:
                if not isinstance(season, dict):
                    continue
                seasons.append({
                    "season_number": _as_int(season.get("season_number"), 0),
                    "episode_count": _as_int(season.get("episode_count"), 0),
                    "name": str(season.get("name") or ""),
                    "air_date": str(season.get("air_date") or ""),
                    "poster_path": str(season.get("poster_path") or ""),
                    "id": _as_int(season.get("id"), 0),
                })
            out["seasons"] = seasons
            out["number_of_seasons"] = _as_int(body.get("number_of_seasons"), len(seasons))
            out["number_of_episodes"] = _as_int(
                body.get("number_of_episodes"),
                sum(s["episode_count"] for s in seasons))
            out["episode_run_time"] = body.get("episode_run_time") or []
        else:
            out["runtime"] = _as_int(body.get("runtime"), 0)
            out["seasons"] = []
            out["number_of_seasons"] = 0
            out["number_of_episodes"] = 0
        return out

    def poster_url(self, path: str | None, size: str = "w342") -> str:
        """海报完整 URL；path 为空返回空串，已是完整 URL 时原样返回。"""
        text = str(path or "").strip()
        if not text:
            return ""
        if text.startswith(("http://", "https://")):
            return text
        if not text.startswith("/"):
            text = f"/{text}"
        return f"{IMAGE_BASE}/{size}{text}"


