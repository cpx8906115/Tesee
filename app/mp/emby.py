"""Emby API 客户端：复用现有设置 emby_url / emby_api_key。

只读查询为主（榜单在库匹配、字幕扫描、缺集扫描），另有条目刷新。
网络/HTTP 错误抛 :class:`EmbyError`，由调用方降级处理；凭据只进请求头，
永不进日志与异常文本。

缓存：单条目查询（get_item）与榜单标注用的 tmdb_index 走与 redia
播放共用的 60 秒条目缓存（app.emby_item_cache，键含 item_id+fields）；
全库扫描类 items()/series_episodes() 不缓存（扫描要新鲜数据）。
refresh_item 后失效该条目与 tmdb_index。未注入 client 时经
http_pool 共享连接池复用连接。
"""

from __future__ import annotations

from typing import Any

import httpx

from ..emby_item_cache import item_cache_key, shared_item_cache
from .common import sget, sget_secret

GET_ITEM_FIELDS = "ProviderIds,Path,MediaSources,ProductionYear"
TMDB_INDEX_FIELDS = "ProviderIds,Path,ProductionYear"


class EmbyError(Exception):
    """Emby 请求失败（消息不含凭据）。"""


def tmdb_id_of(item: dict) -> str:
    """从 Emby 条目 ProviderIds 提取 TMDB id（键名大小写不敏感）。"""
    providers = item.get("ProviderIds") or {}
    if isinstance(providers, dict):
        for key, value in providers.items():
            if str(key).lower() == "tmdb" and value not in (None, ""):
                return str(value)
    return ""


def media_type_of(item: dict) -> str:
    kind = str(item.get("Type") or "")
    if kind == "Series":
        return "tv"
    if kind == "Movie":
        return "movie"
    return ""


class EmbyClient:
    """Emby 客户端（异步）。可注入 httpx.AsyncClient（测试用 MockTransport）。"""

    def __init__(
        self,
        base_url: str,
        api_key: str,
        client: httpx.AsyncClient | None = None,
        timeout: float = 20.0,
    ) -> None:
        self.base_url = (base_url or "").strip().rstrip("/")
        self.api_key = (api_key or "").strip()
        self._client = client
        self._timeout = timeout

    @classmethod
    def from_settings(cls, settings: Any, client: httpx.AsyncClient | None = None) -> "EmbyClient":
        return cls(
            sget(settings, "emby_url", "http://127.0.0.1:8096"),
            sget_secret(settings, "emby_api_key"),
            client=client,
        )

    @property
    def configured(self) -> bool:
        return bool(self.base_url and self.api_key)

    def _headers(self) -> dict[str, str]:
        return {"X-Emby-Token": self.api_key, "Accept": "application/json"}

    async def _request(self, method: str, path: str, params: dict | None = None) -> Any:
        if not self.base_url:
            raise EmbyError("Emby 地址未配置")
        if not self.api_key:
            raise EmbyError("Emby API Key 未配置")
        url = f"{self.base_url}{path}"
        try:
            if self._client is not None:
                resp = await self._client.request(
                    method, url, params=params or {}, headers=self._headers()
                )
            else:
                from ..http_pool import get_shared_client

                client = get_shared_client("mp-emby", timeout=self._timeout)
                resp = await client.request(
                    method, url, params=params or {}, headers=self._headers(),
                    timeout=self._timeout,
                )
        except httpx.HTTPError as exc:
            raise EmbyError(f"Emby 网络请求失败：{type(exc).__name__}") from None
        if resp.status_code in (401, 403):
            raise EmbyError("Emby API Key 无效或无权限")
        if resp.status_code >= 400:
            raise EmbyError(f"Emby 接口错误（HTTP {resp.status_code}）")
        if not resp.content:
            return {}
        try:
            return resp.json()
        except ValueError:
            raise EmbyError("Emby 返回了非 JSON 响应") from None

    async def _get(self, path: str, params: dict | None = None) -> Any:
        return await self._request("GET", path, params)

    # -- 库与条目 --------------------------------------------------------
    async def virtual_folders(self) -> list[dict]:
        data = await self._get("/emby/Library/VirtualFolders")
        return data if isinstance(data, list) else []

    async def items(
        self,
        item_types: str,
        *,
        parent_id: str = "",
        fields: str = "ProviderIds,Path,ProductionYear",
        page_size: int = 200,
    ) -> list[dict]:
        """递归分页查询条目（IncludeItemTypes 如 "Movie,Series"）。"""
        out: list[dict] = []
        start = 0
        while True:
            params: dict[str, Any] = {
                "Recursive": "true",
                "IncludeItemTypes": item_types,
                "Fields": fields,
                "StartIndex": start,
                "Limit": page_size,
            }
            if parent_id:
                params["ParentId"] = parent_id
            data = await self._get("/emby/Items", params)
            batch = (data or {}).get("Items") or []
            out.extend(batch)
            total = int((data or {}).get("TotalRecordCount") or len(out))
            start += len(batch)
            if not batch or start >= total:
                break
        return out

    async def get_item(self, item_id: str) -> dict | None:
        async def _fetch() -> dict | None:
            data = await self._get(
                f"/emby/Items/{item_id}",
                {"Fields": GET_ITEM_FIELDS},
            )
            return data if isinstance(data, dict) and data.get("Id") else None

        key = item_cache_key(self.base_url, str(item_id), GET_ITEM_FIELDS)
        return await shared_item_cache.get_or_fetch(key, _fetch)

    async def series_episodes(self, series_id: str) -> list[dict]:
        data = await self._get(
            f"/emby/Shows/{series_id}/Episodes",
            {"Fields": "ProviderIds,Path,MediaSources"},
        )
        return (data or {}).get("Items") or []

    async def tmdb_index(self) -> dict[tuple[str, str], dict]:
        """(media_type, tmdb_id) -> Emby 条目，供榜单「已在库」匹配。

        全库分页扫描较贵，60 秒内复用（与条目缓存共用存储；新入库
        条目的「已在库」标注最迟 60 秒后出现）。
        """
        async def _fetch() -> dict[tuple[str, str], dict]:
            index: dict[tuple[str, str], dict] = {}
            for item in await self.items("Movie,Series"):
                tmdb_id = tmdb_id_of(item)
                media_type = media_type_of(item)
                if tmdb_id and media_type:
                    index[(media_type, tmdb_id)] = item
            return index

        key = item_cache_key(self.base_url, "__tmdb_index__", TMDB_INDEX_FIELDS)
        return await shared_item_cache.get_or_fetch(key, _fetch)

    async def refresh_item(self, item_id: str) -> bool:
        try:
            await self._request(
                "POST", f"/emby/Items/{item_id}/Refresh", {"Recursive": "false"}
            )
            # 条目已刷新：失效其缓存与 tmdb_index，避免标注读到旧元数据
            shared_item_cache.invalidate(base_url=self.base_url, item_id=str(item_id))
            shared_item_cache.invalidate(
                item_cache_key(self.base_url, "__tmdb_index__", TMDB_INDEX_FIELDS))
            return True
        except EmbyError:
            return False

    async def ping(self) -> dict:
        data = await self._get("/emby/System/Info")
        return data if isinstance(data, dict) else {}
