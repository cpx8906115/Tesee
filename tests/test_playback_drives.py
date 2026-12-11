"""播放网盘驱动：115 与光鸭的 mock 协议测试（无真实账号，旧播放子系统移植）。"""

from __future__ import annotations

import json
import time

import httpx
import pytest

from app.playback.drives import p115_drive
from app.playback.drives.base import DriveError, FileRef
from app.playback.drives.guangya_drive import GuangyaDrive
from app.playback.drives.p115_drive import P115Drive, extract_download_url, ttl_from_url
from tests.playback_helpers import db, settings  # noqa: F401


# ---------------------------------------------------------------------------
# 115
# ---------------------------------------------------------------------------

def _p115_handler(request: httpx.Request) -> httpx.Response:
    url = str(request.url)
    if "get_user_aq" in url:
        return httpx.Response(200, json={"state": True, "data": {"uid": "12345"}})
    if url.startswith("https://webapi.115.com/files?") or "/files?" in url:
        cid = request.url.params.get("cid")
        if cid == "0":
            data = [{"cid": "100", "n": "媒体", "fc": 0}]
        elif cid == "100":
            data = [{"fid": "200", "n": "x.mkv", "fc": 1, "s": 1234, "pc": "pc-x"}]
        else:
            data = []
        return httpx.Response(200, json={"state": True, "count": len(data), "data": data})
    if "chrome/downurl" in url:
        # 模拟服务端：data 为「加密串」，测试里用明文 JSON 冒充（解密被 monkeypatch）
        return httpx.Response(200, json={"state": True, "data": "ENCRYPTED"})
    if "files/download" in url:
        return httpx.Response(200, json={
            "state": True, "file_url": "https://cdn115.example/webapi.mkv?t=9999999999"})
    return httpx.Response(404, json={})


@pytest.fixture()
def p115(settings, monkeypatch):
    settings.set_secret("p115_cookie", "UID=1; CID=2; SEID=3; KID=4")
    monkeypatch.setattr(p115_drive, "m115_encrypt", lambda data, **kw: b"ENCRYPTED")
    monkeypatch.setattr(
        p115_drive, "m115_decrypt",
        lambda data, **kw: json.dumps(
            {"file_name": "x.mkv",
             "url": {"url": "https://cdn115.example/x.mkv?t=9999999999"}}).encode())
    transport = httpx.MockTransport(_p115_handler)
    return P115Drive(settings, transport=transport)


async def test_p115_check_login_and_root(p115):
    result = await p115.check_login()
    assert result["ok"] is True
    root = await p115.list_root()
    assert [(e.name, e.is_dir) for e in root] == [("媒体", True)]


async def test_p115_resolve_and_direct_url(p115):
    ref = await p115.resolve("媒体/x.mkv")
    assert ref.pickcode == "pc-x"
    direct = await p115.direct_url(ref, ua="PlayerUA/1.0")
    assert direct.url == "https://cdn115.example/x.mkv?t=9999999999"
    assert direct.ttl_seconds is not None and direct.ttl_seconds > 0


async def test_p115_resolve_not_found(p115):
    with pytest.raises(DriveError) as excinfo:
        await p115.resolve("媒体/missing.mkv")
    assert excinfo.value.kind == "not_found"


async def test_p115_fallback_to_webapi(settings, monkeypatch):
    settings.set_secret("p115_cookie", "UID=1; CID=2; SEID=3; KID=4")

    def handler(request: httpx.Request) -> httpx.Response:
        if "chrome/downurl" in str(request.url):
            return httpx.Response(200, json={"state": False, "errno": 500,
                                             "error": "downurl 失败"})
        return httpx.Response(200, json={
            "state": True, "file_url": "https://cdn115.example/webapi.mkv"})

    monkeypatch.setattr(p115_drive, "m115_encrypt", lambda data, **kw: b"E")
    drive = P115Drive(settings, transport=httpx.MockTransport(handler))
    ref = FileRef(drive="115", cloud_path="x.mkv", pickcode="pc")
    direct = await drive.direct_url(ref, ua="UA")
    assert direct.url == "https://cdn115.example/webapi.mkv"


async def test_p115_login_expired(settings):
    settings.set_secret("p115_cookie", "UID=1; CID=2; SEID=3; KID=4")
    transport = httpx.MockTransport(
        lambda req: httpx.Response(200, json={"state": False, "errno": 99}))
    drive = P115Drive(settings, transport=transport)
    result = await drive.check_login()
    assert result["ok"] is False
    with pytest.raises(DriveError) as excinfo:
        await drive.list_root()
    assert excinfo.value.kind == "auth"


