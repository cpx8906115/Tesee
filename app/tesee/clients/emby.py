"""Emby 客户端（只读）：列剧集、查已入库集数，供订阅一键建与集数跟踪。

设置键 ``emby_url`` / ``emby_api_key``（与主应用归档刷新共用一份，
API Key 经加密设置读取，永不进日志/页面）。未配置 Key 时
``configured()`` 为假，引擎回落到转存记录推算已入库集数。

解析函数（parse_series_items / parse_episode_items）为纯函数，
测试用 mock 响应直接验证，不联网。
"""

from __future__ import annotations

from typing import Any

import httpx

try:
    from ..errors import ClientError
except Exception:  # pragma: no cover
    class ClientError(Exception):  # type: ignore[no-redef]
        def __init__(self, message: str, kind: str = "unknown", **_kw: Any) -> None:
            self.kind = kind
            self.message = message or kind
            super().__init__(self.message)


PROVIDER = "emby"


def _err(kind: str, message: str, **kw: Any) -> ClientError:
    try:
        return ClientError(message, kind=kind, provider=PROVIDER, **kw)
    except TypeError:
        err = ClientError(message, kind=kind)
        return err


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


def _as_int(value: Any, default: int = 0) -> int:
    try:
        return int(float(value))
    except (TypeError, ValueError):
        return default


# ----------------------------------------------------------------------
# 纯解析函数
# ----------------------------------------------------------------------
def parse_series_items(payload: Any, media_type: str = "tv") -> list[dict[str, Any]]:
    """Emby /Items 响应 → [{emby_id,title,year,tmdb_id,poster_tag}]。"""
    items = payload.get("Items") if isinstance(payload, dict) else payload
    out: list[dict[str, Any]] = []
    for item in items or []:
        if not isinstance(item, dict):
            continue
        emby_id = str(item.get("Id") or "")
        title = str(item.get("Name") or "")
        if not emby_id or not title:
            continue
        providers = item.get("ProviderIds") or {}
        tmdb_id = ""
        if isinstance(providers, dict):
            tmdb_id = str(providers.get("Tmdb") or providers.get("TMDB") or "")
        year = _as_int(item.get("ProductionYear"), 0)
        if not year:
            premiere = str(item.get("PremiereDate") or "")
            year = _as_int(premiere[:4], 0)
        tags = item.get("ImageTags") or {}
        out.append({
            "emby_id": emby_id,
            "title": title,
            "year": str(year) if year else "",
            "tmdb_id": tmdb_id,
            "media_type": media_type,
            "poster_tag": str(tags.get("Primary") or "") if isinstance(tags, dict) else "",
            "overview": str(item.get("Overview") or "")[:300],
        })
    return out


def parse_episode_items(payload: Any) -> set[tuple[int, int]]:
    """Emby Episodes 响应 → {(季, 集)} 集合（ParentIndexNumber/IndexNumber）。"""
    items = payload.get("Items") if isinstance(payload, dict) else payload
    out: set[tuple[int, int]] = set()
    for item in items or []:
        if not isinstance(item, dict):
            continue
        season = _as_int(item.get("ParentIndexNumber"), 0)
        episode = _as_int(item.get("IndexNumber"), 0)
        if episode > 0:
            out.add((season if season > 0 else 1, episode))
    return out


def find_series_by_tmdb(series: list[dict[str, Any]], tmdb_id: Any) -> dict[str, Any] | None:
    wanted = str(tmdb_id or "").strip()
    if not wanted:
        return None
    for item in series or []:
        if str(item.get("tmdb_id") or "") == wanted:
            return item
    return None


