"""反代核心：透传/Range/流式/302/回退/错误页/记录/TG/WebSocket。"""

from __future__ import annotations

import asyncio
import threading

import httpx
import pytest
import websockets
from starlette.testclient import TestClient

from app.redia.cache import DirectUrlCache
from app.redia.playback import PlaybackResolver
from app.redia.proxy import ProxyContext, make_proxy_app, match_stream_item
from tests.redia_helpers import FakeDrive, FakeEmby
from tests.redia_helpers import db, emby_server, settings  # noqa: F401


def _backend_handler(request: httpx.Request) -> httpx.Response:
    if request.url.path == "/emby/System/Info":
        return httpx.Response(200, json={"ServerName": "MockEmby"},
                              headers={"X-Backend": "yes"})
    if request.url.path.startswith("/Videos/") or request.url.path.startswith("/emby/Videos/"):
        range_header = request.headers.get("range", "")
        if range_header:
            return httpx.Response(206, content=b"PARTIAL",
                                  headers={"Content-Range": "bytes 0-6/100",
                                           "Accept-Ranges": "bytes",
                                           "Content-Type": "video/x-matroska"})
        return httpx.Response(200, content=b"FULLBODY",
                              headers={"Content-Type": "video/x-matroska",
                                       "Accept-Ranges": "bytes"})
    if request.url.path == "/echo":
        return httpx.Response(200, json={
            "method": request.method,
            "x_forwarded_for": request.headers.get("x-forwarded-for", ""),
            "x_custom": request.headers.get("x-custom", ""),
            "body": request.content.decode(),
        })
    return httpx.Response(404, json={"error": "not found"})


def _make_ctx(db, settings, item, drives, tg_calls=None, backend_handler=_backend_handler):
    cache = DirectUrlCache(db, default_expire=1800)
    resolver = PlaybackResolver(settings, cache, drives=drives,
                                emby_client_factory=lambda server: FakeEmby(item))

    async def tg_notify(text):
        if tg_calls is not None:
            tg_calls.append(text)
        return True

    return ProxyContext(
        db=db, settings=settings, resolver=resolver,
        http_client_factory=lambda: httpx.AsyncClient(
            transport=httpx.MockTransport(backend_handler), follow_redirects=False),
        tg_notify=tg_notify,
    )


def _item(strm_path):
    return {"Name": "测试电影", "Path": strm_path,
            "MediaSources": [{"Id": "ms1", "Path": strm_path}]}


def test_match_stream_item():
    assert match_stream_item("/Videos/42/stream") == "42"
    assert match_stream_item("/Videos/42/stream.mkv") == "42"
    assert match_stream_item("/emby/Videos/42/stream.mp4") == "42"
    assert match_stream_item("/Audio/7/stream") == "7"
    assert match_stream_item("/Items/9/Download") == "9"
    assert match_stream_item("/Videos/42/master.m3u8") is None
    assert match_stream_item("/emby/System/Info") is None


def test_passthrough_headers_and_body(db, settings, emby_server):
    ctx = _make_ctx(db, settings, _item("/media/x.mkv"), {})
    client = TestClient(make_proxy_app(emby_server, ctx), raise_server_exceptions=False)
    resp = client.post("/echo", content="hello", headers={"X-Custom": "v1"})
    assert resp.status_code == 200
    data = resp.json()
    assert data["method"] == "POST"
    assert data["x_custom"] == "v1"
    assert data["body"] == "hello"
    assert data["x_forwarded_for"]


def test_range_passthrough(db, settings, emby_server):
    ctx = _make_ctx(db, settings, _item("/media/local.mkv"), {})
    client = TestClient(make_proxy_app(emby_server, ctx), raise_server_exceptions=False)
    resp = client.get("/Videos/42/stream.mkv", headers={"Range": "bytes=0-6"})
    assert resp.status_code == 206
    assert resp.content == b"PARTIAL"
    assert resp.headers["content-range"] == "bytes 0-6/100"
    records = db.list_redia_play_records()
    assert records and records[0]["result"] == "proxy"


def test_stream_redirect_302_and_record(db, settings, emby_server, tmp_path):
    strm = tmp_path / "x.strm"
    strm.write_text("/CloudNAS/115open/媒体/x.mkv", encoding="utf-8")
    drive = FakeDrive(files={"媒体/x.mkv": "https://cdn115.example/x.mkv?t=9999999999"})
    ctx = _make_ctx(db, settings, _item(str(strm)), {"115": drive})
    client = TestClient(make_proxy_app(emby_server, ctx), raise_server_exceptions=False)
    resp = client.get("/Videos/42/stream.mkv?api_key=user-token",
                      headers={"User-Agent": "PlayerUA/1.0"}, follow_redirects=False)
    assert resp.status_code == 302
    assert resp.headers["location"] == "https://cdn115.example/x.mkv?t=9999999999"
    records = db.list_redia_play_records()
    assert records[0]["result"] == "redirect"
    assert records[0]["user_name"] == "tester"
    assert records[0]["drive"] == "115"


