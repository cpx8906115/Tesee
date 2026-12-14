"""Emby 协议兼容 API（8140 独立应用）。

路由同时支持无前缀与 ``/emby`` 前缀（同一 Router 双挂载）。
鉴权三方式：``X-Emby-Authorization``（MediaBrowser ... Token="..."）、
``X-Emby-Token`` / ``X-MediaBrowser-Token`` 头、``api_key`` 查询参数；
令牌可为媒体用户令牌或 API Key（ms_api_keys，设置中心生成，供
外部系统使用；API Key 按管理员用户上下文放行）。
公开端点仅 System/Info/Public、Users/Public、AuthenticateByName
（及兼容探活的 System/Ping、Branding/Configuration、System/Endpoint）；
其余未授权返回 401 JSON。授权位 ``media`` 未开通时全部请求 403。

刷新通知（自动扫描触发）：``POST /Library/Refresh`` 扫全部库、
``POST /Library/Media/Updated`` 按 Updates 路径映射库（30 秒防抖
合并）、``POST /Items/{id}/Refresh`` 局部扫条目子树；均异步执行并
立即返回 204，扫描中重复触发由 runtime pending 机制补跑一次。

用户作用域：``/Users/{id}/...`` 与令牌用户不一致时 403；管理员可
代查只读（GET），播放状态类写操作必须本人。
"""

from __future__ import annotations

import json
import logging
import re
import time
import uuid
from typing import Any

from fastapi import APIRouter, FastAPI, Request
from fastapi.responses import (
    FileResponse, HTMLResponse, JSONResponse, RedirectResponse, Response)

from .dto import (
    image_media_type,
    item_dto,
    item_dto_json_bytes,
    library_dto,
    library_view_id,
    media_source,
    parse_library_view_id,
    subtitle_for_stream_index,
    user_data,
    user_dto,
)
from . import versions as versions_mod

logger = logging.getLogger("mymedia.mediaserver.emby_api")

SERVER_VERSION = "4.8.0.0"
_TYPE_FROM_EMBY = {
    "movie": "movie", "series": "series", "season": "season",
    "episode": "episode", "person": "person",
    "folder": "folder", "video": "video", "boxset": "boxset",
}
_PLAYABLE = ("movie", "episode", "video")


def _error(status: int, code: str, message: str = "") -> JSONResponse:
    return JSONResponse(
        {"error": code, "message": message or code}, status_code=status)


_LANDING_PATHS = ("/", "/web", "/web/", "/web/index.html")
# 管理端默认端口：落地页「打开媒体库」链接按请求 Host 推导到此端口，
# 不写死任何个人域名；管理端端口/域名不同时用 media_web_url 设置覆盖。
_ADMIN_PORT = 8120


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


# 大列表响应封顶：显式 Limit 尊重但不超过硬上限，TotalRecordCount
# 仍报真实总数，客户端按 StartIndex 分页取余下（SenPlayer/Infuse
# 与内部 mp 客户端均分页）。Episodes 单剧全集列表内部缺集扫描
# 无 Limit 依赖全量，硬上限放宽到 2000。
_MAX_LIMIT = 1000
_MAX_EPISODES_LIMIT = 2000


