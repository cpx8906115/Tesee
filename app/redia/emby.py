"""Emby API 客户端：查条目信息与播放源、解析请求用户。

- 条目：``GET {backend}/emby/Items/{id}?api_key=...&Fields=Path,MediaSources``
  返回 BaseItemDto（含 ``Path`` 与 ``MediaSources[].Path``）。
- 用户：客户端流请求携带的 ``api_key`` 多为用户访问令牌，
  ``GET /emby/Users/Me?api_key=<token>`` 可解析用户名（结果缓存 10 分钟）。

``transport`` 供测试注入 mock；失败抛 :class:`EmbyError`，不含凭据文本。

缓存：条目查询走与 mp 标注共用的 60 秒条目缓存
（app.emby_item_cache，键含 item_id+fields，并发同键只发一请求）；
60 秒内条目 Path 若被替换可能读到旧路径，播放失败时代理回退兜底。
未注入 transport 时经 http_pool 共享连接池复用连接；注入 transport
（测试）时保持逐次新建客户端，避免 mock 跨用例串扰。
"""

from __future__ import annotations

import time
from typing import Any

import httpx

from ..emby_item_cache import item_cache_key, shared_item_cache

GET_ITEM_FIELDS = (
    "Path,MediaSources,SeriesId,SeasonId,SeriesName,ParentIndexNumber,IndexNumber,Type"
)


class EmbyError(Exception):
    def __init__(self, message: str = "", status: int | None = None) -> None:
        self.status = status
        super().__init__(message or "Emby 请求失败")


class EmbyClient:
    def __init__(self, backend_url: str, api_key: str,
                 transport: httpx.AsyncBaseTransport | None = None,
                 timeout: float = 15.0) -> None:
        self.base = (backend_url or "").strip().rstrip("/")
        self.api_key = (api_key or "").strip()
        self._transport = transport
        self._timeout = timeout
        self._user_cache: dict[str, tuple[float, str]] = {}

    async def _get_json(self, path: str, params: dict | None = None) -> Any:
        if not self.base:
            raise EmbyError("Emby 后端地址未配置")
        url = f"{self.base}{path}"
        headers = {}
        if self.api_key:
            headers["X-Emby-Token"] = self.api_key
        try:
            if self._transport is not None:
                async with httpx.AsyncClient(
                        timeout=self._timeout, transport=self._transport,
                        follow_redirects=True, trust_env=False) as client:
                    resp = await client.get(url, headers=headers, params=params)
            else:
                from ..http_pool import get_shared_client

                client = get_shared_client(
                    "redia-emby", timeout=self._timeout,
                    follow_redirects=True, trust_env=False)
                resp = await client.get(url, headers=headers, params=params,
                                        timeout=self._timeout)
        except httpx.HTTPError as exc:
            raise EmbyError("Emby 后端不可达") from exc
        if resp.status_code != 200:
            raise EmbyError(f"Emby 返回 HTTP {resp.status_code}", status=resp.status_code)
        try:
            return resp.json()
        except ValueError as exc:
            raise EmbyError("Emby 响应非 JSON") from exc

    async def get_item(self, item_id: str) -> dict:
        async def _fetch() -> dict:
            # Emby 4.8 无 /Items/{id} 单查端点（返回 404），用列表端点按 Ids 查
            data = await self._get_json(
                "/emby/Items",
                params={"Ids": item_id, "Fields": GET_ITEM_FIELDS,
                        "api_key": self.api_key},
            )
            if not isinstance(data, dict):
                raise EmbyError("Emby 条目响应格式异常")
            items = data.get("Items")
            if not isinstance(items, list) or not items or not isinstance(items[0], dict):
                raise EmbyError("Emby 条目不存在", status=404)
            return items[0]

        key = item_cache_key(self.base, str(item_id), GET_ITEM_FIELDS)
        return await shared_item_cache.get_or_fetch(key, _fetch)

    async def get_next_episode(self, item: dict) -> dict | None:
        """同剧下一集条目（跨季按 (季, 集) 排序取后继）；无下一集返回 None。

        供播放预热使用：一次 Shows/Episodes 查询拉全剧集列表（字段
        含 Path/MediaSources），本地排序定位下一集。
        """
        series_id = str(item.get("SeriesId") or "")
        if not series_id:
            return None
        try:
            cur_season = int(item.get("ParentIndexNumber") or 0)
            cur_episode = int(item.get("IndexNumber") or 0)
        except (TypeError, ValueError):
            return None
        data = await self._get_json(
            f"/emby/Shows/{series_id}/Episodes",
            params={"Fields": GET_ITEM_FIELDS, "api_key": self.api_key},
        )
        episodes = data.get("Items") if isinstance(data, dict) else None
        if not isinstance(episodes, list):
            return None
        ordered: list[tuple[int, int, dict]] = []
        for ep in episodes:
            if not isinstance(ep, dict):
                continue
            try:
                season = int(ep.get("ParentIndexNumber") or 0)
                number = int(ep.get("IndexNumber") or 0)
            except (TypeError, ValueError):
                continue
            ordered.append((season, number, ep))
        ordered.sort(key=lambda entry: (entry[0], entry[1]))
        for season, number, ep in ordered:
            if (season, number) > (cur_season, cur_episode):
                return ep
        return None

    async def resolve_user(self, token: str) -> str:
        """用请求携带的令牌解析用户名；失败返回空串（不阻断播放）。"""
        token = (token or "").strip()
        if not token or token == self.api_key:
            return ""
        cached = self._user_cache.get(token)
        if cached and time.monotonic() - cached[0] < 600:
            return cached[1]
        name = ""
        try:
            data = await self._get_json("/emby/Users/Me", params={"api_key": token})
            if isinstance(data, dict):
                name = str(data.get("Name") or "")
        except EmbyError:
            name = ""
        self._user_cache[token] = (time.monotonic(), name)
        return name


def pick_media_source(item: dict, media_source_id: str = "") -> dict | None:
    """按 MediaSourceId 选播放源；未指定或找不到时取第一个。"""
    sources = item.get("MediaSources")
    if not isinstance(sources, list) or not sources:
        return None
    if media_source_id:
        for source in sources:
            if isinstance(source, dict) and str(source.get("Id") or "") == media_source_id:
                return source
    first = sources[0]
    return first if isinstance(first, dict) else None


def item_display_name(item: dict) -> str:
    name = str(item.get("Name") or "")
    series = str(item.get("SeriesName") or "")
    if series and name and series != name:
        season = item.get("ParentIndexNumber")
        episode = item.get("IndexNumber")
        if season is not None and episode is not None:
            return f"{series} S{int(season):02d}E{int(episode):02d} {name}"
        return f"{series} {name}"
    return name
