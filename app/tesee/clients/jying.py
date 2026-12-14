"""聚影（jying.top）客户端：登录、搜索、解锁、签到、积分。

接口依据：research-jying.md（alist-tvbox 聚影源的接口事实，自行实现）。

要点：
- 鉴权头 ``X-App-User-Token``；服务端经响应头 ``x-refreshed-token`` 轮换，
  每次响应都捕获并持久化。
- 响应与 HTTP 状态码解耦：以 body 的 ``status`` 字段判错；
  ``status="error"`` 且 message 含登录失效词时自动重登一次后重试。
- 登录失败冷却 600 秒，避免反复撞登录接口。
- 搜索间隔 >=3 秒（RateLimiter）；单次搜索解锁预算 12 条由调用方控制，
  本模块暴露 :data:`MAX_UNLOCKS_PER_SEARCH` 并对解锁结果做 10 分钟缓存。
- 凭据只经 SettingsStore 加密存取，永不打印、永不进错误消息。
"""

from __future__ import annotations

import json
import re
import time
from typing import Any
from urllib.parse import parse_qsl, urlencode, urlsplit, urlunsplit

import httpx
from functools import partial
from ...settings_util import first_value as _first, get_field as _cand_get, sget as _sget
from ...settings_util import sget_float as _sget_float, sset as _sset, to_int
from ..errors import client_error

from ..errors import ClientError


from .common import (  # type: ignore
        AccountStatus,
        RateLimiter,
        ResourceCandidate,
        UnlockResult,
        parse_size_to_bytes,
        resolution_rank,
    )


PROVIDER = "jying"
MAX_UNLOCKS_PER_SEARCH = 12
LOGIN_COOLDOWN_SEC = 600
UNLOCK_CACHE_TTL_SEC = 600
_AUTH_HINTS = ("未登录", "登录已失效", "请先登录", "重新登录", "登录失效",
               "登录已过期", "用户名或密码错误", "账号或密码错误")
_DESKTOP_UA = (
    "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 "
    "(KHTML, like Gecko) Chrome/126.0.0.0 Safari/537.36"
)


_err = partial(client_error, provider=PROVIDER)


def _as_int(value: Any, default: int = 0) -> int:
    return to_int(value, default)


def guess_pan_type(target: str, resource_type: str = "") -> str:
    """由解锁后的链接（或资源类型）猜网盘类型：115/123/guangya/magnet/ed2k/…"""
    text = str(target or "")
    lowered = text.lower()
    if lowered.startswith("magnet:"):
        return "magnet"
    if lowered.startswith("ed2k://"):
        return "ed2k"
    host = ""
    try:
        host = (urlsplit(text).hostname or "").lower()
    except ValueError:
        host = ""
    if host == "115.com" or host.endswith(".115.com") or "115cdn" in host or "anxia" in host:
        return "115"
    if "guangyapan" in host:
        return "guangya"
    if re.search(r"123(pan|684|865|912|yun)", host):
        return "123"
    if "aliyun" in host or "alipan" in host:
        return "aliyun"
    if "baidu" in host:
        return "baidu"
    if "quark" in host:
        return "quark"
    if "xunlei" in host:
        return "xunlei"
    if "189.cn" in host:
        return "tianyi"
    rtype = str(resource_type or "").lower()
    if "magnet" in rtype:
        return "magnet"
    if "ed2k" in rtype:
        return "ed2k"
    if "115" in rtype:
        return "115"
    if "123" in rtype:
        return "123"
    if "guangya" in rtype or "光鸭" in str(resource_type or ""):
        return "guangya"
    return ""


def _fold_code(target: str, code: str, pan_type: str) -> str:
    """把提取码折进 URL：115 用 password=，其余 pwd=（磁力/ed2k 不折）。"""
    if not code or pan_type in ("magnet", "ed2k"):
        return target
    param = "password" if pan_type == "115" else "pwd"
    try:
        parts = urlsplit(target)
    except ValueError:
        return target
    pairs = [(k, v) for k, v in parse_qsl(parts.query, keep_blank_values=True)
             if k.lower() not in (param, "password", "pwd", "receive_code")]
    pairs.append((param, code))
    return urlunsplit((parts.scheme, parts.netloc, parts.path, urlencode(pairs), parts.fragment))


def _extract_res(text: str) -> str:
    rank = resolution_rank(text)
    return f"{rank}p" if rank else ""