def test_extract_download_url_shapes():
    assert extract_download_url({"file_url": "https://a/b"}) == "https://a/b"
    assert extract_download_url({"data": {"url": {"url": "https://a/c"}}}) == "https://a/c"
    assert extract_download_url({"data": {"url": "https://a/d"}}) == "https://a/d"
    assert extract_download_url({}) == ""


def test_ttl_from_url():
    now = time.time()
    ttl = ttl_from_url(f"https://cdn/x?t={int(now) + 3600}", now_ts=now)
    assert ttl is not None and 3200 < ttl <= 3300
    assert ttl_from_url("https://cdn/x", now_ts=now) is None
    assert ttl_from_url(f"https://cdn/x?t={int(now) - 10}", now_ts=now) is None


# ---------------------------------------------------------------------------
# 光鸭
# ---------------------------------------------------------------------------

class GuangyaMock:
    def __init__(self):
        self.calls: list[str] = []

    def handler(self, request: httpx.Request) -> httpx.Response:
        url = str(request.url)
        self.calls.append(url)
        body = {}
        try:
            body = json.loads(request.content or b"{}")
        except Exception:
            pass
        if url.endswith("/v1/shield/captcha/init"):
            return httpx.Response(200, json={"captcha_token": "ct-1"})
        if url.endswith("/v1/auth/verification"):
            return httpx.Response(200, json={"verification_id": "vid-1", "expires_in": 300})
        if url.endswith("/v1/auth/verification/verify"):
            return httpx.Response(200, json={"verification_token": "vt-1"})
        if url.endswith("/v1/auth/signin"):
            return httpx.Response(200, json={"access_token": "at-1",
                                             "refresh_token": "rt-1", "expires_in": 7200})
        if url.endswith("/v1/auth/token"):
            return httpx.Response(200, json={"access_token": "at-2",
                                             "refresh_token": "rt-2", "expires_in": 7200})
        if url.endswith("/assets/v1/get_assets"):
            return httpx.Response(200, json={"code": 0, "data": {
                "totalSpaceSize": 1024 ** 3 * 100, "usedSpaceSize": 1024 ** 3 * 10}})
        if url.endswith("/userres/v1/file/get_file_list"):
            parent = body.get("parentId", "")
            if parent == "":
                items = [{"fileId": "d1", "fileName": "media", "resType": 2}]
            elif parent == "d1":
                items = [{"fileId": "f1", "fileName": "x.mkv", "resType": 1,
                          "fileSize": 999}]
            else:
                items = []
            return httpx.Response(200, json={"code": 0, "data": {"list": items,
                                                                  "total": len(items)}})
        if url.endswith("/nd.bizuserres.s/v1/get_res_download_url"):
            assert body.get("fileId") == "f1"
            return httpx.Response(200, json={"code": 0, "data": {
                "signedURL": "https://cdn-gy.example/x.mkv", "urlDuration": 3600}})
        return httpx.Response(404, json={"code": 404, "message": "not found"})


@pytest.fixture()
def guangya(settings):
    mock = GuangyaMock()
    drive = GuangyaDrive(settings, transport=httpx.MockTransport(mock.handler))
    return drive, mock


async def test_guangya_sms_login_and_direct_url(guangya, settings):
    drive, _mock = guangya
    sent = await drive.send_sms_code("13800000000")
    result = await drive.login_sms(sent["session_id"], "123456")
    assert result["ok"] is True
    assert settings.get_secret("guangya_access_token") == "at-1"
    ref = await drive.resolve("media/x.mkv")
    assert ref.file_id == "f1"
    direct = await drive.direct_url(ref, ua="PlayerUA")
    assert direct.url == "https://cdn-gy.example/x.mkv"
    assert direct.ttl_seconds == 3300


async def test_guangya_check_login(guangya, settings):
    drive, _mock = guangya
    settings.set_secret("guangya_access_token", "at-1")
    settings.set("guangya_token_expires_at", str(int(time.time()) + 7200))
    result = await drive.check_login()
    assert result["ok"] is True
    assert "已用" in result["message"]


async def test_guangya_resolve_not_found(guangya, settings):
    drive, _mock = guangya
    settings.set_secret("guangya_access_token", "at-1")
    settings.set("guangya_token_expires_at", str(int(time.time()) + 7200))
    with pytest.raises(DriveError) as excinfo:
        await drive.resolve("media/missing.mkv")
    assert excinfo.value.kind == "not_found"


async def test_guangya_bad_phone(guangya):
    drive, _mock = guangya
    with pytest.raises(DriveError):
        await drive.send_sms_code("12345")
