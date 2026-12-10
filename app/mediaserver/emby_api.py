"""Emby 协议兼容 API（8140 独立应用）。

路由同时支持无前缀与 ``/emby`` 前缀（同一 Router 双挂载）。
鉴权三方式：``X-Emby-Authorization``（MediaBrowser ... Token="..."）、
``X-Emby-Token`` / ``X-MediaBrowser-Token`` 头、``api_key`` 查询参数；
令牌可为媒体用户令牌或 API Key（ms_api_keys，设置中心生成，供
下载整理工具/既有归档工具 等外部系统使用；API Key 按管理员用户上下文放行）。
公开端点仅 System/Info/Public、Users/Public、AuthenticateByName
（及兼容探活的 System/Ping、Branding/Configuration、System/Endpoint）；
其余未授权返回 401 JSON。授权位 ``media`` 未开通时全部请求 403。

刷新通知（自动扫描触发）：``POST /Library/Refresh`` 扫全部库、
``POST /Library/Media/Updated`` 按 Updates 路径映射库（30 秒防抖
合并）、``POST /Items/{id}/Refresh`` 扫条目所属库；均异步执行并
立即返回 204，扫描中重复触发由 runtime pending 机制补跑一次。

用户作用域：``/Users/{id}/...`` 与令牌用户不一致时 403；管理员可
代查只读（GET），播放状态类写操作必须本人。
"""

from __future__ import annotations

import json
import logging
import re
import uuid
from typing import Any

from fastapi import APIRouter, FastAPI, Request
from fastapi.responses import (
    FileResponse, HTMLResponse, JSONResponse, RedirectResponse, Response)

from .dto import (
    image_media_type,
    item_dto,
    library_dto,
    library_view_id,
    media_source,
    parse_library_view_id,
    user_data,
    user_dto,
)

logger = logging.getLogger("mymedia.mediaserver.emby_api")

SERVER_VERSION = "4.8.0.0"
_PUBLIC_PATHS = (
    "/system/info/public",
    "/users/public",
    "/users/authenticatebyname",
    "/system/ping",
    "/branding/configuration",
    "/system/endpoint",
)
_TYPE_FROM_EMBY = {
    "movie": "movie", "series": "series", "season": "season",
    "episode": "episode", "person": "person",
}


def _error(status: int, code: str, message: str = "") -> JSONResponse:
    return JSONResponse(
        {"error": code, "message": message or code}, status_code=status)


_LANDING_PATHS = ("/", "/web", "/web/", "/web/index.html")
_DEFAULT_MEDIA_WEB_URL = ""


class _LicenseMiddleware:
    """纯 ASGI 授权门控：media 功能位未开通时全部请求 403 JSON。

    落地页路径例外：浏览器打开根路径时始终能看到说明页。
    """

    def __init__(self, app: Any, runtime: Any) -> None:
        self.app = app
        self.runtime = runtime

    async def __call__(self, scope: Any, receive: Any, send: Any) -> None:
        if scope.get("type") == "http" \
                and str(scope.get("path") or "/").lower() not in _LANDING_PATHS \
                and not self.runtime.license_allowed():
            body = json.dumps({
                "error": "license_required",
                "message": "Tesee 尚未激活或授权已过期，媒体服务端已锁定",
            }, ensure_ascii=False).encode("utf-8")
            await send({
                "type": "http.response.start", "status": 403,
                "headers": [(b"content-type", b"application/json"),
                            (b"content-length", str(len(body)).encode())],
            })
            await send({"type": "http.response.body", "body": body})
            return
        await self.app(scope, receive, send)


def _strip_emby_prefix(path: str) -> str:
    lowered = path.lower()
    if lowered.startswith("/emby/"):
        return path[5:]
    if lowered == "/emby":
        return "/"
    return path


def _is_public(path: str) -> bool:
    normalized = _strip_emby_prefix(path).lower().rstrip("/") or "/"
    return normalized in _PUBLIC_PATHS


def extract_token(request: Request) -> str:
    token = request.query_params.get("api_key") or ""
    if token:
        return token
    for header in ("x-emby-token", "x-mediabrowser-token"):
        token = request.headers.get(header) or ""
        if token:
            return token
    for header in ("x-emby-authorization", "authorization"):
        auth = request.headers.get(header) or ""
        m = re.search(r'Token\s*=\s*"?([^",\s]+)"?', auth)
        if m:
            return m.group(1)
    return ""


def _query(request: Request) -> dict[str, str]:
    """大小写不敏感的查询参数视图（键统一小写）。"""
    return {k.lower(): v for k, v in request.query_params.items()}


def _q(query: dict[str, str], name: str, default: str = "") -> str:
    return query.get(name.lower(), default)


def _q_int(query: dict[str, str], name: str, default: int = 0) -> int:
    try:
        return int(float(_q(query, name, "") or default))
    except (TypeError, ValueError):
        return default


def _q_bool(query: dict[str, str], name: str, default: bool = False) -> bool:
    raw = _q(query, name, "").strip().lower()
    if raw in ("true", "1", "yes"):
        return True
    if raw in ("false", "0", "no"):
        return False
    return default