def _capped_limit(query: dict[str, str], default: int,
                  hard: int = _MAX_LIMIT,
                  zero_means_all: bool = False) -> int:
    """解析 Limit 并封顶：缺失/非法取 default；超硬上限截断。

    ``zero_means_all`` 的端点旧语义 Limit<=0 为「全部」（旧封顶
    10000），现截到硬上限；其余端点 Limit<=0 回落 default（负数
    直达 SQLite LIMIT -1 等于不限量，必须拦下）。
    """
    if not _q(query, "Limit"):
        return min(default, hard)
    limit = _q_int(query, "Limit", default)
    if limit <= 0:
        return hard if zero_means_all else min(default, hard)
    return min(limit, hard)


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
    # 8140 同挂 perf 中间件：慢请求落 slow_requests（路径归一化），
    # 指标/DB 经 app.state 注入（与主应用同口径）。
    from ..perf import PerfMiddleware, RequestMetrics

    app.state.db = runtime.db
    app.state.perf_metrics = RequestMetrics()
    app.add_middleware(PerfMiddleware)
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

    def get_item_or_404(
            item_id: str, user_id: int | None = None) -> dict | None:
        # 单查完整行（一次 PK 查询+计数聚合），替代
        # ms_query_items 的 COUNT+id 页+完整行三段式
        text = str(item_id or "").strip()
        if not text.isdigit():
            return None
        return db().ms_get_item_full(int(text), user_id=user_id)

    def _batch_effective_people(
            items: list[dict]) -> dict[int, list[dict]]:
        """批量求有效演职员（db 层一次批量查询，见
        ms_effective_people_batch）：同剧多集只查一次剧集
        演职员，整页 3 次查询替代逐条目查询。"""
        return db().ms_effective_people_batch(items)

    def _dedupe_season_rows(
            seasons: list[dict], uid: int) -> list[dict]:
        """同季号重复季行去重：优先有单集子项者，并列取 id 较小者。"""
        if len(seasons) <= 1:
            return seasons
        groups: dict[int, list[dict]] = {}
        for season in seasons:
            groups.setdefault(
                int(season.get("season_no") or 0), []).append(season)
        if all(len(group) == 1 for group in groups.values()):
            return seasons
        dup_ids = [
            int(s["id"]) for group in groups.values() if len(group) > 1
            for s in group]
        children = db().ms_children_batch(dup_ids, user_id=uid)
        ep_counts = {
            sid: sum(1 for c in children.get(sid, [])
                     if str(c.get("type")) == "episode")
            for sid in dup_ids}
        picked: list[dict] = []
        for season_no in sorted(groups):
            group = groups[season_no]
            if len(group) == 1:
                picked.append(group[0])
            else:
                picked.append(sorted(
                    group,
                    key=lambda s: (-ep_counts.get(int(s["id"]), 0),
                                   int(s["id"])))[0])
        return picked

    def _sibling_seasons(season: dict, uid: int) -> list[dict]:
        """与给定季行同剧同季号的全部季行（含自身），按 id 升序。"""
        series_id = season.get("parent_id")
        if not series_id:
            return [season]
        season_no = int(season.get("season_no") or 0)
        siblings = [
            s for s in db().ms_children(int(series_id), user_id=uid)
            if str(s.get("type")) == "season"
            and int(s.get("season_no") or 0) == season_no]
        return siblings or [season]

    def _merged_season_children(
            season: dict, uid: int) -> list[dict] | None:
        """合并同剧同季号全部季行下的子项；无重复季行时返回 None。

        单集按集号去重（有播放路径者优先，其次季行 id 较小者），
        非单集子项全部保留；结果按集号排序。
        """
        siblings = _sibling_seasons(season, uid)
        if len(siblings) <= 1:
            return None
        children = db().ms_children_batch(
            [int(s["id"]) for s in siblings], user_id=uid)
        by_episode: dict[int, dict] = {}
        others: list[dict] = []
        for sibling in siblings:
            for child in children.get(int(sibling["id"]), []):
                if str(child.get("type")) != "episode":
                    others.append(child)
                    continue
                ep_no = int(child.get("episode_no") or 0)
                existing = by_episode.get(ep_no)
                if existing is None:
                    by_episode[ep_no] = child
                    continue
                new_rank = 1 if (child.get("path")
                                 or child.get("source_path")) else 0
                old_rank = 1 if (existing.get("path")
                                 or existing.get("source_path")) else 0
                if new_rank > old_rank:
                    by_episode[ep_no] = child
        merged = [by_episode[ep_no] for ep_no in sorted(by_episode)]
        return merged + others

    # -- 多版本（双源同集/同片合并） ---------------------------------------
    def _version_group(
            item_id: int, uid: int | None = None,
            row: dict | None = None) -> list[dict]:
        """条目所在多版本组（主版本在首位）；不可分组返回 [自身]。"""
        try:
            group = db().ms_version_group(
                int(item_id), user_id=uid, row=row)
        except Exception:
            logger.exception("多版本分组查询失败 item=%s", item_id)
            return []
        return group or []

    def _primary_item(item: dict, uid: int | None = None) -> dict:
        """解析条目所属组主条目行（无组时自身）。"""
        if str(item.get("type")) not in _PLAYABLE:
            return item
        group = _version_group(int(item["id"]), uid, row=item)
        return group[0] if group else item

    def _merged_subtitles(
            member_ids: list[int],
            subs_map: dict[int, list[dict]] | None = None) -> list[dict]:
        """组内全部外挂字幕按路径去重（主版本优先顺序）。"""
        batch = subs_map if subs_map is not None else (
            db().ms_list_subtitles_batch(member_ids))
        merged: list[dict] = []
        seen_paths: set[str] = set()
        for member_id in member_ids:
            for sub in batch.get(int(member_id), []):
                path = str(sub.get("path") or "")
                if path and path in seen_paths:
                    continue
                if path:
                    seen_paths.add(path)
                merged.append(sub)
        return merged

    def _versions_payload(
            members: list[dict],
            media_map: dict[int, dict] | None = None,
            subs_map: dict[int, list[dict]] | None = None) -> list[dict]:
        """组装 dto versions：每版真实流+字幕+带来源名（主版字幕合并）。"""
        member_ids = [int(m["id"]) for m in members]
        if media_map is None:
            media_map = db().ms_get_media_streams_batch(member_ids)
        if subs_map is None:
            subs_map = db().ms_list_subtitles_batch(member_ids)
        payload: list[dict] = []
        for index, member in enumerate(members):
            member_id = int(member["id"])
            if index == 0 and len(members) > 1:
                subtitles = _merged_subtitles(member_ids, subs_map)
            else:
                subtitles = subs_map.get(member_id, [])
            payload.append({
                "item": member,
                "media_info": media_map.get(member_id),
                "subtitles": subtitles,
                "name": versions_mod.version_name(
                    member, media_map.get(member_id),
                    multi=len(members) > 1),
            })
        return payload

    def _range_start(request: Request) -> int:
        """Range 头起始字节；无 Range 返回 0，无法解析返回 -1。"""
        raw = request.headers.get("range") or ""
        if not raw:
            return 0
        match = re.search(r"bytes=(\d+)-", raw)
        return int(match.group(1)) if match else -1

    def _record_play(
            request: Request, item: dict, user: dict, result: str,
            duration_ms: int, decision: Any = None,
            error: str = "") -> None:
        """媒体服务端播放落 play_records（仪表盘今日播放统计）。

        成功类（redirect/proxy）仅无 Range 或 Range 起始 0 时记录，
        避免同一播放多次 Range 重复计数；failed/error 每次记录。
        落库失败只记日志，不影响播放。
        """
        if result in ("redirect", "proxy") and _range_start(request) != 0:
            return
        try:
            client = (
                request.headers.get("x-emby-client")
                or request.headers.get("user-agent") or "")[:200]
            db().add_play_record(
                server_id=None,
                item_id=str(item.get("id") or ""),
                item_name=str(item.get("name") or ""),
                user_name=str(user.get("name") or ""),
                client=client,
                result=result,
                drive=str(getattr(decision, "drive", "") or ""),
                cloud_path=str(getattr(decision, "cloud_path", "") or ""),
                duration_ms=int(duration_ms),
                error=error or str(getattr(decision, "error", "") or ""),
                prefetch_hit=1 if getattr(
                    decision, "prefetch_hit", False) else 0,
                cache_hit=1 if getattr(
                    decision, "cache_hit", False) else 0,
            )
        except Exception:
            logger.exception("播放记录落库失败")

    _MEDIA_UNSET = object()

    def _resolve_dto_args(item: dict, user_id: int | None,
                          token: str = "", detail: bool = False,
                          include_people: bool = False,
                          people: list[dict] | None = None,
                          media_info: Any = _MEDIA_UNSET,
                          include_media_streams: bool = False,
                          versions: list[dict] | None = None,
                          versions_media_map: dict[int, dict] | None = None,
                          versions_subs_map: dict[int, list[dict]] | None = None,
                          playstate_map: dict[int, dict] | None = None
                          ) -> tuple[dict, dict]:
        """解析 DTO 组装输入（版本组/播放状态/字幕/演职员/真实流），
        返回 (条目行, item_dto 关键字参数)。dict 与 JSON 片段
        两条组装路径共用，保证输出同源。playstate_map 为列表
        整页预取的播放状态（键为条目 id，缺键=无记录），给出时
        不再逐条查询。"""
        versions_payload: list[dict] | None = None
        if detail and str(item.get("type")) in _PLAYABLE:
            # 详情传组内任一 id 返回主条目 DTO（含全部 MediaSources，
            # 字幕合并组内全部外挂字幕，People 按主条目）
            group = _version_group(int(item["id"]), user_id, row=item)
            if group:
                item = group[0]
                if len(group) > 1:
                    versions_payload = _versions_payload(group)
        elif versions and len(versions) > 1:
            versions_payload = _versions_payload(
                versions, media_map=versions_media_map,
                subs_map=versions_subs_map)
        playstate = None
        if "ps_position_ticks" not in item:
            if playstate_map is not None:
                playstate = playstate_map.get(int(item["id"]))
            elif user_id is not None:
                playstate = db().ms_get_playstate(
                    int(user_id), int(item["id"]))
        playable = str(item.get("type")) in _PLAYABLE
        subtitles = None
        if detail and playable:
            if versions_payload:
                subtitles = versions_payload[0]["subtitles"]
            else:
                subtitles = db().ms_list_subtitles(int(item["id"]))
        if people is None and (detail or include_people) and str(
                item.get("type")) in (
                "movie", "series", "season", "episode"):
            # 单集/季继承所属剧集演职员
            people = db().ms_get_item_people_effective(int(item["id"]))
        resolved_media_info: dict | None = None
        if playable and (detail or include_media_streams or versions_payload):
            if versions_payload:
                resolved_media_info = versions_payload[0]["media_info"]
            elif media_info is _MEDIA_UNSET:
                resolved_media_info = db().ms_get_media_streams(
                    int(item["id"]))
            else:
                resolved_media_info = media_info
            if detail:
                # 详情命中无真实流时后台探测（不阻塞本次返回）
                probe = getattr(runtime, "maybe_probe_media_streams", None)
                if callable(probe):
                    probe(item, resolved_media_info)
        return item, {
            "playstate": playstate, "token": token,
            "subtitles": subtitles,
            "include_media_sources": detail or bool(versions_payload),
            "people": people, "media_info": resolved_media_info,
            "include_media_streams": include_media_streams,
            "versions": versions_payload,
        }

    def dto_for(item: dict, user_id: int | None,
                token: str = "", detail: bool = False,
                include_people: bool = False,
                people: list[dict] | None = None,
                media_info: Any = _MEDIA_UNSET,
                include_media_streams: bool = False,
                versions: list[dict] | None = None,
                versions_media_map: dict[int, dict] | None = None,
                versions_subs_map: dict[int, list[dict]] | None = None,
                playstate_map: dict[int, dict] | None = None
                ) -> dict:
        resolved_item, kwargs = _resolve_dto_args(
            item, user_id, token, detail=detail,
            include_people=include_people, people=people,
            media_info=media_info,
            include_media_streams=include_media_streams,
            versions=versions, versions_media_map=versions_media_map,
            versions_subs_map=versions_subs_map,
            playstate_map=playstate_map)
        return item_dto(resolved_item, server_id(), **kwargs)

    def dto_fragment_for(item: dict, user_id: int | None,
                         token: str = "",
                         include_people: bool = False,
                         people: list[dict] | None = None,
                         media_info: Any = _MEDIA_UNSET,
                         include_media_streams: bool = False,
                         versions: list[dict] | None = None,
                         versions_media_map: dict[int, dict] | None = None,
                         versions_subs_map: dict[int, list[dict]] | None = None,
                         playstate_map: dict[int, dict] | None = None
                         ) -> bytes:
        """列表用单条 JSON 片段（与 dto_for 同源解析，片段缓存）。"""
        resolved_item, kwargs = _resolve_dto_args(
            item, user_id, token, detail=False,
            include_people=include_people, people=people,
            media_info=media_info,
            include_media_streams=include_media_streams,
            versions=versions, versions_media_map=versions_media_map,
            versions_subs_map=versions_subs_map,
            playstate_map=playstate_map)
        return item_dto_json_bytes(resolved_item, server_id(), **kwargs)

    def _list_fragments(items: list[dict], user_id: int | None,
                        token: str = "",
                        include_people: bool = False,
                        include_media_streams: bool = False,
                        version_map: dict[int, list[dict]] | None = None
                        ) -> list[bytes]:
        """整页批量预取（演职员/真实流/版本流字幕/播放状态）后
        逐条取 JSON 片段，消除残余逐条查询。"""
        people_map = _batch_effective_people(items) if include_people else {}
        media_map: dict[int, dict] = {}
        if include_media_streams:
            media_map = db().ms_get_media_streams_batch(
                [int(item["id"]) for item in items
                 if str(item.get("type")) in _PLAYABLE])
        # 多版本成员的流/字幕整页预取，避免逐组重复批量查询
        versions_media_map: dict[int, dict] | None = None
        versions_subs_map: dict[int, list[dict]] | None = None
        multi_member_ids = [
            int(member["id"])
            for members in (version_map or {}).values() if len(members) > 1
            for member in members]
        if multi_member_ids:
            versions_media_map = db().ms_get_media_streams_batch(
                multi_member_ids)
            versions_subs_map = db().ms_list_subtitles_batch(
                multi_member_ids)
        # 未带 ps_* 的行（如 /Persons 人物行）整页批量补播放状态
        playstate_map: dict[int, dict] | None = None
        if user_id is not None:
            missing_ids = [
                int(item["id"]) for item in items
                if "ps_position_ticks" not in item]
            if missing_ids:
                playstate_map = db().ms_get_playstates_batch(
                    int(user_id), missing_ids)
        return [
            dto_fragment_for(
                item, user_id, token,
                include_people=include_people,
                people=people_map.get(int(item["id"])),
                media_info=media_map.get(int(item["id"])),
                include_media_streams=include_media_streams,
                versions=(version_map or {}).get(int(item["id"])),
                versions_media_map=versions_media_map,
                versions_subs_map=versions_subs_map,
                playstate_map=playstate_map)
            for item in items]

    def items_response(items: list[dict], total: int, start: int,
                       user_id: int | None, token: str = "",
                       include_people: bool = False,
                       include_media_streams: bool = False,
                       version_map: dict[int, list[dict]] | None = None
                       ) -> Response:
        """Items 列表响应：逐条 JSON 片段拼接（字节与整包
        JSONResponse 渲染一致，热路径免重复序列化）。"""
        fragments = _list_fragments(
            items, user_id, token, include_people=include_people,
            include_media_streams=include_media_streams,
            version_map=version_map)
        body = (
            b'{"Items":[' + b",".join(fragments)
            + b'],"TotalRecordCount":' + str(int(total)).encode("ascii")
            + b',"StartIndex":' + str(int(start)).encode("ascii") + b"}")
        return Response(content=body, media_type="application/json")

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
    ) -> Any:
        """GET Items 通用查询（/Users/{id}/Items 与 /Items 共用）。"""
        types, wants_folder = parse_types(query)
        if wants_folder and not types:
            views = build_views()
            return {
                "Items": views, "TotalRecordCount": len(views),
                "StartIndex": 0,
            }
        start = max(0, _q_int(query, "StartIndex", 0))
        limit = _capped_limit(query, 100, zero_means_all=True)
        parent_raw = _q(query, "ParentId")
        library_id = parse_library_view_id(parent_raw)
        parent_id: int | None = None
        recursive = _q_bool(query, "Recursive", False)
        wants_collections = parent_raw.lower() in (
            "collections", "boxsets")
        if parent_raw and library_id is None and not wants_collections:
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
        include_people = True  # 列表恒带演职员：部分播放器 Fields 不含 People 也期望演员表
        include_media_streams = bool(
            fields & {"mediastreams", "mediasources"})
        # 合集（BoxSet）：ParentId=collections 或
        # IncludeItemTypes=BoxSet 列合集；ParentId 指向合集条目
        # 时列成员（多版本分组、按年份排序）
        if wants_collections or types == ["boxset"]:
            rows, total = db().ms_list_collections(
                start=start, limit=limit)
            return items_response(
                rows, total, start, user_id, token,
                include_people=False)
        if parent_id is not None and ids is None:
            parent_item = get_item_or_404(str(parent_id))
            if parent_item is not None and str(
                    parent_item.get("type")) == "boxset":
                members = db().ms_collection_items(
                    int(parent_item.get("tmdb_id") or 0))
                version_map: dict[int, list[dict]] = {}
                if members:
                    enriched, _t = db().ms_query_items(
                        ids=[int(r["id"]) for r in members],
                        limit=len(members), user_id=user_id)
                    by_id = {int(r["id"]): r for r in enriched}
                    members = [by_id.get(int(r["id"]), r)
                               for r in members]
                    members, version_map = db().ms_group_item_rows(
                        members, user_id=user_id)
                    members.sort(key=lambda r: (
                        int(r.get("year") or 9999),
                        str(r.get("sort_name") or ""),
                        int(r["id"])))
                total = len(members)
                return items_response(
                    members[start:start + limit], total, start,
                    user_id, token, include_people=include_people,
                    include_media_streams=include_media_streams,
                    version_map=version_map)
        person_ids = [
            int(p) for p in _split_csv(_q(query, "PersonIds"))
            if p.isdigit()]
        if person_ids:
            # 按人物过滤作品（Emby PersonIds）：取并集后多版本分组再分页
            seen: dict[int, dict] = {}
            for person_id in person_ids:
                for row in db().ms_person_items(person_id):
                    seen[int(row["id"])] = row
            rows = list(seen.values())
            if types:
                rows = [r for r in rows
                        if str(r.get("type")) in types]
            # 补齐播放状态/关联字段后分组（计数按组）
            version_map: dict[int, list[dict]] = {}
            if rows:
                enriched, _t = db().ms_query_items(
                    ids=[int(r["id"]) for r in rows], limit=len(rows),
                    user_id=user_id)
                by_id = {int(r["id"]): r for r in enriched}
                rows = [by_id.get(int(r["id"]), r) for r in rows]
                rows, version_map = db().ms_group_item_rows(
                    rows, user_id=user_id)
            rows.sort(
                key=lambda r: (str(r.get("sort_name") or ""),
                               int(r.get("id") or 0)))
            total = len(rows)
            page = rows[start:start + limit]
            return items_response(
                page, total, start, user_id, token,
                include_people=include_people,
                include_media_streams=include_media_streams,
                version_map=version_map)
        if parent_id is not None and not recursive and ids is None \
                and not search:
            # ParentId 指向有重复季行的季：合并同季号全部季行的单集，
            # 避免播放器选中空季行时列表为空；指向剧集时季行去重
            parent_item = get_item_or_404(str(parent_id))
            parent_type = str((parent_item or {}).get("type"))
            merged: list[dict] | None = None
            if parent_type == "season":
                merged = _merged_season_children(parent_item, user_id)
            elif parent_type == "series":
                children = db().ms_children(parent_id, user_id=user_id)
                season_rows = [
                    c for c in children if str(c.get("type")) == "season"]
                deduped = _dedupe_season_rows(season_rows, user_id)
                if len(deduped) != len(season_rows):
                    keep_ids = {int(s["id"]) for s in deduped}
                    merged = [
                        c for c in children
                        if str(c.get("type")) != "season"
                        or int(c["id"]) in keep_ids]
            if merged is not None:
                rows = merged
                if types:
                    rows = [r for r in rows
                            if str(r.get("type")) in types]
                # 双源同集多版本分组（重复季合并后再按组去重，
                # 已看/收藏等过滤按组合并状态）
                rows, version_map = db().ms_group_item_rows(
                    rows, user_id=user_id)
                if played is not None:
                    rows = [r for r in rows
                            if bool(r.get("ps_played")) == played]
                if favorite is not None:
                    rows = [r for r in rows
                            if bool(r.get("ps_favorite")) == favorite]
                if resumable is not None:
                    rows = [
                        r for r in rows
                        if (int(r.get("ps_position_ticks") or 0) > 0
                            and not r.get("ps_played")) == resumable]
                total = len(rows)
                return items_response(
                    rows[start:start + limit], total, start,
                    user_id, token, include_people=include_people,
                    include_media_streams=include_media_streams,
                    version_map=version_map)
        items, total, version_map = db().ms_query_items_grouped(
            library_id=library_id, parent_id=parent_id, recursive=recursive,
            types=types or None, search=search,
            sort=_q(query, "SortBy", "SortName") or "SortName",
            sort_order=_q(query, "SortOrder", "Ascending") or "Ascending",
            start=start, limit=limit, user_id=user_id,
            played=played, favorite=favorite, resumable=resumable, ids=ids)
        return items_response(
            items, total, start, user_id, token,
            include_people=include_people,
            include_media_streams=include_media_streams,
            version_map=version_map)

    def build_views() -> list[dict]:
        views = []
        for library in db().ms_list_libraries():
            lid = int(library["id"])
            views.append(library_dto(
                library, server_id(),
                child_count=db().ms_library_top_count(lid),
                recursive_count=db().ms_count_items(library_id=lid),
                cover_tag=_library_cover_tag(lid)))
        # 合集视图（Emby Collections）：有本地成员的合集才出现
        try:
            _rows, collection_total = db().ms_list_collections(limit=1)
        except Exception:
            collection_total = 0
        if collection_total:
            views.append({
                "Id": "collections",
                "Name": "合集",
                "ServerId": server_id(),
                "Type": "CollectionFolder",
                "CollectionType": "boxsets",
                "IsFolder": True,
                "LocationType": "FileSystem",
                "Path": "",
                "ChildCount": int(collection_total),
                "RecursiveItemCount": int(collection_total),
                "ImageTags": {},
                "BackdropImageTags": [],
                "UserData": {
                    "PlaybackPositionTicks": 0, "PlayCount": 0,
                    "IsFavorite": False, "Played": False,
                    "PlayedPercentage": 0.0,
                },
            })
        return views

    def _library_cover_tag(library_id: int) -> str:
        getter = getattr(runtime, "library_cover_tag", None)
        if not callable(getter):
            return ""
        try:
            return str(getter(int(library_id)) or "")
        except Exception:
            logger.exception("媒体库封面 tag 获取失败 library=%s", library_id)
            return ""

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
            "VideoCount": counts.get("video", 0),
            "FolderCount": counts.get("folder", 0),
            "ArtistCount": 0, "ProgramCount": 0, "TrailerCount": 0,
            "SongCount": 0, "AlbumCount": 0, "MusicVideoCount": 0,
            "BoxSetCount": counts.get("boxset", 0), "BookCount": 0,
            "ItemCount": sum(
                n for t, n in counts.items() if t not in ("person", "boxset")),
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
                    "movies", "tvshows", "homevideos") else "",
                "ItemId": library_view_id(lid),
                "Id": library_view_id(lid),
                "Guid": library_view_id(lid),
                "LibraryOptions": {
                    "EnableRealtimeMonitor": False,
                    "EnableChapterImageExtraction": False,
                    "ExtractChapterImagesDuringLibraryScan": False,
                    "EnableInternetProviders": lib_type != "homevideos",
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
        limit = _capped_limit(query, 12)
        # 一次取全部续播组（内部本就全量分组后切片），
        # 总数与分页同源，避免旧路径同查询跑两遍
        resumable = db().ms_resume(
            int(user_id), limit=10000, start=0, grouped=True)
        total = len(resumable)
        items = resumable[start:start + limit]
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
        limit = _capped_limit(query, 16)
        library_id = parse_library_view_id(_q(query, "ParentId"))
        types, _folder = parse_types(query)
        items, _total, version_map = db().ms_query_items_grouped(
            library_id=library_id, recursive=True,
            types=types or ("movie", "series", "episode", "video"),
            sort="DateCreated", sort_order="Descending",
            start=0, limit=limit, user_id=int(user_id))
        token = extract_token(request)
        fragments = _list_fragments(
            items, int(user_id), token, version_map=version_map)
        return Response(
            content=b"[" + b",".join(fragments) + b"]",
            media_type="application/json")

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
            return library_dto(library, server_id(),
                               cover_tag=_library_cover_tag(library_id))
        item = get_item_or_404(item_id, user_id=int(user_id))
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

        # 多版本：已看写主条目（传组内任一 id 均落主条目）
        item = _primary_item(item, int(user_id))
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
        # 多版本：取消已看清全组（任一版本残留已看都会让组显示已看）
        group = _version_group(int(item["id"]), int(user_id), row=item)
        item = group[0] if group else item
        state = None
        for member in group or [item]:
            state = db().ms_upsert_playstate(
                int(user_id), int(member["id"]), position_ticks=0,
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
        item = _primary_item(item, int(user_id))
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
        group = _version_group(int(item["id"]), int(user_id), row=item)
        item = group[0] if group else item
        state = None
        for member in group or [item]:
            state = db().ms_upsert_playstate(
                int(user_id), int(member["id"]), favorite=False)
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
            return library_dto(library, server_id(),
                               cover_tag=_library_cover_tag(library_id))
        item = get_item_or_404(item_id, user_id=int(user["id"]))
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
        limit = _capped_limit(query, 100, zero_means_all=True)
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
        limit = _capped_limit(query, 12)
        uid = int((target or user)["id"])
        items = db().ms_next_up(uid, limit=limit, grouped=True)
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
        # 同季号重复季行（导入与扫描两条路径）只返回一行，
        # 优先有单集子项者，避免播放器选中空季
        seasons = _dedupe_season_rows(seasons, uid)
        return items_response(
            seasons, len(seasons), 0, uid, extract_token(request),
            include_people=True)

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
        limit = _capped_limit(
            query, _MAX_EPISODES_LIMIT, hard=_MAX_EPISODES_LIMIT,
            zero_means_all=True)
        # 播放器单集页由此列表构建：Fields 含 People 或缺省时都带
        # 演职员（单集继承所属剧集）
        include_people = True  # 单集列表恒带演职员（继承剧集）
        season_raw = _q(query, "SeasonId")
        items: list[dict] | None = None
        total = 0
        version_map: dict[int, list[dict]] = {}
        if season_raw and season_raw.isdigit():
            season_row = get_item_or_404(season_raw)
            if season_row is not None and str(
                    season_row.get("type")) == "season" and int(
                    season_row.get("parent_id") or 0) == int(series["id"]):
                # SeasonId 传任一重复季行都合并同季号全部季行的单集
                merged = _merged_season_children(season_row, uid)
                if merged is not None:
                    episodes = [
                        e for e in merged
                        if str(e.get("type")) == "episode"]
                    # 双源同集多版本分组（计数按组，分组后分页）
                    episodes, version_map = db().ms_group_item_rows(
                        episodes, user_id=uid)
                    episodes.sort(key=lambda e: (
                        int(e.get("season_no") or e.get("season_no_fb")
                            or 0),
                        int(e.get("episode_no") or 0), int(e["id"])))
                    total = len(episodes)
                    items = episodes[start:start + limit]
            if items is None:
                items, total, version_map = db().ms_query_items_grouped(
                    parent_id=int(season_raw), types=["episode"],
                    sort="SortName", start=start, limit=limit, user_id=uid)
        else:
            items, total, version_map = db().ms_query_items_grouped(
                parent_id=int(series["id"]), recursive=True,
                types=["episode"], sort="SortName",
                start=start, limit=limit, user_id=uid)
        items.sort(key=lambda e: (
            int(e.get("season_no") or e.get("season_no_fb") or 0),
            int(e.get("episode_no") or 0)))
        return items_response(items, total, start, uid,
                              extract_token(request),
                              include_people=include_people,
                              include_media_streams=True,
                              version_map=version_map)

    # -- Images --------------------------------------------------------------
    def serve_image(request: Request, item_id: str, image_type: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        library_id = parse_library_view_id(item_id)
        if library_id is not None:
            # 库封面（蒙太奇）：Primary/Backdrop 同图，ETag 沿用条目图逻辑
            if image_type.lower() not in ("primary", "backdrop"):
                return _error(404, "image_not_found", "无此图片")
            path = runtime.library_image_file(library_id)
            if path is None:
                return _error(404, "image_not_found", "无此图片")
            etag = f'"{path.stat().st_mtime_ns:x}-{path.stat().st_size:x}"'
            if request.headers.get("if-none-match") == etag:
                return Response(status_code=304)
            return FileResponse(
                path, media_type=image_media_type(path),
                headers={"Cache-Control": "public, max-age=604800",
                         "ETag": etag})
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
    def get_playable_item(
            item_id: str, user_id: int | None = None) -> dict | None:
        """播放快路径单查：完整行一次 PK 查询（起播时延敏感）。

        返回完整行供 _version_group 复用（row 参数），避免
        版本分组再查一遍完整行。
        """
        text = str(item_id or "").strip()
        if not text.isdigit():
            return None
        return db().ms_get_item_full(int(text), user_id=user_id)

    async def playback_info(request: Request, item_id: str) -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        item = get_playable_item(item_id, int(user["id"]))
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        if str(item.get("type")) not in _PLAYABLE:
            return _error(400, "not_playable", "该条目不可播放")
        # 多版本：传组内任一 id 返回全部 MediaSources（主版本在前）
        group = _version_group(int(item["id"]), int(user["id"]), row=item)
        members = group or [item]
        primary = members[0]
        # 时长/媒体流探测与直链预解析均为后台任务，不阻塞本次返回：
        # 无缓存时先返回已有值（文件名兜底流），探测完成后下次带上。
        runtime.maybe_probe(primary)
        probe = getattr(runtime, "maybe_probe_media_streams", None)
        media_map = db().ms_get_media_streams_batch(
            [int(m["id"]) for m in members])
        if callable(probe):
            for member in members:
                probe(member, media_map.get(int(member["id"])))
        runtime.prefetch_playback(
            primary, request.headers.get("user-agent", ""))
        token = extract_token(request)
        if len(members) > 1:
            payload = _versions_payload(members, media_map=media_map)
            sources = [
                media_source(
                    entry["item"], token, entry["subtitles"],
                    entry["media_info"], name=entry["name"],
                    url_item_id=str(primary["id"]),
                    source_id=str(entry["item"]["id"]))
                for entry in payload]
        else:
            subtitles = db().ms_list_subtitles(int(primary["id"]))
            sources = [media_source(
                primary, token, subtitles,
                media_map.get(int(primary["id"])))]
        return {
            "MediaSources": sources,
            "PlaySessionId": uuid.uuid4().hex,
        }

    @router.post("/Items/{item_id}/PlaybackInfo")
    async def playback_info_post(request: Request, item_id: str) -> Any:
        return await playback_info(request, item_id)

    @router.get("/Items/{item_id}/PlaybackInfo")
    async def playback_info_get(request: Request, item_id: str) -> Any:
        return await playback_info(request, item_id)

    async def stream_item(
            request: Request, item_id: str,
            media_source_id: str = "") -> Any:
        user = require_user(request)
        if isinstance(user, JSONResponse):
            return user
        item = get_playable_item(item_id, int(user["id"]))
        if item is None:
            return _error(404, "item_not_found", "条目不存在")
        # 多版本：MediaSourceId（路径段或查询参数）优先解析该版本行，
        # 不传用主版本；传组外 id 视为不存在
        query = _query(request)
        source_raw = (
            media_source_id or _q(query, "MediaSourceId")
            or _q(query, "mediasourceid"))
        target = item
        if source_raw:
            if not str(source_raw).isdigit():
                return _error(404, "item_not_found", "媒体源不存在")
            group = _version_group(int(item["id"]), int(user["id"]), row=item)
            member = next(
                (m for m in group
                 if int(m["id"]) == int(source_raw)), None)
            if member is None:
                if int(source_raw) == int(item["id"]):
                    member = item
                else:
                    return _error(404, "item_not_found", "媒体源不存在")
            target = member
        elif str(item.get("type")) in _PLAYABLE:
            group = _version_group(int(item["id"]), int(user["id"]), row=item)
            if group:
                target = group[0]
        started = time.monotonic()
        decision = await runtime.resolve_stream(
            target, request.headers.get("user-agent", ""))
        duration_ms = int((time.monotonic() - started) * 1000)
        if decision.kind == "file":
            _record_play(request, target, user, "proxy", duration_ms,
                         decision)
            return FileResponse(decision.path)
        if decision.kind == "redirect":
            _record_play(request, target, user, "redirect", duration_ms,
                         decision)
            # 起播即重置下一集预取窗口（不依赖客户端先调 PlaybackInfo；
            # 本集已在播，只预取下一集并续命短 TTL 链）
            runtime.prefetch_playback(
                target, request.headers.get("user-agent", ""),
                include_current=False)
            return RedirectResponse(
                decision.url, status_code=302,
                headers={"Cache-Control": "no-store"})
        _record_play(
            request, target, user,
            "failed" if int(decision.status or 502) == 502 else "error",
            duration_ms, decision)
        return _error(
            decision.status or 502, "stream_unavailable",
            decision.error or "播放源不可用")

    @router.get("/Videos/{item_id}/{media_source_id}/stream.{ext}")
    async def video_stream_source_ext(
        request: Request, item_id: str, media_source_id: str, ext: str
    ) -> Any:
        return await stream_item(request, item_id, media_source_id)

    @router.get("/Videos/{item_id}/{media_source_id}/stream")
    async def video_stream_source(
        request: Request, item_id: str, media_source_id: str
    ) -> Any:
        return await stream_item(request, item_id, media_source_id)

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
        # 多版本：第二段为版本行 id；主版本字幕合并组内全部，
        # 副版本只看自身字幕（与 DTO DeliveryUrl 同口径）
        source_item = item
        subtitles = None
        if str(media_source_id).isdigit():
            group = _version_group(int(item["id"]), int(user["id"]), row=item)
            member = next(
                (m for m in group
                 if int(m["id"]) == int(media_source_id)), None)
            if member is not None:
                source_item = member
                if group and int(member["id"]) == int(group[0]["id"]):
                    subtitles = _merged_subtitles(
                        [int(m["id"]) for m in group])
        if subtitles is None:
            subtitles = db().ms_list_subtitles(int(source_item["id"]))
        try:
            stream_index = int(index)
        except ValueError:
            return _error(404, "subtitle_not_found", "字幕不存在")
        media_info = db().ms_get_media_streams(int(source_item["id"]))
        sub = subtitle_for_stream_index(
            source_item, subtitles, media_info, stream_index)
        if sub is None:
            return _error(404, "subtitle_not_found", "字幕不存在")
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
        """全库增量扫描（异步执行，立即 204；外部系统通知入口）。"""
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
        """刷新单条目/媒体库：lib-{n} 扫该库，条目局部扫其子树。"""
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
            # 单条目刷新走局部子树扫描（不扫整库）；旧运行时
            # 无 scan_item 时回落整库扫描。
            scan_item = getattr(runtime, "scan_item", None)
            if callable(scan_item):
                await scan_item(int(item["id"]), source="notify")
            else:
                await runtime.request_scan(
                    int(item_library), source="notify")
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
        limit = _capped_limit(query, 20)
        if not term:
            return {"SearchHints": [], "TotalRecordCount": 0}
        uid = int((target or user)["id"])
        items, total, _vm = db().ms_query_items_grouped(
            recursive=True,
            types=["movie", "series", "episode", "person", "folder",
                   "video"],
            search=term, limit=limit, user_id=uid)
        hints = []
        for item in items:
            hint: dict[str, Any] = {
                "ItemId": str(int(item["id"])),
                "Name": str(item.get("name") or ""),
                "Type": {
                    "movie": "Movie", "series": "Series",
                    "episode": "Episode", "person": "Person",
                    "folder": "Folder", "video": "Video",
                }.get(str(item.get("type")), "Movie"),
                "MediaType": (
                    "" if str(item.get("type")) in ("person", "folder")
                    else "Video"),
                "IsFolder": str(item.get("type")) in ("series", "folder"),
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
    def _media_web_url(request: Request) -> str:
        from .runtime import sget

        value = sget(getattr(runtime, "settings", None),
                     "media_web_url", "").strip()
        if value:
            return value
        # 未配置时按请求 Host 推导：同主机名、管理端默认端口。
        # 带显式端口（直连媒体端口）→ 换管理端端口；无端口（反代
        # 80/443）→ 同源 /media。无 Host 时退回相对路径。
        host = request.url.hostname or ""
        if not host:
            return "/media"
        if ":" in host:  # IPv6 字面量
            host = f"[{host}]"
        scheme = request.url.scheme or "http"
        if request.url.port:
            return f"{scheme}://{host}:{_ADMIN_PORT}/media"
        return f"{scheme}://{host}/media"

    def _landing_html(request: Request) -> str:
        import html as _html

        name = _html.escape(runtime.server_name())
        web_url = _html.escape(_media_web_url(request), quote=True)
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
  <p>网页端媒体库在管理端打开：</p>
  <a class="btn" href="{web_url}">打开媒体库</a>
</div>
</body>
</html>"""

    @app.get("/", response_class=HTMLResponse, include_in_schema=False)
    @app.get("/web", response_class=HTMLResponse, include_in_schema=False)
    @app.get("/web/", response_class=HTMLResponse, include_in_schema=False)
    @app.get("/web/index.html", response_class=HTMLResponse,
             include_in_schema=False)
    async def landing(request: Request) -> HTMLResponse:
        return HTMLResponse(_landing_html(request))

    app.include_router(router)
    app.include_router(router, prefix="/emby")
    return app
