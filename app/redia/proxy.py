"""反代核心：多后端监听、HTTP 流式透传、WebSocket 透传、播放直链拦截。

每个启用的服务器条目一个监听端口（uvicorn 实例），与管理页 8120 分离。
Emby 条目在流请求（/Videos/{id}/stream[.ext]、/Audio/{id}/stream[.ext]、
/Items/{id}/Download，含 /emby 前缀变体）上做直链拦截：302 跳转云盘
直链，失败按开关回退代理转发并 TG 通知；其余请求一律透传
（方法/头/体、Range、流式响应、WebSocket）。

后端不可达时返回 502 错误页（HTML 或 JSON，按 Accept 协商），
不把连接细节泄漏给客户端。
"""

from __future__ import annotations

import asyncio
import logging
import re
import time
from dataclasses import dataclass
from typing import Any, Awaitable, Callable

import httpx
import uvicorn
import websockets
from starlette.applications import Starlette
from starlette.requests import Request
from starlette.responses import HTMLResponse, JSONResponse, RedirectResponse, StreamingResponse
from starlette.routing import Route, WebSocketRoute
from starlette.websockets import WebSocket, WebSocketDisconnect

from ..db import Database
from ..notify import tg_event_enabled
from .playback import PlaybackResolver

logger = logging.getLogger("mymedia.redia.proxy")

HOP_BY_HOP = {
    "connection", "keep-alive", "proxy-authenticate", "proxy-authorization",
    "te", "trailer", "trailers", "transfer-encoding", "upgrade",
    "host", "content-length",
}

_STREAM_RE = re.compile(
    r"^/(?:emby/)?(?:Videos|Audio)/([^/]+)/stream(?:\.[A-Za-z0-9]+)?$"
)
_DOWNLOAD_RE = re.compile(r"^/(?:emby/)?Items/([^/]+)/Download$")


def match_stream_item(path: str) -> str | None:
    """路径命中 Emby 流/下载端点时返回条目 id，否则 None。"""
    match = _STREAM_RE.match(path or "") or _DOWNLOAD_RE.match(path or "")
    return match.group(1) if match else None


def _filter_headers(headers: Any) -> dict[str, str]:
    return {k: v for k, v in headers.items() if k.lower() not in HOP_BY_HOP}


@dataclass
class ProxyContext:
    db: Database
    settings: Any
    resolver: PlaybackResolver
    http_client_factory: Callable[[], httpx.AsyncClient] | None = None
    tg_notify: Callable[[str], Awaitable[bool]] | None = None
    license_manager: Any = None

    def license_allows_proxy(self) -> bool:
        """授权门控：proxy 功能位未开通时反代整体返回 403。"""
        manager = self.license_manager
        return manager is None or manager.feature_allowed("proxy")

    def acquire_client(self) -> tuple[httpx.AsyncClient, bool]:
        """取上游客户端 → (client, owned)。owned=True 时用完须关闭。

        生产路径走 http_pool 共享连接池（流式透传复用连接，不逐请求
        建连）；注入 http_client_factory（测试）时按工厂新建并由调用方关闭。
        """
        if self.http_client_factory is not None:
            return self.http_client_factory(), True
        from ..http_pool import get_shared_client

        client = get_shared_client(
            "redia-proxy",
            timeout=httpx.Timeout(connect=10.0, read=None, write=60.0, pool=10.0),
            follow_redirects=False, trust_env=False,
            limits=httpx.Limits(max_connections=20, max_keepalive_connections=10,
                                keepalive_expiry=30.0),
        )
        return client, False

    def new_client(self) -> httpx.AsyncClient:
        return self.acquire_client()[0]


def _error_response(server: dict, request: Request, detail: str = "") -> Any:
    name = str(server.get("name") or "后端")
    accept = request.headers.get("accept", "")
    if "text/html" in accept:
        body = (
            "<!doctype html><html lang='zh-CN'><head><meta charset='utf-8'>"
            f"<title>后端不可达</title></head><body>"
            f"<h1>后端不可达</h1><p>「{name}」暂时无法连接，请稍后重试。</p>"
            "</body></html>"
        )
        return HTMLResponse(body, status_code=502)
    return JSONResponse(
        {"error": "backend_unreachable", "server": name,
         "message": f"「{name}」暂时无法连接，请稍后重试。"},
        status_code=502,
    )


def _client_label(request: Request) -> str:
    label = request.headers.get("x-emby-client") or request.headers.get("user-agent") or ""
    return label[:200]


def _request_token(request: Request) -> str:
    token = request.query_params.get("api_key") or ""
    if not token:
        token = request.headers.get("x-emby-token") or ""
    if not token:
        auth = request.headers.get("authorization") or ""
        if "Token=" in auth:
            token = auth.split("Token=", 1)[1].strip().strip('"')
    return token