def _extract_episodes(text: str) -> str:
    text = str(text or "")
    match = re.search(r"[Ss](\d{1,2})[Ee](\d{1,3})(?:\s*[-~至]\s*[Ee]?(\d{1,3}))?", text)
    if match:
        if match.group(3):
            return f"S{int(match.group(1)):02d}E{int(match.group(2)):02d}-E{int(match.group(3)):02d}"
        return f"S{int(match.group(1)):02d}E{int(match.group(2)):02d}"
    match = re.search(r"更新至\s*(\d{1,3})\s*集", text)
    if match:
        return f"更新至{match.group(1)}集"
    match = re.search(r"第\s*(\d{1,3})\s*集", text)
    if match:
        return f"第{match.group(1)}集"
    if "全集" in text or "完结" in text:
        return "全集"
    return ""


class JyingClient:
    """聚影客户端（异步）。

    Args:
        settings: SettingsStore 或等价对象（get/set/get_secret/set_secret）。
        client: 可注入的 httpx.AsyncClient（测试或共享连接池）。
        transport: 可注入的 httpx transport（离线测试用 MockTransport）。
    """

    MAX_UNLOCKS_PER_SEARCH = MAX_UNLOCKS_PER_SEARCH

    def __init__(self, settings: Any, client: httpx.AsyncClient | None = None,
                 transport: httpx.AsyncBaseTransport | None = None, timeout: float = 15.0) -> None:
        self.settings = settings
        self._own_client = client is None
        self.client = client or httpx.AsyncClient(timeout=httpx.Timeout(timeout), transport=transport,
                                                  follow_redirects=True, trust_env=False)
        self._search_limiter = RateLimiter(_sget_float(settings, "jying_search_interval_sec", 3.0))
        self._unlock_limiter = RateLimiter(_sget_float(settings, "jying_unlock_interval_sec", 0.3))
        self._unlock_cache: dict[str, tuple[float, UnlockResult]] = {}
        self._token: str = ""

    @property
    def host(self) -> str:
        """站点 host（每次读设置，设置页改域名后无需重启）。"""
        return (_sget(self.settings, "jying_host", "https://www.jying.top")
                or "https://www.jying.top").rstrip("/")

    async def aclose(self) -> None:
        if self._own_client:
            await self.client.aclose()

    async def __aenter__(self) -> "JyingClient":
        return self

    async def __aexit__(self, *exc: object) -> None:
        await self.aclose()

    # -- 设置/会话 ------------------------------------------------------
    def _load_token(self) -> str:
        if self._token:
            return self._token
        token = _sget(self.settings, "jying_token", "", secret=True)
        if not token:
            session_raw = _sget(self.settings, "jying_session", "", secret=True)
            if session_raw:
                try:
                    session = json.loads(session_raw)
                    token = str(session.get("token") or "")
                except (TypeError, ValueError):
                    token = ""
        self._token = token
        return token

    def _persist_token(self, token: str) -> None:
        if not token:
            return
        self._token = token
        _sset(self.settings, "jying_token", token, secret=True)
        session = {"token": token, "updated_at": int(time.time())}
        _sset(self.settings, "jying_session", json.dumps(session, ensure_ascii=False), secret=True)

    def _headers(self) -> dict[str, str]:
        headers = {
            "User-Agent": _DESKTOP_UA,
            "Accept": "application/json, text/plain, */*",
            "X-Requested-With": "XMLHttpRequest",
            "Origin": self.host,
            "Referer": f"{self.host}/",
        }
        token = self._load_token()
        if token:
            headers["X-App-User-Token"] = token
        return headers

    def _capture_refreshed_token(self, response: httpx.Response) -> None:
        refreshed = response.headers.get("x-refreshed-token") or response.headers.get("X-Refreshed-Token")
        if refreshed and refreshed != self._token:
            self._persist_token(refreshed)

    # -- HTTP 基础 --------------------------------------------------------
    async def _request(self, method: str, path: str, *, params: dict | None = None,
                       json_body: dict | None = None, retry_auth: bool = True) -> dict:
        url = f"{self.host}{path}"
        try:
            response = await self.client.request(method, url, params=params, json=json_body,
                                                 headers=self._headers())
        except httpx.TimeoutException:
            raise _err("network", "聚影请求超时")
        except httpx.HTTPError:
            raise _err("network", "聚影网络请求失败")
        self._capture_refreshed_token(response)
        if response.status_code == 429:
            raise _err("throttle", "聚影请求过于频繁（429）", status_code=429)
        if response.status_code >= 500:
            raise _err("network", f"聚影服务异常（HTTP {response.status_code}）",
                       status_code=response.status_code)
        try:
            body = response.json()
        except ValueError:
            # 非 JSON 多为 WAF/网关页：可重试，不判登录/链接失效；
            # 401 状态本身明确鉴权失败，才走重登。
            if response.status_code == 401 and retry_auth and path != "/api/app/login/":
                await self.login()
                return await self._request(method, path, params=params,
                                           json_body=json_body, retry_auth=False)
            if response.status_code == 401:
                raise _err("auth", "聚影登录已失效，请重新登录", status_code=401)
            raise _err("network", "聚影返回了非 JSON 响应（暂时无法确认）",
                       status_code=response.status_code)
        if not isinstance(body, dict):
            body = {"data": body}
        status = str(body.get("status") or "")
        message = str(_first(body, "message", "msg", "error", default="") or "")
        if status == "error" or (response.status_code >= 400 and status != "success"):
            if "频繁" in message:
                raise _err("throttle", "聚影资源访问过于频繁，请稍后再试",
                           status_code=response.status_code)
            # 只有 401 / 明确登录失效文案才重登；403 不重登不判失效。
            if any(hint in message for hint in _AUTH_HINTS) or response.status_code == 401:
                if retry_auth and path != "/api/app/login/":
                    await self.login()
                    return await self._request(method, path, params=params, json_body=json_body,
                                               retry_auth=False)
                raise _err("auth", "聚影登录已失效，请重新登录", status_code=response.status_code)
            if any(h in message for h in ("资源不存在", "资源已下架", "已删除",
                                          "链接已失效", "积分不足")):
                raise _err("invalid", f"聚影接口错误：{message or response.status_code}",
                           status_code=response.status_code)
            # 未知错误 / 403：非终态可重试，不默认判链接失效。
            raise _err("network", f"聚影接口错误（暂时无法确认）：{message or response.status_code}",
                       status_code=response.status_code)
        return body

    # -- 登录 -------------------------------------------------------------
    async def login(self) -> str:
        """账号密码登录，成功返回 token 并持久化；失败进入 600 秒冷却。"""
        now = time.time()
        cooldown_until = _sget_float(self.settings, "jying_login_cooldown_until", 0.0)
        if cooldown_until > now:
            remain = int(cooldown_until - now)
            raise _err("throttle", f"聚影登录冷却中（约 {remain} 秒后可重试）")
        username = _sget(self.settings, "jying_username", "")
        password = _sget(self.settings, "jying_password", "", secret=True)
        if not username or not password:
            raise _err("not_configured", "聚影账号密码尚未配置")
        try:
            body = await self._request("POST", "/api/app/login/",
                                       json_body={"username": username, "password": password},
                                       retry_auth=False)
        except ClientError as exc:
            _sset(self.settings, "jying_login_cooldown_until", str(int(now + LOGIN_COOLDOWN_SEC)))
            if exc.kind in ("invalid", "auth"):
                raise _err("auth", "聚影登录失败，请检查账号密码")
            raise
        token = str(_first(body, "token", default="") or _first(body.get("data") or {}, "token", default="") or "")
        if str(body.get("status") or "") != "success" or not token:
            _sset(self.settings, "jying_login_cooldown_until", str(int(now + LOGIN_COOLDOWN_SEC)))
            raise _err("auth", "聚影登录失败，请检查账号密码")
        _sset(self.settings, "jying_login_cooldown_until", "0")
        self._persist_token(token)
        return token

    # -- 搜索 -------------------------------------------------------------
    async def search(self, keyword: str, media_type: str = "") -> list[ResourceCandidate]:
        """按片名搜索，返回待解锁的资源候选（最多 3 个条目的资源详情）。"""
        keyword = str(keyword or "").strip()
        if not keyword:
            return []
        await self._search_limiter.acquire()
        body = await self._request("GET", "/api/app/movies/",
                                   params={"page": 1, "page_size": 30, "count": 1, "q": keyword})
        results = body.get("results") or _first(body.get("data") or {}, "results", default=None) or []
        if not isinstance(results, list):
            results = []
        items: list[dict] = []
        for item in results:
            if not isinstance(item, dict):
                continue
            if item.get("is_private") or item.get("is_adult"):
                continue
            count = item.get("resource_count")
            if count is not None and _as_int(count, 0) <= 0:
                continue
            item_type = str(_first(item, "media_type", "type", default="") or "").lower()
            if media_type and item_type and item_type != str(media_type).lower():
                continue
            items.append(item)
            if len(items) >= 3:
                break
        candidates: list[ResourceCandidate] = []
        for item in items:
            candidates.extend(await self._movie_resources(item, media_type))
        return candidates

    async def _movie_resources(self, item: dict, media_type: str = "") -> list[ResourceCandidate]:
        movie_id = str(_first(item, "id", "movie_id", default="") or "")
        if not movie_id:
            return []
        movie_title = str(_first(item, "title", "name", default="") or "")
        candidates: list[ResourceCandidate] = []
        page = 1
        while page <= 3:
            body = await self._request("GET", f"/api/app/movie/{movie_id}/resources/",
                                       params={"page": page, "page_size": 100})
            resources = body.get("resources") or _first(body.get("data") or {}, "resources", "list", default=None) or []
            if not isinstance(resources, list):
                resources = []
            for res in resources:
                if not isinstance(res, dict):
                    continue
                if res.get("link_exposed") is False:
                    continue
                rid = str(_first(res, "id", "resource_id", default="") or "")
                ticket = str(_first(res, "access_ticket", "ticket", default="") or "")
                if not rid:
                    continue
                title = str(_first(res, "title", "resource_description", "description", "name",
                                   default="") or movie_title)
                size_raw = _first(res, "file_size", "size", "size_text", default="")
                size_text = str(size_raw or "")
                resource_type = str(_first(res, "resource_type", "type", default="") or "")
                link_hint = str(_first(res, "link", "url", "target", default="") or "")
                points = _as_int(_first(res, "points", "cost", "price", "point", default=0), 0)
                candidates.append(ResourceCandidate(
                    source=PROVIDER,
                    slug=f"{movie_id}:{rid}",
                    title=title or movie_title,
                    media_type=str(media_type or _first(item, "media_type", "type", default="") or ""),
                    tmdb_id=str(_first(item, "tmdb_id", default="") or ""),
                    year=str(_first(item, "year", default="") or ""),
                    episode_range=_extract_episodes(title),
                    res=_extract_res(title),
                    size_bytes=parse_size_to_bytes(size_raw),
                    size_text=size_text,
                    uploader=str(_first(res, "uploader", "username", "user", default="") or ""),
                    pan_type=guess_pan_type(link_hint, resource_type),
                    points=points,
                    link="",
                    access_code="",
                    resource_id=rid,
                    ticket=ticket,
                    needs_unlock=True,
                    raw={"movie_id": movie_id, "movie_title": movie_title, "resource": res},
                ))
            has_more = body.get("has_more")
            if has_more is None:
                has_more = _first(body.get("data") or {}, "has_more", default=False)
            if not has_more or not resources:
                break
            page += 1
        return candidates

    # -- 解锁 -------------------------------------------------------------
    async def unlock(self, candidate: Any) -> UnlockResult:
        """解锁一条候选资源，返回折好提取码的分享链接（10 分钟缓存）。"""
        rid = str(_cand_get(candidate, "resource_id", "id", "rid") or "")
        ticket = str(_cand_get(candidate, "ticket", "access_ticket") or "")
        if not rid:
            raw = _cand_get(candidate, "raw") or {}
            if isinstance(raw, dict):
                res = raw.get("resource") or {}
                rid = str(res.get("id") or "")
                ticket = ticket or str(res.get("access_ticket") or "")
        if not rid:
            raise _err("invalid", "候选资源缺少 resource_id，无法解锁")
        cached = self._unlock_cache.get(rid)
        if cached and time.time() - cached[0] < UNLOCK_CACHE_TTL_SEC:
            return cached[1]
        await self._unlock_limiter.acquire()
        body = await self._request("POST", f"/api/app/resource/{rid}/access/",
                                   json_body={"access_ticket": ticket})
        data = body.get("data") if isinstance(body.get("data"), dict) else {}
        target = str(_first(body, "target", "link", "url", default="") or
                     _first(data, "target", "link", "url", default="") or "")
        code = str(_first(body, "access_code", "code", "password", default="") or
                   _first(data, "access_code", "code", "password", default="") or "")
        if not target:
            raise _err("network", "聚影解锁未返回链接（暂时无法确认）")
        resource_type = str(_cand_get(candidate, "resource_type") or "")
        pan_type = guess_pan_type(target, resource_type)
        link = _fold_code(target, code, pan_type)
        points_before = _first(body, "points_before", default=None)
        points_after = _first(body, "points_after", "points", "balance", default=None)
        result = UnlockResult(
            link=link,
            pan_type=pan_type,
            points_before=_as_int(points_before, 0) if points_before is not None else None,
            points_after=_as_int(points_after, 0) if points_after is not None else None,
            status="ok",
        )
        self._unlock_cache[rid] = (time.time(), result)
        return result

    # -- 签到 / 资料 --------------------------------------------------------
    async def checkin(self) -> dict:
        """每日签到 + 奖池抽奖（幂等）。返回 {points, message, total}。"""
        points = 0
        message = ""
        total: int | None = None
        try:
            body = await self._request("POST", "/api/app/checkin/do/", json_body={})
            message = str(_first(body, "message", "msg", default="") or "签到成功")
            points += _as_int(_first(body, "points", "point", "added_points", "reward",
                                     default=_first(body.get("data") or {}, "points", "point", default=0)), 0)
            total_raw = _first(body, "total", "total_points", "balance",
                               default=_first(body.get("data") or {}, "total", "total_points", "balance", default=None))
            if total_raw is not None:
                total = _as_int(total_raw, 0)
        except ClientError as exc:
            if "已签到" in exc.message or "已经签到" in exc.message or "重复签到" in exc.message:
                message = "今日已签到"
            else:
                raise
        # 奖池：可抽则抽一次（失败不影响签到结果）
        try:
            pool_body = await self._request("GET", "/api/app/checkin/bonus-pool/")
            pool = pool_body.get("pool") or _first(pool_body.get("data") or {}, "pool", default=None) or {}
            if isinstance(pool, dict) and pool.get("can_draw"):
                draw = await self._request("POST", "/api/app/checkin/bonus-pool/draw/",
                                           json_body={"pool_id": pool.get("id")})
                draw_points = _as_int(_first(draw, "points", "point", "reward",
                                             default=_first(draw.get("data") or {}, "points", "point", default=0)), 0)
                points += draw_points
                if draw_points:
                    message = f"{message}；奖池 +{draw_points} 积分" if message else f"奖池 +{draw_points} 积分"
                total_raw = _first(draw, "total", "total_points", "balance", default=None)
                if total_raw is not None:
                    total = _as_int(total_raw, 0)
        except ClientError:
            pass
        if total is None:
            try:
                profile = await self.profile()
                total_raw = _first(profile, "points", "total", "total_points", "balance", "score", default=None)
                if total_raw is not None:
                    total = _as_int(total_raw, 0)
            except ClientError:
                total = None
        return {"ok": True, "points": points, "message": message or "签到完成", "total": total}

    async def profile(self) -> dict:
        """当前用户信息（含积分，若站点返回）。"""
        body = await self._request("GET", "/api/app/profile/")
        user = body.get("user") or _first(body.get("data") or {}, "user", default=None) or body.get("data") or body
        if not isinstance(user, dict):
            user = {}
        out = dict(user)
        points = _first(out, "points", "total_points", "balance", "score", "point", default=None)
        if points is not None:
            out["points"] = _as_int(points, 0)
        return out

    async def status(self) -> AccountStatus:
        configured = bool(self._load_token() or
                          (_sget(self.settings, "jying_username", "") and
                           _sget(self.settings, "jying_password", "", secret=True)))
        if not configured:
            return AccountStatus(ok=False, configured=False, message="聚影未配置账号", needs_login=True)
        try:
            profile = await self.profile()
        except ClientError as exc:
            return AccountStatus(ok=False, configured=True, message=f"聚影状态异常：{exc.message}",
                                 needs_login=exc.kind == "auth", needs_manual=exc.kind == "manual")
        username = str(_first(profile, "username", "name", default="") or "")
        points = profile.get("points")
        message = "聚影已登录"
        if username:
            message += f"（{username}）"
        if points is not None:
            message += f"，积分 {points}"
        return AccountStatus(ok=True, configured=True, message=message)