# ----------------------------------------------------------------------
# 客户端
# ----------------------------------------------------------------------
class EmbyClient:
    """Emby 只读客户端（异步，httpx；transport 可注入以便 mock）。"""

    def __init__(
        self,
        settings: Any,
        client: httpx.AsyncClient | None = None,
        transport: httpx.AsyncBaseTransport | None = None,
        timeout: float = 15.0,
    ) -> None:
        self.settings = settings
        self._own_client = client is None
        self.client = client or httpx.AsyncClient(
            timeout=httpx.Timeout(timeout), transport=transport,
            follow_redirects=True, trust_env=False,
        )

    async def aclose(self) -> None:
        if self._own_client:
            await self.client.aclose()

    def _base(self) -> str:
        return _sget(self.settings, "emby_url", "").strip().rstrip("/")

    def _api_key(self) -> str:
        return _sget(self.settings, "emby_api_key", "", secret=True).strip()

    def configured(self) -> bool:
        """有 Emby 配置（地址 + API Key 均非空）才走 Emby 已入库查询。"""
        return bool(self._base() and self._api_key())

    async def _get(self, path: str, params: dict[str, Any] | None = None) -> dict:
        if not self.configured():
            raise _err("not_configured", "Emby 未配置（emby_url/emby_api_key）")
        headers = {"X-Emby-Token": self._api_key(), "Accept": "application/json"}
        try:
            response = await self.client.get(
                f"{self._base()}{path}", params=params or {}, headers=headers
            )
        except httpx.TimeoutException:
            raise _err("network", "Emby 请求超时")
        except httpx.HTTPError:
            raise _err("network", "Emby 网络请求失败")
        if response.status_code in (401, 403):
            raise _err("auth", "Emby API Key 无效", status_code=response.status_code)
        if response.status_code == 404:
            raise _err("invalid", "Emby 未找到该条目", status_code=404)
        if response.status_code >= 400:
            raise _err("network", f"Emby 服务异常（HTTP {response.status_code}）",
                       status_code=response.status_code)
        try:
            body = response.json()
        except ValueError:
            raise _err("invalid", "Emby 返回了非 JSON 响应")
        return body if isinstance(body, dict) else {"Items": body}

    async def list_series(self, limit: int = 200) -> list[dict[str, Any]]:
        """列媒体库剧集（带 TMDB ProviderId 与年份）。"""
        body = await self._get("/emby/Items", {
            "IncludeItemTypes": "Series",
            "Recursive": "true",
            "Fields": "ProviderIds,ProductionYear,Overview",
            "SortBy": "SortName",
            "Limit": int(limit),
        })
        return parse_series_items(body)

    async def series_episodes(self, emby_id: str) -> set[tuple[int, int]]:
        """查某剧集已入库的 (季, 集) 集合。"""
        series_id = str(emby_id or "").strip()
        if not series_id:
            raise _err("invalid", "Emby 剧集 ID 为空")
        body = await self._get(f"/emby/Shows/{series_id}/Episodes", {
            "Fields": "ParentIndexNumber,IndexNumber",
        })
        return parse_episode_items(body)

    async def find_series(self, tmdb_id: Any = "", title: str = "") -> dict[str, Any] | None:
        """按 TMDB id（优先）或标题在媒体库中定位剧集。"""
        series = await self.list_series()
        found = find_series_by_tmdb(series, tmdb_id)
        if found:
            return found
        wanted = str(title or "").strip()
        if wanted:
            for item in series:
                if str(item.get("title") or "") == wanted:
                    return item
        return None

    async def list_movies(self, limit: int = 500) -> list[dict[str, Any]]:
        """列媒体库电影（带 TMDB ProviderId 与年份），供电影订阅入库判定。"""
        body = await self._get("/emby/Items", {
            "IncludeItemTypes": "Movie",
            "Recursive": "true",
            "Fields": "ProviderIds,ProductionYear,Overview",
            "SortBy": "SortName",
            "Limit": int(limit),
        })
        return parse_series_items(body, media_type="movie")

    async def find_movie(self, tmdb_id: Any = "", title: str = "") -> dict[str, Any] | None:
        """按 TMDB id（优先）或标题在媒体库中定位电影。"""
        movies = await self.list_movies()
        found = find_series_by_tmdb(movies, tmdb_id)
        if found:
            return found
        wanted = str(title or "").strip()
        if wanted:
            for item in movies:
                if str(item.get("title") or "") == wanted:
                    return item
        return None

    def poster_url(self, emby_id: str, poster_tag: str = "") -> str:
        """Emby 海报 URL（不含 API Key；无 tag 时返回空串）。"""
        if not emby_id or not poster_tag or not self._base():
            return ""
        return f"{self._base()}/emby/Items/{emby_id}/Images/Primary?tag={poster_tag}"