def test_direct_failure_falls_back_and_notifies(db, settings, emby_server, tmp_path):
    strm = tmp_path / "x.strm"
    strm.write_text("/CloudNAS/光鸭云盘/media/x.mkv", encoding="utf-8")
    drive = FakeDrive(name="guangya", fail=True)
    tg_calls: list[str] = []
    ctx = _make_ctx(db, settings, _item(str(strm)), {"guangya": drive}, tg_calls=tg_calls)
    client = TestClient(make_proxy_app(emby_server, ctx), raise_server_exceptions=False)
    resp = client.get("/Videos/42/stream.mkv", follow_redirects=False)
    assert resp.status_code == 200
    assert resp.content == b"FULLBODY"
    records = db.list_redia_play_records()
    assert records[0]["result"] == "failed"
    assert tg_calls and "直链失败" in tg_calls[0]


def test_direct_failure_no_fallback_returns_502(db, settings, emby_server, tmp_path):
    strm = tmp_path / "x.strm"
    strm.write_text("/CloudNAS/115open/媒体/x.mkv", encoding="utf-8")
    server = dict(emby_server, fallback_proxy=0)
    ctx = _make_ctx(db, settings, _item(str(strm)), {"115": FakeDrive(fail=True)})
    client = TestClient(make_proxy_app(server, ctx), raise_server_exceptions=False)
    resp = client.get("/Videos/42/stream.mkv", follow_redirects=False)
    assert resp.status_code == 502


def test_backend_unreachable_error_page(db, settings, emby_server):
    def handler(request):
        raise httpx.ConnectError("refused", request=request)

    ctx = _make_ctx(db, settings, _item("/media/x.mkv"), {}, backend_handler=handler)
    client = TestClient(make_proxy_app(emby_server, ctx), raise_server_exceptions=False)
    resp = client.get("/emby/System/Info")
    assert resp.status_code == 502
    assert resp.json()["error"] == "backend_unreachable"
    resp_html = client.get("/emby/System/Info", headers={"Accept": "text/html"})
    assert resp_html.status_code == 502
    assert "后端不可达" in resp_html.text


def test_generic_server_never_intercepts(db, settings, emby_server):
    server = dict(emby_server, kind="generic")
    ctx = _make_ctx(db, settings, _item("/media/x.mkv"), {})
    client = TestClient(make_proxy_app(server, ctx), raise_server_exceptions=False)
    resp = client.get("/Videos/42/stream.mkv", follow_redirects=False)
    assert resp.status_code == 200
    assert db.list_redia_play_records() == []


@pytest.fixture()
def ws_backend():
    """真实 websockets echo 服务（线程内 asyncio）。"""
    ready = threading.Event()
    holder: dict = {}

    async def echo(ws):
        async for message in ws:
            if isinstance(message, bytes):
                await ws.send(b"echo:" + message)
            else:
                await ws.send(f"echo:{message}")

    def run():
        loop = asyncio.new_event_loop()
        asyncio.set_event_loop(loop)

        async def main():
            server = await websockets.serve(echo, "127.0.0.1", 0)
            holder["port"] = server.sockets[0].getsockname()[1]
            holder["server"] = server
            ready.set()
            await asyncio.Future()

        try:
            loop.run_until_complete(main())
        except asyncio.CancelledError:
            pass

    thread = threading.Thread(target=run, daemon=True)
    thread.start()
    assert ready.wait(5)
    yield holder["port"]
    holder["server"].close()


def test_websocket_relay(db, settings, emby_server, ws_backend):
    server = dict(emby_server, backend_url=f"http://127.0.0.1:{ws_backend}")
    ctx = _make_ctx(db, settings, _item("/media/x.mkv"), {})
    client = TestClient(make_proxy_app(server, ctx), raise_server_exceptions=False)
    with client.websocket_connect("/embywebsocket?api_key=x") as ws:
        ws.send_text("ping")
        assert ws.receive_text() == "echo:ping"
        ws.send_bytes(b"\x01\x02")
        assert ws.receive_bytes() == b"echo:\x01\x02"