def _split_csv(raw: str) -> list[str]:
    return [part.strip() for part in str(raw or "").split(",") if part.strip()]


async def _json_body(request: Request) -> dict:
    try:
        data = await request.json()
        return data if isinstance(data, dict) else {}
    except Exception:
        pass
    try:
        form = await request.form()
        return {str(k): v for k, v in form.items()}
    except Exception:
        return {}


def make_emby_app(runtime: Any) -> FastAPI:
    """构建 8140 用的独立 Emby 协议应用。"""
    app = FastAPI(
        title="Tesee Media Server", docs_url=None, redoc_url=None,
        openapi_url=None)
    app.add_middleware(_LicenseMiddleware, runtime=runtime)
    router = APIRouter()

    def db() -> Any:
        return runtime.db

    def server_id() -> str:
        return runtime.server_id()

    def api_key_row(request: Request) -> dict | None:
        """请求令牌命中有效 API Key 时返回该 key 行（同时更新最近使用）。"""
        token = extract_token(request)
        if not token:
            return None
        try:
            return db().ms_api_key_valid(token)
        except Exception:
            return None

    def current_user(request: Request) -> dict | None:
        token = extract_token(request)
        if not token:
            return None
        user = db().ms_user_by_token(token)
        if user is not None:
            return user
        if api_key_row(request) is not None:
            # API Key（外部系统凭据）：按管理员用户上下文放行（无管理员
            # 时取首个媒体用户）；无任何媒体用户时不放行普通端点。
            users = db().ms_list_users()
            for candidate in users:
                if int(candidate.get("is_admin") or 0):
                    return {**candidate, "_via_api_key": True}
            if users:
                return {**users[0], "_via_api_key": True}
        return None

    def require_user(request: Request) -> dict | JSONResponse:
        user = current_user(request)
        if user is None:
            return _error(401, "unauthorized", "未授权：令牌缺失或无效")
        return user

    def require_refresh_auth(request: Request) -> JSONResponse | None:
        """刷新通知鉴权：媒体用户令牌或 API Key 任一有效即放行。"""
        token = extract_token(request)
        if token and db().ms_user_by_token(token) is not None:
            return None
        if api_key_row(request) is not None:
            return None
        return _error(401, "unauthorized", "未授权：令牌或 API Key 无效")

    def check_scope(
        request: Request, user: dict, path_user_id: str,
        write: bool = False,
    ) -> JSONResponse | None:
        """用户作用域校验：本人放行；管理员只读代查放行；其余 403。"""
        try:
            target_id = int(path_user_id)
        except (TypeError, ValueError):
            return _error(404, "user_not_found", "用户不存在")
        if int(user.get("id") or 0) == target_id:
            return None
        if not write and request.method.upper() == "GET" \
                and int(user.get("is_admin") or 0):
            return None
        return _error(403, "forbidden", "无权访问其他用户的数据")

    def resolve_user_for_query(
        request: Request, user: dict, query: dict[str, str]
    ) -> tuple[dict | None, JSONResponse | None]:
        """Shows/Search 等端点的 UserId 参数作用域解析。"""
        raw = _q(query, "UserId")
        if not raw:
            return user, None
        scope_error = check_scope(request, user, raw)
        if scope_error is not None:
            return None, scope_error
        target = db().ms_get_user(int(raw))
        return (target or user), None

    def get_item_or_404(item_id: str) -> dict | None:
        text = str(item_id or "").strip()
        if not text.isdigit():
            return None
        rows, _total = db().ms_query_items(ids=[int(text)], limit=1)
        return rows[0] if rows else None

    def dto_for(item: dict, user_id: int | None,
                token: str = "", detail: bool = False,
                include_people: bool = False) -> dict:
        playstate = None
        if user_id is not None and "ps_position_ticks" not in item:
            playstate = db().ms_get_playstate(int(user_id), int(item["id"]))
        subtitles = None
        if detail and str(item.get("type")) in ("movie", "episode"):
            subtitles = db().ms_list_subtitles(int(item["id"]))
        people = None
        if (detail or include_people) and str(item.get("type")) in (
                "movie", "series", "season", "episode"):
            # 单集/季继承所属剧集演职员
            people = db().ms_get_item_people_effective(int(item["id"]))
        return item_dto(
            item, server_id(), playstate=playstate, token=token,
            subtitles=subtitles, include_media_sources=detail,
            people=people)

    def items_response(items: list[dict], total: int, start: int,
                       user_id: int | None, token: str = "",
                       include_people: bool = False) -> dict:
        return {
            "Items": [
                dto_for(item, user_id, token,
                        include_people=include_people)
                for item in items],
            "TotalRecordCount": int(total),
            "StartIndex": int(start),
        }

    def parse_types(query: dict[str, str]) -> tuple[list[str], bool]:
        raw_types = _split_csv(_q(query, "IncludeItemTypes"))
        types: list[str] = []
        wants_folder = False
        for raw in raw_types:
            lowered = raw.lower()
            if lowered == "collectionfolder":
                wants_folder = True
            elif lowered in _TYPE_FROM_EMBY:
                types.append(_TYPE_FROM_EMBY[lowered])
        return types, wants_folder

    def query_items_for(
        user_id: int, query: dict[str, str], token: str = ""
    ) -> dict:
        """GET Items 通用查询（/Users/{id}/Items 与 /Items 共用）。"""
        types, wants_folder = parse_types(query)
        if wants_folder and not types:
            views = build_views()
            return {
                "Items": views, "TotalRecordCount": len(views),
                "StartIndex": 0,
            }
        start = max(0, _q_int(query, "StartIndex", 0))
        limit_raw = _q(query, "Limit")
        limit = _q_int(query, "Limit", 100) if limit_raw else 100
        if limit <= 0:
            limit = 10000
        parent_raw = _q(query, "ParentId")
        library_id = parse_library_view_id(parent_raw)
        parent_id: int | None = None
        recursive = _q_bool(query, "Recursive", False)
        if parent_raw and library_id is None:
            if parent_raw.isdigit():
                parent_id = int(parent_raw)
            else:
                return {"Items": [], "TotalRecordCount": 0, "StartIndex": start}
        ids_raw = _split_csv(_q(query, "Ids"))
        ids = [int(i) for i in ids_raw if i.isdigit()] or None
        filters = {f.lower() for f in _split_csv(_q(query, "Filters"))}
        played = True if "isplayed" in filters else (
            False if "isunplayed" in filters else None)
        favorite = True if "isfavorite" in filters else None
        resumable = True if "isresumable" in filters else None
        search = _q(query, "SearchTerm") or None
        if search and not recursive and parent_id is None and library_id is None:
            recursive = True
        fields = {f.lower() for f in _split_csv(_q(query, "Fields"))}
        include_people = "people" in fields
        person_ids = [
            int(p) for p in _split_csv(_q(query, "PersonIds"))
            if p.isdigit()]
        if person_ids:
            # 按人物过滤作品（Emby PersonIds）：取并集后分页
            seen: dict[int, dict] = {}
            for person_id in person_ids:
                for row in db().ms_person_items(person_id):
                    seen[int(row["id"])] = row
            rows = sorted(
                seen.values(),
                key=lambda r: (str(r.get("sort_name") or ""),
                               int(r.get("id") or 0)))
            if types:
                rows = [r for r in rows
                        if str(r.get("type")) in types]
            total = len(rows)
            page = rows[start:start + limit]
            # 补齐播放状态/关联字段后组装 DTO
            if page:
                enriched, _t = db().ms_query_items(
                    ids=[int(r["id"]) for r in page], limit=len(page),
                    user_id=user_id)
                by_id = {int(r["id"]): r for r in enriched}
                page = [by_id.get(int(r["id"]), r) for r in page]
            return items_response(
                page, total, start, user_id, token,
                include_people=include_people)
        items, total = db().ms_query_items(
            library_id=library_id, parent_id=parent_id, recursive=recursive,
            types=types or None, search=search,
            sort=_q(query, "SortBy", "SortName") or "SortName",
            sort_order=_q(query, "SortOrder", "Ascending") or "Ascending",
            start=start, limit=limit, user_id=user_id,
            played=played, favorite=favorite, resumable=resumable, ids=ids)
        return items_response(
            items, total, start, user_id, token,
            include_people=include_people)

    def build_views() -> list[dict]:
        views = []
        for library in db().ms_list_libraries():
            lid = int(library["id"])
            _top, top_total = db().ms_query_items(library_id=lid, limit=0)
            views.append(library_dto(
                library, server_id(), child_count=top_total,
                recursive_count=db().ms_count_items(library_id=lid)))
        return views

    # -- System ----------------------------------------------------------
    @router.get("/System/Info/Public")
    async def system_info_public(request: Request) -> dict:
        return {
            "LocalAddress": f"http://{request.headers.get('host', '')}",
            "ServerName": runtime.server_name(),
            "Version": SERVER_VERSION,
            "ProductName": "Tesee",
            "OperatingSystem": "Linux",
            "Id": server_id(),
            "StartupWizardCompleted": True,
        }

    @router.get("/System/Info")
    async def system_info(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        info = await system_info_public(request)
        info.update({
            "HasPendingRestart": False,
            "HasUpdateAvailable": False,
            "SupportsLibraryMonitor": True,
            "WebSocketPortNumber": runtime.port,
            "CompletedInstallations": [],
            "CanSelfRestart": False,
            "CanLaunchWebBrowser": False,
            "ProgramDataPath": "",
            "ItemsByNamePath": "",
            "CachePath": "",
            "LogPath": "",
            "InternalMetadataPath": "",
            "TranscodingTempPath": "",
            "HttpServerPortNumber": runtime.port,
            "SupportsAutoRunAtStartup": False,
            "HardwareAccelerationRequiresPremiere": False,
        })
        return info

    @router.get("/System/Ping")
    async def system_ping() -> Response:
        return Response(content="Emby Server", media_type="text/plain")

    @router.get("/System/Endpoint")
    async def system_endpoint() -> dict:
        return {"IsLocal": True, "IsInNetwork": True}

    @router.get("/Branding/Configuration")
    async def branding_configuration() -> dict:
        return {"LoginDisclaimer": "", "CustomCss": ""}

    # -- Users -------------------------------------------------------------
    @router.post("/Users/AuthenticateByName")
    async def authenticate_by_name(request: Request) -> Any:
        body = await _json_body(request)
        username = str(body.get("Username") or body.get("username") or "")
        password = str(
            body.get("Pw") if body.get("Pw") is not None
            else body.get("Password") or "")
        user = db().ms_get_user_by_name(username) if username else None
        if user is None:
            return _error(401, "invalid_credentials", "用户名或密码错误")
        stored = str(user.get("password_hash") or "")
        if not stored:
            return _error(
                401, "password_not_set",
                "该用户尚未设置密码，请管理员在设置页设置后登录")
        from ..settings_center import verify_password

        if not verify_password(password, stored):
            return _error(401, "invalid_credentials", "用户名或密码错误")
        token = db().ms_create_token(int(user["id"]))
        return {
            "User": user_dto(user, server_id()),
            "AccessToken": token,
            "ServerId": server_id(),
        }

    @router.get("/Users/Public")
    async def users_public() -> list[dict]:
        return [user_dto(user, server_id()) for user in db().ms_list_users()]

    @router.get("/Users")
    async def users_list(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        if int(user.get("is_admin") or 0):
            return [user_dto(u, server_id()) for u in db().ms_list_users()]
        return [user_dto(user, server_id())]

    @router.get("/Users/Query")
    async def users_query(request: Request) -> Any:
        """Emby Users/Query：{Items, TotalRecordCount}（下载整理工具 同步用）。"""
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        users = (db().ms_list_users()
                 if int(user.get("is_admin") or 0) else [user])
        items = [user_dto(u, server_id()) for u in users]
        return {"Items": items, "TotalRecordCount": len(items)}

    @router.get("/Items/Counts")
    async def items_counts(request: Request) -> Any:
        """Emby Items/Counts：各类型条目计数（下载整理工具 同步用）。"""
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        counts = db().ms_item_counts()
        return {
            "MovieCount": counts.get("movie", 0),
            "SeriesCount": counts.get("series", 0),
            "EpisodeCount": counts.get("episode", 0),
            "ArtistCount": 0, "ProgramCount": 0, "TrailerCount": 0,
            "SongCount": 0, "AlbumCount": 0, "MusicVideoCount": 0,
            "BoxSetCount": 0, "BookCount": 0,
            "ItemCount": sum(
                n for t, n in counts.items() if t != "person"),
        }

    @router.get("/Users/{user_id}")
    async def user_detail(request: Request, user_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id)
        if scope_error is not None:
            return scope_error
        target = db().ms_get_user(int(user_id))
        if target is None:
            return _error(404, "user_not_found", "用户不存在")
        return user_dto(target, server_id())

    @router.get("/Users/{user_id}/Views")
    async def user_views(request: Request, user_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id)
        if scope_error is not None:
            return scope_error
        views = build_views()
        return {"Items": views, "TotalRecordCount": len(views),
                "StartIndex": 0}

    # -- Library folders (下载整理工具 等客户端枚举媒体库用) ----------------
    def _virtual_folders() -> list[dict]:
        folders = []
        for library in db().ms_list_libraries():
            lid = int(library["id"])
            lib_type = str(library.get("lib_type") or "mixed").lower()
            folders.append({
                "Name": str(library.get("name") or ""),
                "Locations": db().ms_library_roots(library),
                "CollectionType": lib_type if lib_type in (
                    "movies", "tvshows") else "",
                "ItemId": library_view_id(lid),
                "Id": library_view_id(lid),
                "Guid": library_view_id(lid),
                "LibraryOptions": {
                    "EnableRealtimeMonitor": False,
                    "EnableChapterImageExtraction": False,
                    "ExtractChapterImagesDuringLibraryScan": False,
                    "EnableInternetProviders": True,
                    "SaveLocalMetadata": False,
                    "PreferredMetadataLanguage": "zh",
                    "MetadataCountryCode": "CN",
                },
            })
        return folders

    @router.get("/Library/VirtualFolders")
    async def library_virtual_folders(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        return _virtual_folders()

    @router.get("/Library/SelectableMediaFolders")
    async def library_selectable_folders(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        return [{
            "Name": folder["Name"],
            "Id": folder["ItemId"],
            "Guid": folder["Guid"],
            "CollectionType": folder["CollectionType"],
        } for folder in _virtual_folders()]

    @router.get("/Users/{user_id}/Items/Resume")
    async def user_resume(request: Request, user_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id)
        if scope_error is not None:
            return scope_error
        query = _query(request)
        start = max(0, _q_int(query, "StartIndex", 0))
        limit = _q_int(query, "Limit", 12) or 12
        items = db().ms_resume(int(user_id), limit=limit, start=start)
        total = len(db().ms_resume(int(user_id), limit=10000))
        return items_response(
            items, total, start, int(user_id), extract_token(request))

    @router.get("/Users/{user_id}/Items/Latest")
    async def user_latest(request: Request, user_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id)
        if scope_error is not None:
            return scope_error
        query = _query(request)
        limit = _q_int(query, "Limit", 16) or 16
        library_id = parse_library_view_id(_q(query, "ParentId"))
        types, _folder = parse_types(query)
        items = db().ms_recent(
            limit=limit, user_id=int(user_id),
            types=types or None, library_id=library_id)
        return [dto_for(item, int(user_id), extract_token(request))
                for item in items]

    @router.get("/Users/{user_id}/Items/{item_id}")
    async def user_item_detail(
        request: Request, user_id: str, item_id: str
    ) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id)
        if scope_error is not None:
            return scope_error
        library_id = parse_library_view_id(item_id)
        if library_id is not None:
            library = db().ms_get_library(library_id)
            if library is None:
                return _error(404, "item_not_found", "条目不存在")
            return library_dto(library, server_id())
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        return dto_for(item, int(user_id), extract_token(request), detail=True)

    @router.get("/Users/{user_id}/Items")
    async def user_items(request: Request, user_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id)
        if scope_error is not None:
            return scope_error
        return query_items_for(
            int(user_id), _query(request), extract_token(request))

    @router.post("/Users/{user_id}/PlayedItems/{item_id}")
    async def mark_played(request: Request, user_id: str, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id, write=True)
        if scope_error is not None:
            return scope_error
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        from ..db import now_iso

        current = db().ms_get_playstate(int(user_id), int(item["id"])) or {}
        state = db().ms_upsert_playstate(
            int(user_id), int(item["id"]), position_ticks=0,
            play_count=int(current.get("play_count") or 0) + 1,
            played=True, last_played_at=now_iso())
        return user_data(item, state)

    @router.delete("/Users/{user_id}/PlayedItems/{item_id}")
    async def unmark_played(request: Request, user_id: str, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id, write=True)
        if scope_error is not None:
            return scope_error
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        state = db().ms_upsert_playstate(
            int(user_id), int(item["id"]), position_ticks=0,
            play_count=0, played=False)
        return user_data(item, state)

    @router.post("/Users/{user_id}/FavoriteItems/{item_id}")
    async def mark_favorite(request: Request, user_id: str, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id, write=True)
        if scope_error is not None:
            return scope_error
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        state = db().ms_upsert_playstate(
            int(user_id), int(item["id"]), favorite=True)
        return user_data(item, state)

    @router.delete("/Users/{user_id}/FavoriteItems/{item_id}")
    async def unmark_favorite(request: Request, user_id: str, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        scope_error = check_scope(request, user, user_id, write=True)
        if scope_error is not None:
            return scope_error
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        state = db().ms_upsert_playstate(
            int(user_id), int(item["id"]), favorite=False)
        return user_data(item, state)

    # -- Items / Shows -------------------------------------------------------
    @router.get("/Items/{item_id}")
    async def item_detail(request: Request, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        library_id = parse_library_view_id(item_id)
        if library_id is not None:
            library = db().ms_get_library(library_id)
            if library is None:
                return _error(404, "item_not_found", "条目不存在")
            return library_dto(library, server_id())
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        return dto_for(item, int(user["id"]), extract_token(request),
                       detail=True)

    @router.get("/Items")
    async def items_list(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        query = _query(request)
        target, scope_error = resolve_user_for_query(request, user, query)
        if scope_error is not None:
            return scope_error
        return query_items_for(
            int((target or user)["id"]), query, extract_token(request))

    @router.get("/Persons")
    async def persons_list(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        query = _query(request)
        target, scope_error = resolve_user_for_query(request, user, query)
        if scope_error is not None:
            return scope_error
        start = max(0, _q_int(query, "StartIndex", 0))
        limit = _q_int(query, "Limit", 100) or 100
        if limit <= 0:
            limit = 10000
        rows, total = db().ms_query_people(
            search=_q(query, "SearchTerm") or None,
            start=start, limit=limit)
        return items_response(
            rows, total, start, int((target or user)["id"]),
            extract_token(request))

    @router.get("/Persons/{person_id}")
    async def person_detail(request: Request, person_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        item = get_item_or_404(person_id)
        if item is None or str(item.get("type")) != "person":
            return _error(404, "item_not_found", "人物不存在")
        return dto_for(item, int(user["id"]), extract_token(request),
                       detail=True)

    @router.get("/Shows/NextUp")
    async def shows_next_up(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        query = _query(request)
        target, scope_error = resolve_user_for_query(request, user, query)
        if scope_error is not None:
            return scope_error
        limit = _q_int(query, "Limit", 12) or 12
        uid = int((target or user)["id"])
        items = db().ms_next_up(uid, limit=limit)
        return items_response(items, len(items), 0, uid,
                              extract_token(request))

    @router.get("/Shows/{series_id}/Seasons")
    async def show_seasons(request: Request, series_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        query = _query(request)
        target, scope_error = resolve_user_for_query(request, user, query)
        if scope_error is not None:
            return scope_error
        series = get_item_or_404(series_id)
        if series is None or str(series.get("type")) != "series":
            return _error(404, "item_not_found", "剧集不存在")
        uid = int((target or user)["id"])
        seasons = db().ms_children(int(series["id"]), user_id=uid)
        seasons = [s for s in seasons if str(s.get("type")) == "season"]
        seasons.sort(key=lambda s: int(s.get("season_no") or 0))
        return items_response(seasons, len(seasons), 0, uid,
                              extract_token(request))

    @router.get("/Shows/{series_id}/Episodes")
    async def show_episodes(request: Request, series_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        query = _query(request)
        target, scope_error = resolve_user_for_query(request, user, query)
        if scope_error is not None:
            return scope_error
        series = get_item_or_404(series_id)
        if series is None or str(series.get("type")) != "series":
            return _error(404, "item_not_found", "剧集不存在")
        uid = int((target or user)["id"])
        start = max(0, _q_int(query, "StartIndex", 0))
        limit = _q_int(query, "Limit", 10000) or 10000
        season_raw = _q(query, "SeasonId")
        if season_raw and season_raw.isdigit():
            items, total = db().ms_query_items(
                parent_id=int(season_raw), types=["episode"],
                sort="SortName", start=start, limit=limit, user_id=uid)
        else:
            items, total = db().ms_query_items(
                parent_id=int(series["id"]), recursive=True,
                types=["episode"], sort="SortName",
                start=start, limit=limit, user_id=uid)
        items.sort(key=lambda e: (
            int(e.get("season_no") or 0), int(e.get("episode_no") or 0)))
        return items_response(items, total, start, uid,
                              extract_token(request))

    # -- Images --------------------------------------------------------------
    def serve_image(request: Request, item_id: str, image_type: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        library_id = parse_library_view_id(item_id)
        if library_id is not None:
            if image_type.lower() != "primary":
                return _error(404, "image_not_found", "无此图片")
            path = runtime.library_image_file(library_id)
            if path is None:
                return _error(404, "image_not_found", "无此图片")
            return FileResponse(
                path, media_type=image_media_type(path),
                headers={"Cache-Control": "public, max-age=604800"})
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        path = runtime.image_file(item, image_type)
        if path is None:
            return _error(404, "image_not_found", "无此图片")
        etag = f'"{path.stat().st_mtime_ns:x}-{path.stat().st_size:x}"'
        if request.headers.get("if-none-match") == etag:
            return Response(status_code=304)
        return FileResponse(
            path, media_type=image_media_type(path),
            headers={"Cache-Control": "public, max-age=604800",
                     "ETag": etag})

    @router.get("/Items/{item_id}/Images/{image_type}/{image_index}")
    async def item_image_indexed(
        request: Request, item_id: str, image_type: str, image_index: str
    ) -> Any:
        return serve_image(request, item_id, image_type)

    @router.get("/Items/{item_id}/Images/{image_type}")
    async def item_image(
        request: Request, item_id: str, image_type: str
    ) -> Any:
        return serve_image(request, item_id, image_type)

    # -- PlaybackInfo / Stream ------------------------------------------------
    def get_playable_item(item_id: str) -> dict | None:
        """播放快路径单查：ms_get_item 一次索引查询。

        播放端点只需要条目行本身（type/path/source_path/
        runtime_ticks/cloud_file_id），不必走 ms_query_items 的
        COUNT + id 页 + 关联子查询三段式（起播时延敏感）。
        """
        text = str(item_id or "").strip()
        if not text.isdigit():
            return None
        return db().ms_get_item(int(text))

    async def playback_info(request: Request, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        item = get_playable_item(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        if str(item.get("type")) not in ("movie", "episode"):
            return _error(400, "not_playable", "该条目不可播放")
        # 时长探测与直链预解析均为后台任务，不阻塞本次返回：
        # 无时长缓存时先返回已有值（0），探测完成后下次带上。
        runtime.maybe_probe(item)
        runtime.prefetch_playback(
            item, request.headers.get("user-agent", ""))
        token = extract_token(request)
        subtitles = db().ms_list_subtitles(int(item["id"]))
        return {
            "MediaSources": [media_source(item, token, subtitles)],
            "PlaySessionId": uuid.uuid4().hex,
        }

    @router.post("/Items/{item_id}/PlaybackInfo")
    async def playback_info_post(request: Request, item_id: str) -> Any:
        return await playback_info(request, item_id)

    @router.get("/Items/{item_id}/PlaybackInfo")
    async def playback_info_get(request: Request, item_id: str) -> Any:
        return await playback_info(request, item_id)

    async def stream_item(request: Request, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        item = get_playable_item(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        decision = await runtime.resolve_stream(
            item, request.headers.get("user-agent", ""))
        if decision.kind == "file":
            return FileResponse(decision.path)
        if decision.kind == "redirect":
            return RedirectResponse(
                decision.url, status_code=302,
                headers={"Cache-Control": "no-store"})
        return _error(
            decision.status or 502, "stream_unavailable",
            decision.error or "播放源不可用")

    @router.get("/Videos/{item_id}/stream.{ext}")
    async def video_stream_ext(
        request: Request, item_id: str, ext: str
    ) -> Any:
        return await stream_item(request, item_id)

    @router.get("/Videos/{item_id}/stream")
    async def video_stream(request: Request, item_id: str) -> Any:
        return await stream_item(request, item_id)

    @router.get("/Videos/{item_id}/original.{ext}")
    async def video_original(
        request: Request, item_id: str, ext: str
    ) -> Any:
        return await stream_item(request, item_id)

    @router.get("/Items/{item_id}/Download")
    async def item_download(request: Request, item_id: str) -> Any:
        return await stream_item(request, item_id)

    @router.get(
        "/Videos/{item_id}/{media_source_id}/Subtitles/{index}/Stream.{ext}")
    async def subtitle_stream(
        request: Request, item_id: str, media_source_id: str,
        index: str, ext: str,
    ) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        subtitles = db().ms_list_subtitles(int(item["id"]))
        try:
            stream_index = int(index)
        except ValueError:
            return _error(404, "subtitle_not_found", "字幕不存在")
        position = stream_index - 2
        if position < 0 or position >= len(subtitles):
            position = stream_index
        if position < 0 or position >= len(subtitles):
            return _error(404, "subtitle_not_found", "字幕不存在")
        sub = subtitles[position]
        from pathlib import Path

        path = Path(str(sub.get("path") or ""))
        if not path.is_file():
            return _error(404, "subtitle_not_found", "字幕文件不存在")
        media_types = {
            "vtt": "text/vtt", "srt": "text/plain; charset=utf-8",
            "ass": "text/plain; charset=utf-8",
            "ssa": "text/plain; charset=utf-8",
        }
        return FileResponse(
            path,
            media_type=media_types.get(
                str(sub.get("codec") or ext).lower(),
                "text/plain; charset=utf-8"))

    # -- Sessions -------------------------------------------------------------
    async def session_event(request: Request, event: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        body = await _json_body(request)
        body_user = body.get("UserId") or body.get("userId")
        if body_user is not None and str(body_user) != str(user.get("id")):
            return _error(403, "forbidden", "无权操作其他用户的播放状态")
        item_raw = body.get("ItemId") or body.get("itemId") or ""
        item = get_item_or_404(str(item_raw))
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        position = body.get("PositionTicks")
        try:
            position_ticks = int(position) if position is not None else None
        except (TypeError, ValueError):
            position_ticks = None
        runtime.apply_playback_event(
            int(user["id"]), int(item["id"]), event, position_ticks)
        return Response(status_code=204)

    @router.post("/Sessions/Playing/Ping")
    async def session_ping(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        return Response(status_code=204)

    @router.post("/Sessions/Playing")
    async def session_playing(request: Request) -> Any:
        return await session_event(request, "playing")

    # Emby 协议的进度/停止端点在 /Sessions/Playing/ 下；/Sessions/Progress
    # 与 /Sessions/Stopped 为兼容别名（部分客户端用短路径）。
    @router.post("/Sessions/Playing/Progress")
    @router.post("/Sessions/Progress")
    async def session_progress(request: Request) -> Any:
        return await session_event(request, "progress")

    @router.post("/Sessions/Playing/Stopped")
    @router.post("/Sessions/Stopped")
    async def session_stopped(request: Request) -> Any:
        return await session_event(request, "stopped")

    # -- Library 刷新通知（自动扫描触发） -------------------------------------
    @router.post("/Library/Refresh")
    async def library_refresh(request: Request) -> Any:
        """全库增量扫描（异步执行，立即 204；下载整理工具/既有归档工具 通知入口）。"""
        auth_error = require_refresh_auth(request)
        if auth_error is not None:
            return auth_error
        await runtime.request_scan_all(source="notify")
        return Response(status_code=204)

    @router.post("/Library/Media/Updated")
    async def library_media_updated(request: Request) -> Any:
        """按 Updates 路径映射媒体库扫描（30 秒防抖合并；未命中扫全部）。"""
        auth_error = require_refresh_auth(request)
        if auth_error is not None:
            return auth_error
        body = await _json_body(request)
        updates = body.get("Updates") or body.get("updates") or []
        paths: list[str] = []
        if isinstance(updates, list):
            for entry in updates:
                if isinstance(entry, dict):
                    path = entry.get("Path") or entry.get("path") or ""
                    if str(path).strip():
                        paths.append(str(path))
        runtime.notify_media_updated(paths)
        return Response(status_code=204)

    @router.post("/Items/{item_id}/Refresh")
    async def item_refresh(request: Request, item_id: str) -> Any:
        """刷新单条目/媒体库：lib-{n} 扫该库，条目扫其所属库。"""
        auth_error = require_refresh_auth(request)
        if auth_error is not None:
            return auth_error
        library_id = parse_library_view_id(item_id)
        if library_id is not None:
            if db().ms_get_library(library_id) is None:
                return _error(404, "item_not_found", "媒体库不存在")
            await runtime.request_scan(library_id, source="notify")
            return Response(status_code=204)
        item = get_item_or_404(item_id)
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        item_library = item.get("library_id")
        if item_library:
            await runtime.request_scan(int(item_library), source="notify")
        else:
            await runtime.request_scan_all(source="notify")
        return Response(status_code=204)

    # -- Search -----------------------------------------------------------------
    @router.get("/Search/Hints")
    async def search_hints(request: Request) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        query = _query(request)
        target, scope_error = resolve_user_for_query(request, user, query)
        if scope_error is not None:
            return scope_error
        term = _q(query, "SearchTerm")
        limit = _q_int(query, "Limit", 20) or 20
        if not term:
            return {"SearchHints": [], "TotalRecordCount": 0}
        uid = int((target or user)["id"])
        items, total = db().ms_query_items(
            recursive=True, types=["movie", "series", "episode", "person"],
            search=term, limit=limit, user_id=uid)
        hints = []
        for item in items:
            hint: dict[str, Any] = {
                "ItemId": str(int(item["id"])),
                "Name": str(item.get("name") or ""),
                "Type": {
                    "movie": "Movie", "series": "Series",
                    "episode": "Episode", "person": "Person",
                }.get(str(item.get("type")), "Movie"),
                "MediaType": (
                    "" if str(item.get("type")) == "person" else "Video"),
                "IsFolder": str(item.get("type")) == "series",
            }
            if item.get("year"):
                hint["ProductionYear"] = int(item["year"])
            if item.get("poster_path"):
                from .dto import image_tag

                hint["PrimaryImageItemId"] = str(int(item["id"]))
                hint["PrimaryImageTag"] = image_tag(
                    str(item["poster_path"]), item.get("updated_at"))
            hints.append(hint)
        return {"SearchHints": hints, "TotalRecordCount": int(total)}

    # -- 落地页（仅无前缀根路径与 /web/*，免鉴权） ---------------------
    def _media_web_url() -> str:
        from .runtime import sget

        value = sget(getattr(runtime, "settings", None),
                     "media_web_url", "").strip()
        return value or _DEFAULT_MEDIA_WEB_URL

    def _landing_html() -> str:
        import html as _html

        name = _html.escape(runtime.server_name())
        web_url = _html.escape(_media_web_url(), quote=True)
        if web_url:
            web_link = ('<p>网页端媒体库在管理端打开：</p>'
                        f'<a class="btn" href="{web_url}">打开媒体库</a>')
        else:
            web_link = ('<p>网页端媒体库在管理端打开（管理端地址的 '
                        '<code>/media</code> 路径；可在设置中心「媒体服务端」'
                        '填写媒体库网址后在此显示入口）。</p>')
        if runtime.license_allowed():
            status = "媒体服务端运行中"
            status_class = "ok"
        else:
            status = "媒体服务端已锁定：Tesee 尚未激活或授权已过期"
            status_class = "warn"
        return f"""<!DOCTYPE html>
<html lang="zh-CN">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>{name} · 媒体服务端</title>
<style>
  body {{ margin:0; min-height:100vh; display:flex; align-items:center;
    justify-content:center; background:#0a101e; color:#e6ecf7;
    font-family:-apple-system,"PingFang SC","Microsoft YaHei",sans-serif; }}
  .card {{ max-width:520px; margin:24px; padding:36px 32px;
    background:#111a2e; border:1px solid #22304f; border-radius:16px; }}
  h1 {{ margin:0 0 8px; font-size:26px; }}
  .status {{ display:inline-block; margin:6px 0 18px; padding:4px 12px;
    border-radius:999px; font-size:14px; }}
  .ok {{ background:#123524; color:#5fd68b; border:1px solid #1f5c3a; }}
  .warn {{ background:#3a2a12; color:#f0b35e; border:1px solid #6b4d1f; }}
  p {{ line-height:1.7; color:#b9c6dd; }}
  code {{ background:#0a101e; padding:2px 6px; border-radius:6px;
    color:#8fb4ff; word-break:break-all; }}
  a.btn {{ display:inline-block; margin-top:14px; padding:10px 20px;
    background:#5285ea; color:#fff; border-radius:10px;
    text-decoration:none; }}
</style>
</head>
<body>
<div class="card">
  <h1>{name}</h1>
  <span class="status {status_class}">{status}</span>
  <p>这是 Tesee 媒体服务端（Emby 协议兼容）。请在 SenPlayer、Infuse
  或 Emby 客户端中添加此服务器地址，填入本页的域名即可登录浏览与播放。</p>
  {web_link}
</div>
</body>
</html>"""

    @app.get("/", response_class=HTMLResponse, include_in_schema=False)
    @app.get("/web", response_class=HTMLResponse, include_in_schema=False)
    @app.get("/web/", response_class=HTMLResponse, include_in_schema=False)
    @app.get("/web/index.html", response_class=HTMLResponse,
             include_in_schema=False)
    async def landing() -> HTMLResponse:
        return HTMLResponse(_landing_html())

    app.include_router(router)
    app.include_router(router, prefix="/emby")
    return app