def make_proxy_app(server: dict, ctx: ProxyContext) -> Starlette:
    backend = str(server.get("backend_url") or "").strip().rstrip("/")
    is_emby = str(server.get("kind") or "") == "emby"
    direct_enabled = bool(server.get("direct_enabled", 1))
    fallback_proxy = bool(server.get("fallback_proxy", 1))

    def _record(item_id: str, decision: Any, result: str, request: Request,
                user_name: str, duration_ms: int, error: str = "") -> None:
        try:
            ctx.db.add_redia_play_record(
                server_id=server.get("id"),
                item_id=item_id,
                item_name=getattr(decision, "item_name", "") if decision else "",
                user_name=user_name,
                client=_client_label(request),
                result=result,
                drive=getattr(decision, "drive", "") if decision else "",
                cloud_path=getattr(decision, "cloud_path", "") if decision else "",
                duration_ms=duration_ms,
                error=error or (getattr(decision, "error", "") if decision else ""),
                prefetch_hit=1 if (decision and getattr(decision, "prefetch_hit", False)) else 0,
            )
        except Exception:
            logger.exception("播放记录落库失败")

    async def _notify(text: str) -> None:
        if ctx.tg_notify is None:
            return
        try:
            await ctx.tg_notify(text)
        except Exception:
            logger.exception("TG 通知失败")

    def _schedule_prefetch(item_id: str, request: Request) -> None:
        """播放成功后后台预热下一集（失败静默，不影响当前播放）。"""
        prefetch = getattr(ctx.resolver, "prefetch_next", None)
        if not callable(prefetch) or not item_id:
            return
        ua = request.headers.get("user-agent", "")

        async def _run() -> None:
            try:
                await prefetch(server, item_id, ua)
            except Exception:
                logger.debug("播放预热失败（已静默）", exc_info=True)

        try:
            asyncio.ensure_future(_run())
        except Exception:
            pass

    async def _forward(request: Request, item_id: str = "") -> Any:
        url = f"{backend}{request.url.path}"
        if request.url.query:
            url = f"{url}?{request.url.query}"
        headers = _filter_headers(request.headers)
        client_host = request.client.host if request.client else ""
        forwarded_for = request.headers.get("x-forwarded-for", "")
        headers["X-Forwarded-For"] = (
            f"{forwarded_for}, {client_host}".strip(", ") if client_host else forwarded_for
        )
        headers["X-Forwarded-Host"] = request.headers.get("host", "")
        headers["X-Forwarded-Proto"] = request.url.scheme or "http"
        client, owned = ctx.acquire_client()
        try:
            req = client.build_request(
                request.method, url, headers=headers, content=request.stream())
            resp = await client.send(req, stream=True)
        except (httpx.ConnectError, httpx.TimeoutException, httpx.HTTPError):
            if owned:
                await client.aclose()
            return _error_response(server, request)
        # 代理播放成功（上游 2xx/206）：后台预热下一集
        if item_id and 200 <= resp.status_code < 300:
            _schedule_prefetch(item_id, request)
        response_headers = _filter_headers(resp.headers)

        async def _body():
            try:
                async for chunk in resp.aiter_bytes():
                    yield chunk
            finally:
                await resp.aclose()
                if owned:
                    await client.aclose()

        return StreamingResponse(_body(), status_code=resp.status_code,
                                 headers=response_headers)

    async def http_handler(request: Request) -> Any:
        if not ctx.license_allows_proxy():
            accept = request.headers.get("accept", "")
            if "text/html" in accept:
                return HTMLResponse(
                    "<!doctype html><html lang='zh-CN'><head><meta charset='utf-8'>"
                    "<title>Tesee 未激活</title></head><body>"
                    "<h1>Tesee 尚未激活</h1><p>播放反代需要有效授权，"
                    "请在 Tesee 管理页完成授权激活后重试。</p></body></html>",
                    status_code=403)
            return JSONResponse(
                {"error": "license_required",
                 "message": "Tesee 尚未激活或授权已过期，播放反代已锁定"},
                status_code=403)
        item_id = match_stream_item(request.url.path) if is_emby else None
        if item_id is None or not direct_enabled:
            return await _forward(request)
        started = time.monotonic()
        user_name = ""
        token = _request_token(request)
        if token:
            try:
                user_name = await ctx.resolver.resolve_user(server, token)
            except Exception:
                user_name = ""
        media_source_id = request.query_params.get("MediaSourceId", "")
        decision = await ctx.resolver.resolve(
            server, item_id, media_source_id, request.headers.get("user-agent", ""))
        duration_ms = int((time.monotonic() - started) * 1000)
        if decision.action == "redirect":
            _record(item_id, decision, "redirect", request, user_name, duration_ms)
            _schedule_prefetch(item_id, request)
            return RedirectResponse(decision.url, status_code=302,
                                    headers={"Cache-Control": "no-store"})
        if decision.action == "failed":
            _record(item_id, decision, "failed", request, user_name, duration_ms)
            if tg_event_enabled(ctx.settings, "fail_302"):
                asyncio.ensure_future(_notify(
                    f"Tesee 直链失败：{decision.item_name or item_id}"
                    f"（{decision.drive} {decision.cloud_path}）{decision.error}，"
                    "已回退代理转发" if fallback_proxy else
                    f"Tesee 直链失败：{decision.item_name or item_id}"
                    f"（{decision.drive} {decision.cloud_path}）{decision.error}"))
            if fallback_proxy:
                return await _forward(request, item_id=item_id)
            return _error_response(server, request, decision.error)
        _record(item_id, decision, "proxy", request, user_name, duration_ms)
        return await _forward(request, item_id=item_id)

    async def ws_handler(websocket: WebSocket) -> None:
        if not ctx.license_allows_proxy():
            await websocket.close(code=4403)
            return
        await websocket.accept()
        ws_base = backend.replace("https://", "wss://").replace("http://", "ws://")
        url = f"{ws_base}{websocket.url.path}"
        if websocket.url.query:
            url = f"{url}?{websocket.url.query}"
        headers = _filter_headers(websocket.headers)
        headers.pop("sec-websocket-key", None)
        headers.pop("sec-websocket-version", None)
        headers.pop("sec-websocket-extensions", None)
        try:
            upstream = await websockets.connect(url, additional_headers=headers)
        except Exception:
            await websocket.close(code=1011)
            return

        async def _to_upstream() -> None:
            try:
                while True:
                    message = await websocket.receive()
                    if message["type"] == "websocket.disconnect":
                        break
                    if message.get("text") is not None:
                        await upstream.send(message["text"])
                    elif message.get("bytes") is not None:
                        await upstream.send(message["bytes"])
            except WebSocketDisconnect:
                pass
            finally:
                await upstream.close()

        async def _to_client() -> None:
            try:
                async for message in upstream:
                    if isinstance(message, str):
                        await websocket.send_text(message)
                    else:
                        await websocket.send_bytes(message)
            except Exception:
                pass
            finally:
                try:
                    await websocket.close()
                except Exception:
                    pass

        await asyncio.gather(_to_upstream(), _to_client(), return_exceptions=True)

    return Starlette(routes=[
        WebSocketRoute("/{path:path}", ws_handler),
        Route("/{path:path}", http_handler,
              methods=["GET", "POST", "PUT", "PATCH", "DELETE", "HEAD", "OPTIONS"]),
    ])


class ProxyManager:
    """管理各服务器条目的监听实例（uvicorn Server 任务）。"""

    def __init__(self, ctx: ProxyContext, host: str = "0.0.0.0") -> None:
        self.ctx = ctx
        self.host = host
        self._servers: dict[int, uvicorn.Server] = {}
        self._tasks: dict[int, asyncio.Task] = {}
        self.status: dict[int, str] = {}

    async def start_server(self, server: dict) -> bool:
        server_id = int(server.get("id") or 0)
        port = int(server.get("listen_port") or 0)
        if not server_id or port <= 0:
            self.status[server_id] = "端口未配置"
            return False
        await self.stop_server(server_id)
        app = make_proxy_app(server, self.ctx)
        config = uvicorn.Config(app, host=self.host, port=port, log_level="warning",
                                access_log=False)
        uv_server = uvicorn.Server(config)
        self._servers[server_id] = uv_server
        self._tasks[server_id] = asyncio.ensure_future(uv_server.serve())
        # 等监听真正起来（或失败）再报状态
        for _ in range(50):
            if uv_server.started:
                break
            if self._tasks[server_id].done():
                break
            await asyncio.sleep(0.1)
        if uv_server.started:
            self.status[server_id] = f"监听 {port}"
            logger.info("反代「%s」已监听 %s", server.get("name"), port)
            return True
        self.status[server_id] = f"端口 {port} 启动失败（可能被占用）"
        logger.warning("反代「%s」端口 %s 启动失败", server.get("name"), port)
        return False

    async def stop_server(self, server_id: int) -> None:
        uv_server = self._servers.pop(int(server_id), None)
        task = self._tasks.pop(int(server_id), None)
        if uv_server is not None:
            uv_server.should_exit = True
        if task is not None:
            try:
                await asyncio.wait_for(task, timeout=5)
            except Exception:
                task.cancel()
        self.status.pop(int(server_id), None)

    async def start_all(self) -> None:
        started_names: list[str] = []
        for server in self.ctx.db.list_redia_servers():
            if not server.get("enabled"):
                continue
            if await self.start_server(server):
                started_names.append(
                    f"{server.get('name')}(:{server.get('listen_port')})")
        if started_names and self.ctx.tg_notify is not None \
                and tg_event_enabled(self.ctx.settings, "proxy_start"):
            asyncio.ensure_future(self.ctx.tg_notify(
                "Tesee 反代已启动：" + "、".join(started_names)))

    async def stop_all(self) -> None:
        for server_id in list(self._servers.keys()):
            await self.stop_server(server_id)

    async def restart_server(self, server_id: int) -> bool:
        server = self.ctx.db.get_redia_server(int(server_id))
        if server is None:
            await self.stop_server(int(server_id))
            return False
        if not server.get("enabled"):
            await self.stop_server(int(server_id))
            self.status[int(server_id)] = "已停用"
            return False
        return await self.start_server(server)
