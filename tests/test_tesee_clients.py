"""客户端离线测试：全部走 httpx.MockTransport，不触网、不使用真实凭据。

运行：python -m pytest tests/test_clients.py
"""

from __future__ import annotations

import asyncio
import json
import sys
import zlib
from datetime import datetime, timedelta, timezone
from pathlib import Path
from urllib.parse import parse_qs

import httpx
import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from app.tesee.clients.guangya import GuangyaClient  # noqa: E402
from app.tesee.clients.hdhaven import HDHavenClient  # noqa: E402
from app.tesee.clients.jying import JyingClient, ResourceCandidate  # noqa: E402
from app.tesee.clients.p115 import P115Client  # noqa: E402
from app.tesee.clients.p123 import P123Client, sign_query  # noqa: E402
from app.tesee.clients.tmdb import TMDBClient  # noqa: E402
from app.tesee.errors import ClientError  # noqa: E402


def run(coro):
    return asyncio.run(coro)


class FakeSettings:
    """SettingsStore 等价假件（内存 dict）。"""

    def __init__(self, initial: dict | None = None) -> None:
        self.store: dict[str, str] = {str(k): str(v) for k, v in (initial or {}).items()}

    def get(self, key, default=""):
        return self.store.get(key, default)

    def set(self, key, value, sensitive=False):
        self.store[key] = "" if value is None else str(value)

    def get_secret(self, key, default=""):
        return self.get(key, default)

    def set_secret(self, key, value):
        self.set(key, value, sensitive=True)

    def get_int(self, key, default=0):
        try:
            return int(float(self.store.get(key, "")))
        except (TypeError, ValueError):
            return default

    def get_bool(self, key, default=False):
        raw = self.store.get(key, "").strip().lower()
        if raw in ("1", "true", "yes", "on"):
            return True
        if raw in ("0", "false", "no", "off"):
            return False
        return default


FAST = {
    "jying_search_interval_sec": "0",
    "jying_unlock_interval_sec": "0",
    "guangya_min_interval_sec": "0",
    "guangya_poll_interval_sec": "0",
    "guangya_diff_interval_sec": "0",
    "p115_min_interval_sec": "0",
    "p115_verify_delay_sec": "0",
    "p123_min_interval_sec": "0",
    "p123_verify_delay_sec": "0",
    "tmdb_min_interval_sec": "0",
}


def make_settings(**extra) -> FakeSettings:
    merged = dict(FAST)
    merged.update(extra)
    return FakeSettings(merged)


def json_resp(payload, status=200, headers=None):
    return httpx.Response(status, json=payload, headers=headers or {})


# ----------------------------------------------------------------------
# 聚影
# ----------------------------------------------------------------------
def jying_handler(state: dict):
    def handler(request: httpx.Request) -> httpx.Response:
        path = request.url.path
        state.setdefault("calls", []).append((request.method, path))
        if path == "/api/app/login/":
            body = json.loads(request.content or b"{}")
            state["login_body"] = body
            if body.get("password") != "test-pass-000":
                return json_resp({"status": "error", "message": "用户名或密码错误"})
            return json_resp({"status": "success", "token": "tok1"})
        if path == "/api/app/movies/":
            assert request.url.params.get("q") == "测试剧"
            return json_resp({"status": "success", "results": [
                {"id": 1, "title": "测试剧", "resource_count": 3, "is_private": False, "is_adult": False},
                {"id": 2, "title": "私密条目", "resource_count": 5, "is_private": True, "is_adult": False},
                {"id": 3, "title": "无资源", "resource_count": 0, "is_private": False, "is_adult": False},
            ]})
        if path == "/api/app/movie/1/resources/":
            token = request.headers.get("x-app-user-token", "")
            if token not in ("tok1", "tok2"):
                return json_resp({"status": "error", "message": "未登录，请先登录"})
            return json_resp({"status": "success", "has_more": False, "resources": [
                {"id": 11, "access_ticket": "t11", "link_exposed": True, "resource_type": "PanLink",
                 "title": "测试剧 S01E05 1080p", "file_size": "1.5GB", "points": 5},
                {"id": 12, "access_ticket": "t12", "link_exposed": False, "resource_type": "PanLink",
                 "title": "未公开资源", "file_size": "1GB"},
                {"id": 13, "access_ticket": "t13", "link_exposed": True, "resource_type": "MagnetLink",
                 "title": "测试剧 720p 磁力", "file_size": "800MB"},
            ]}, headers={"x-refreshed-token": "tok2"})
        if path == "/api/app/resource/11/access/":
            state["access11"] = state.get("access11", 0) + 1
            return json_resp({"status": "success", "target": "https://115.com/s/swtest000001",
                              "access_code": "test"})
        if path == "/api/app/resource/13/access/":
            return json_resp({"status": "success",
                              "target": "magnet:?xt=urn:btih:0123456789abcdef0123456789abcdef01234567",
                              "access_code": ""})
        if path == "/api/app/resource/99/access/":
            return json_resp({"status": "error", "message": "资源访问过于频繁，请稍后再试"})
        if path == "/api/app/checkin/do/":
            return json_resp({"status": "success", "points": 5, "message": "签到成功"})
        if path == "/api/app/checkin/bonus-pool/":
            return json_resp({"status": "success", "pool": {"id": 7, "can_draw": True}})
        if path == "/api/app/checkin/bonus-pool/draw/":
            body = json.loads(request.content or b"{}")
            assert body.get("pool_id") == 7
            return json_resp({"status": "success", "points": 3})
        if path == "/api/app/profile/":
            return json_resp({"status": "success", "user": {"username": "alice", "points": 108}})
        return json_resp({"status": "error", "message": f"unexpected {path}"}, status=404)

    return handler


def test_jying_login_search_unlock_checkin():
    state: dict = {}
    settings = make_settings(jying_username="user1", jying_password="test-pass-000")
    client = JyingClient(settings, transport=httpx.MockTransport(jying_handler(state)))

    async def scenario():
        candidates = await client.search("测试剧")
        assert [c.resource_id for c in candidates] == ["11", "13"]
        first = candidates[0]
        assert first.needs_unlock is True
        assert first.ticket == "t11"
        assert first.size_bytes == int(1.5 * 1024 ** 3)
        assert first.res == "1080p"
        assert first.episode_range == "S01E05"
        assert first.points == 5
        # 登录已发生且 x-refreshed-token 已持久化
        assert settings.get_secret("jying_token") == "tok2"
        assert state["login_body"] == {"username": "user1", "password": "test-pass-000"}

        unlocked = await client.unlock(first)
        assert unlocked.pan_type == "115"
        assert unlocked.link == "https://115.com/s/swtest000001?password=test"
        # 10 分钟缓存：二次解锁不再打接口
        again = await client.unlock(first)
        assert again.link == unlocked.link
        assert state["access11"] == 1

        magnet = await client.unlock(candidates[1])
        assert magnet.pan_type == "magnet"
        assert magnet.link.startswith("magnet:?xt=urn:btih:")

        result = await client.checkin()
        assert result["points"] == 8
        assert result["total"] == 108

        status = await client.status()
        assert status.ok is True and status.configured is True
        assert "108" in status.message

        throttle_candidate = ResourceCandidate(source="jying", slug="1:99", title="x",
                                               resource_id="99", ticket="t99", needs_unlock=True)
        with pytest.raises(ClientError) as excinfo:
            await client.unlock(throttle_candidate)
        assert excinfo.value.kind == "throttle"
        await client.aclose()

    run(scenario())
    assert JyingClient.MAX_UNLOCKS_PER_SEARCH == 12


def test_jying_login_failure_cooldown():
    state: dict = {}
    settings = make_settings(jying_username="user1", jying_password="test-wrong-pass-000")
    client = JyingClient(settings, transport=httpx.MockTransport(jying_handler(state)))

    async def scenario():
        with pytest.raises(ClientError) as excinfo:
            await client.login()
        assert excinfo.value.kind == "auth"
        assert float(settings.get("jying_login_cooldown_until")) > 0
        with pytest.raises(ClientError) as excinfo2:
            await client.login()
        assert excinfo2.value.kind == "throttle"
        await client.aclose()

    run(scenario())


# ----------------------------------------------------------------------
# 光鸭
# ----------------------------------------------------------------------
def guangya_handler(state: dict):
    def handler(request: httpx.Request) -> httpx.Response:
        host = request.url.host
        path = request.url.path
        body = {}
        if request.content:
            try:
                body = json.loads(request.content)
            except ValueError:
                body = {}
        state.setdefault("calls", []).append((host, path, body))
        if host == "account.guangyapan.com" and path == "/v1/auth/device/code":
            assert body["client_id"] == "aMe-8VSlkrbQXpUR"
            return json_resp({"device_code": "dc1", "user_code": "UC1",
                              "verification_uri_complete": "https://www.guangyapan.com/verify?code=UC1",
                              "interval": 1, "expires_in": 120})
        if host == "account.guangyapan.com" and path == "/v1/auth/token":
            if body.get("grant_type") == "refresh_token":
                if body.get("refresh_token") == "rt1":
                    return json_resp({"access_token": "at2", "refresh_token": "rt2", "expires_in": 7200})
                return json_resp({"error": "invalid_grant", "error_description": "bad"}, status=400)
            state["polls"] = state.get("polls", 0) + 1
            if state["polls"] < 2:
                return json_resp({"error": "authorization_pending"}, status=400)
            return json_resp({"access_token": "at1", "refresh_token": "rt1", "expires_in": 7200})
        if path == "/nd.bizuserres.s/v1/get_share_summary":
            return json_resp({"msg": "success", "data": {"title": "movie"}})
        if path == "/nd.bizuserres.s/v1/get_share_access_token":
            state["share_id_seen"] = body.get("shareId")
            if body.get("code") == "ab12":
                return json_resp({"msg": "success", "data": {"accessToken": "sat1"}})
            return json_resp({"code": 400, "msg": "提取码错误", "data": {}})
        if path == "/nd.bizuserres.s/v1/get_share_page_files_list":
            assert body["accessToken"] == "sat1"
            return json_resp({"msg": "success", "data": {"total": 2, "list": [
                {"fid": "f1", "file_name": "movie.mkv", "dir": False, "fileSize": 100},
                {"fid": "f2", "file_name": "subfolder", "dir": True},
            ]}})
        if path == "/userres/v1/file/get_file_list":
            parent = body.get("parentId", "")
            if parent == "":
                return json_resp({"msg": "success", "data": {"total": len(state.get("dirs", [])),
                                                             "list": state.get("dirs", [])}})
            return json_resp({"msg": "success", "data": {"total": len(state.get("target_files", [])),
                                                         "list": state.get("target_files", [])}})
        if path == "/nd.bizuserres.s/v1/file/create_dir":
            name = body["dirName"]
            for d in state.get("dirs", []):
                if d["fileName"] == name:
                    return json_resp({"code": 159, "msg": "目录已存在", "data": {"fileId": d["fileId"]}})
            entry = {"fileId": "dir1", "fileName": name, "resType": 2, "fileSize": 0}
            state.setdefault("dirs", []).append(entry)
            return json_resp({"msg": "success", "data": entry})
        if path == "/nd.bizuserres.s/v1/restore_share":
            state["restore_body"] = body
            state["target_files"] = [
                {"fileId": "n1", "fileName": "movie.mkv", "resType": 1, "fileSize": 100},
                {"fileId": "n2", "fileName": "subfolder", "resType": 2, "fileSize": 0},
            ]
            return json_resp({"msg": "success", "data": {"taskId": "t1"}})
        if path == "/nd.bizuserres.s/v1/get_task_status":
            return json_resp({"msg": "success", "data": {"status": 2}})
        if path == "/assets/v1/get_assets":
            return json_resp({"msg": "success", "data": {"totalSpaceSize": 1024 ** 4,
                                                         "usedSpaceSize": 1024 ** 3}})
        return json_resp({"code": 404, "msg": f"unexpected {path}"}, status=404)

    return handler


def test_guangya_qr_refresh_and_transfer():
    state: dict = {}
    settings = make_settings()
    client = GuangyaClient(settings, transport=httpx.MockTransport(guangya_handler(state)))

    async def scenario():
        session = await client.start_qr_login()
        assert session.status == "waiting"
        assert "verify" in session.qr_content
        assert settings.get("guangya_device_id")  # device id 已持久化

        waiting = await client.poll_qr_login(session.session_id)
        assert waiting.status == "waiting"
        done = await client.poll_qr_login(session.session_id)
        assert done.status == "authorized"
        assert settings.get_secret("guangya_access_token") == "at1"
        assert settings.get_secret("guangya_refresh_token") == "rt1"

        # 刷新轮换
        new_token = await client.refresh_token()
        assert new_token == "at2"
        assert settings.get_secret("guangya_access_token") == "at2"
        assert settings.get_secret("guangya_refresh_token") == "rt2"

        # 匿名校验：带码有效 / 无码需要提取码
        ok = await client.validate_share(
            "https://www.guangyapan.com/s/1000000000000000000_aBcDeFgHiJkLmNoP?code=ab12")
        assert ok["ok"] is True
        needs = await client.validate_share(
            "https://www.guangyapan.com/s/1000000000000000000_aBcDeFgHiJkLmNoP")
        assert needs["ok"] is False and needs["needs_code"] is True

        # 转存
        result = await client.transfer_share(
            "https://www.guangyapan.com/s/1000000000000000000_aBcDeFgHiJkLmNoP?code=ab12")
        assert result.ok is True
        assert result.landed_names == ["movie.mkv", "subfolder"]
        assert state["share_id_seen"] == "1000000000000000000_aBcDeFgHiJkLmNoP"  # 大小写敏感
        assert state["restore_body"]["fileIds"] == ["f1", "f2"]
        assert state["restore_body"]["parentId"] == "dir1"

        # 幂等：再次转存直接 exists，不再 restore
        again = await client.transfer_share(
            "https://www.guangyapan.com/s/1000000000000000000_aBcDeFgHiJkLmNoP?code=ab12")
        assert again.ok is True and again.status == "exists"
        restores = [c for c in state["calls"] if c[1].endswith("restore_share")]
        assert len(restores) == 1

        status = await client.status()
        assert status.ok is True
        await client.aclose()

    run(scenario())


def test_guangya_refresh_invalid_grant():
    state: dict = {}
    settings = make_settings(guangya_access_token="test-token-000", guangya_refresh_token="test-refresh-000",
                             guangya_token_expires_at="1")
    client = GuangyaClient(settings, transport=httpx.MockTransport(guangya_handler(state)))

    async def scenario():
        with pytest.raises(ClientError) as excinfo:
            await client.ensure_token()
        assert excinfo.value.kind == "auth"
        await client.aclose()

    run(scenario())


# ----------------------------------------------------------------------
# 115（融入后：异步适配层 app.tesee.clients.p115 -> 合并同步客户端
# app.clients.p115，transport 为同步可调用而非 httpx.MockTransport）
# ----------------------------------------------------------------------
def p115_transport(state: dict):
    """合并同步客户端的 transport 替身：
    (method, url, headers, data, params, timeout) -> (status, headers, body)。"""

    def transport(method, url, headers, data=None, params=None, timeout=30):
        from urllib.parse import urlsplit

        parts = urlsplit(url)
        host, path = parts.hostname or "", parts.path
        params = dict(params or {})
        form = dict(data) if isinstance(data, dict) else {}
        state.setdefault("calls", []).append(
            {"method": method, "host": host, "path": path, "params": params,
             "form": form, "headers": dict(headers or {})}
        )

        def resp(payload, status=200):
            return status, {}, json.dumps(payload).encode("utf-8")

        if host == "qrcodeapi.115.com" and path.startswith("/api/1.0/web/1.0/token"):
            return resp({"state": 1, "data": {"qrcode": "qr-content", "uid": "uid1",
                                              "time": 123, "sign": "sig"}})
        if host == "qrcodeapi.115.com" and path.startswith("/get/status"):
            state["polls"] = state.get("polls", 0) + 1
            status_value = 2 if state["polls"] >= 2 else 0
            return resp({"state": 1, "data": {"status": status_value}})
        if host == "passportapi.115.com" and "/login/qrcode/" in path:
            state["login_form"] = form
            state["login_path"] = path
            return resp({"state": True, "data": {
                "cookie": {"UID": "u1", "CID": "c1", "SEID": "s1", "KID": "k1"},
                "user_id": "42"}})
        if path == "/share/snap":
            if params.get("receive_code") == "wrong":
                return resp({"state": False, "errno": 0, "error": "访问码错误"})
            return resp({"state": True, "data": {"shareinfo": {}, "count": 1, "list": [
                {"fid": "f1", "n": "movie.mkv", "s": 100, "fc": 1, "sha": "abc"}]}})
        if path == "/files":
            cid = params.get("cid", "0")
            if cid == "0":
                items = [{"cid": "100", "n": "Tesee", "fc": 0}]
            elif state.get("received"):
                items = [{"fid": "n1", "n": "movie.mkv", "s": 100, "fc": 1, "sha1": "abc"}]
            else:
                items = []
            return resp({"state": True, "count": len(items), "data": items})
        if path == "/share/receive":
            state["receive_form"] = form
            state["received"] = True
            return resp({"state": True})
        if host == "115.com" and params.get("ct") == "offline":
            return resp({"state": True, "sign": "sg", "time": 999})
        if host == "my.115.com" and params.get("ac") == "get_user_aq":
            return resp({"state": True, "data": {"uid": "42"}})
        if host == "115.com" and path.startswith("/web/lixian"):
            state["offline_form"] = form
            url_value = form.get("url", "")
            if "captcha" in url_value:
                return resp({"state": False, "errno": 911, "error": "需要验证"})
            if "invalid" in url_value:
                return resp({"state": False, "errno": 10008, "error": "无效链接"})
            if "dup" in url_value:
                return resp({"state": False, "errno": 0, "error": "任务已存在"})
            return resp({"state": True, "name": "movie"})
        if host == "passportapi.115.com" and "/check/sso" in path:
            return resp({"state": True})
        return resp({"state": False, "error": f"unexpected {host}{path}"}, status=404)

    return transport


def test_p115_qr_cookie_and_share_receive():
    state: dict = {}
    settings = make_settings()
    client = P115Client(settings, transport=p115_transport(state))

    async def scenario():
        session = await client.start_qr_login()
        assert session.qr_content == "qr-content"
        waiting = await client.poll_qr_login(session.session_id)
        assert waiting.status == "waiting"
        done = await client.poll_qr_login(session.session_id)
        # 适配层成功状态为 confirmed（Tesee 原客户端为 authorized）
        assert done.status == "confirmed"
        assert settings.get_secret("p115_cookie") == "UID=u1; CID=c1; SEID=s1; KID=k1"
        assert state["login_form"] == {"app": "wechatmini", "account": "uid1"}
        assert "wechatmini" in state["login_path"]

        # 适配层目录/快照接口（同步客户端归一后转 FileEntry）
        entries = await client.list_dir("0")
        assert [e.name for e in entries] == ["Tesee"]
        assert entries[0].is_dir and entries[0].id == "100"
        snap = await client.share_snap("swtest000001", "test")
        assert snap["count"] == 1
        assert snap["files"][0].name == "movie.mkv" and snap["files"][0].id == "f1"
        ensured = await client.ensure_dir("Tesee")
        assert ensured.id == "100" and ensured.is_dir

        result = await client.transfer_share("https://115.com/s/swtest000001?password=test")
        assert result.ok is True
        assert result.landed_names == ["movie.mkv"]
        assert state["receive_form"]["file_id"] == "f1"
        assert state["receive_form"]["cid"] == "100"
        assert state["receive_form"]["share_code"] == "swtest000001"
        assert state["receive_form"]["receive_code"] == "test"

        # 幂等：再次转存跳过 receive
        again = await client.transfer_share("https://115.com/s/swtest000001?password=test")
        assert again.status == "exists"
        receives = [c for c in state["calls"] if c["path"] == "/share/receive"]
        assert len(receives) == 1

        with pytest.raises(ClientError) as excinfo:
            await client.transfer_share("https://115.com/s/swtest000001?password=wrong")
        assert excinfo.value.kind == "invalid"
        assert "访问码错误" in excinfo.value.message

        status = await client.status()
        assert status.ok is True
        await client.aclose()

    run(scenario())


def test_p115_offline_add_and_errors():
    state: dict = {}
    settings = make_settings(p115_cookie="UID=test-u1; CID=test-c1; SEID=test-s1; KID=test-k1")
    client = P115Client(settings, transport=p115_transport(state))

    async def scenario():
        added = await client.offline_add("magnet:?xt=urn:btih:abc", save_dir_cid="100")
        assert added["ok"] is True
        form = state["offline_form"]
        assert form["sign"] == "sg" and form["time"] == "999" and form["uid"] == "42"
        assert form["wp_path_id"] == "100"

        with pytest.raises(ClientError) as excinfo:
            await client.offline_add("magnet:?xt=urn:btih:captcha")
        assert excinfo.value.kind == "manual"

        with pytest.raises(ClientError) as excinfo2:
            await client.offline_add("magnet:?xt=urn:btih:invalid")
        assert excinfo2.value.kind == "invalid"

        dup = await client.offline_add("magnet:?xt=urn:btih:dup")
        assert dup["ok"] is True and dup["deduped"] is True
        await client.aclose()

    run(scenario())


# ----------------------------------------------------------------------
# 123
# ----------------------------------------------------------------------
def test_p123_sign_query_determinism():
    table = "adefghlmyijnopkqrstubcvwsz"
    ts = 1_700_000_000
    rand = 1234567
    path = "/b/api/file/list/new"
    moment = datetime.fromtimestamp(ts, tz=timezone(timedelta(hours=8)))
    mapped = "".join(table[int(d)] for d in moment.strftime("%Y%m%d%H%M"))
    time_sign = str(zlib.crc32(mapped.encode()) & 0xFFFFFFFF)
    data_sign = str(zlib.crc32(f"{ts}|{rand}|{path}|web|3|{time_sign}".encode()) & 0xFFFFFFFF)
    expected = {time_sign: f"{ts}-{rand}-{data_sign}"}
    got = sign_query(path, {}, timestamp=ts, random_value=rand)
    assert got == expected
    # 同输入同输出；原 params 不被修改
    base = {"a": 1}
    again = sign_query(path, base, timestamp=ts, random_value=rand)
    assert again["a"] == 1 and base == {"a": 1}


def p123_handler(state: dict):
    def handler(request: httpx.Request) -> httpx.Response:
        host = request.url.host
        path = request.url.path
        params = dict(request.url.params)
        body = {}
        if request.content:
            try:
                body = json.loads(request.content)
            except ValueError:
                body = {}
        state.setdefault("calls", []).append((host, path, params, body))
        if host == "login.123pan.com" and path == "/api/user/qr-code/generate":
            return json_resp({"code": 200, "data": {"uniID": "u1", "url": "https://login.123pan.com/qr"}})
        if host == "login.123pan.com" and path == "/api/user/qr-code/result":
            state["polls"] = state.get("polls", 0) + 1
            if state["polls"] < 2:
                return json_resp({"code": 0, "data": {"loginStatus": 0}})
            return json_resp({"code": 200, "data": {"loginStatus": 3, "token": "jwt.token.here"}})
        if host == "login.123pan.com" and path == "/api/user/sign_in":
            state["signin_body"] = body
            return json_resp({"code": 200, "data": {"token": "new.token.here"}})
        if path == "/b/api/user/info":
            auth = request.headers.get("authorization", "")
            if state.get("force_401") and auth != "Bearer new.token.here":
                return json_resp({"code": 401, "message": "token invalid"})
            return json_resp({"code": 0, "data": {"Nickname": "alice"}})
        if path == "/b/api/file/list/new":
            parent = params.get("parentFileId", "0")
            if parent == "0":
                items = [{"FileId": 10, "FileName": "来自：分享", "Type": 1, "Size": 0}]
            elif parent == "10":
                items = []
                if state.get("sub_created"):
                    items.append({"FileId": 11, "FileName": "Season 1", "Type": 1, "Size": 0})
                if state.get("copied_root"):
                    items.append({"FileId": 900, "FileName": "movie.mkv", "Type": 0, "Size": 100,
                                  "Etag": "md5a"})
            elif parent == "11":
                items = [{"FileId": 901, "FileName": "ep1.mkv", "Type": 0, "Size": 50,
                          "Etag": "md5b"}] if state.get("copied_sub") else []
            else:
                items = []
            return json_resp({"code": 0, "data": {"InfoList": items, "Next": "-1", "Total": len(items)}})
        if path == "/b/api/file/upload_request":
            if body.get("type") == 1 and body.get("fileName") == "Season 1":
                state["sub_created"] = True
            return json_resp({"code": 0, "data": {}})
        if path == "/b/api/share/get":
            parent = params.get("parentFileId", "0")
            if parent == "0":
                items = [
                    {"FileId": 501, "FileName": "movie.mkv", "Size": 100, "Type": 0, "Etag": "md5a"},
                    {"FileId": 502, "FileName": "Season 1", "Size": 0, "Type": 1, "Etag": ""},
                ]
            elif parent == "502":
                items = [{"FileId": 503, "FileName": "ep1.mkv", "Size": 50, "Type": 0, "Etag": "md5b"}]
            else:
                items = []
            return json_resp({"code": 0, "data": {"InfoList": items, "Next": "-1"}})
        if path == "/b/api/file/copy/async":
            state.setdefault("copy_payloads", []).append(body)
            for entry in body.get("file_list", []):
                if entry["parent_file_id"] == 10:
                    state["copied_root"] = True
                if entry["parent_file_id"] == 11:
                    state["copied_sub"] = True
            return json_resp({"code": 0, "data": {}})
        return json_resp({"code": 404, "message": f"unexpected {path}"}, status=404)

    return handler


def test_p123_qr_login_and_transfer_copy_payload():
    state: dict = {}
    settings = make_settings()
    client = P123Client(settings, transport=httpx.MockTransport(p123_handler(state)))

    async def scenario():
        session = await client.start_qr_login()
        assert session.qr_content == ("https://login.123pan.com/qr?env=production"
                                       "&uniID=u1&source=123pan&type=login")
        waiting = await client.poll_qr_login(session.session_id)
        assert waiting.status == "waiting"
        done = await client.poll_qr_login(session.session_id)
        assert done.status == "authorized"
        assert settings.get_secret("p123_token") == "jwt.token.here"

        result = await client.transfer_share("https://www.123pan.com/s/shareKey123?pwd=ab12")
        assert result.ok is True
        assert sorted(result.landed_names) == ["ep1.mkv", "movie.mkv"]

        payloads = state["copy_payloads"]
        assert len(payloads) == 2
        for payload in payloads:
            assert payload["share_key"] == "shareKey123"
            assert payload["share_pwd"] == "ab12"
            assert payload["current_level"] == 1
            assert payload["event"] == "transfer"
            for entry in payload["file_list"]:
                assert set(entry.keys()) == {"drive_id", "file_id", "file_name", "etag", "parent_file_id"}
                assert entry["drive_id"] == 0
        by_name = {e["file_name"]: e for p in payloads for e in p["file_list"]}
        assert by_name["movie.mkv"]["parent_file_id"] == 10
        assert by_name["movie.mkv"]["file_id"] == 501
        assert by_name["ep1.mkv"]["parent_file_id"] == 11
        assert by_name["ep1.mkv"]["etag"] == "md5b"

        status = await client.status()
        assert status.ok is True
        await client.aclose()

    run(scenario())


def test_p123_password_relogin_on_401():
    state: dict = {"force_401": True}
    settings = make_settings(p123_token="test-token-000", p123_username="13800000000",
                             p123_password="pw")
    client = P123Client(settings, transport=httpx.MockTransport(p123_handler(state)))

    async def scenario():
        entries = await client.list_dir(0)
        assert [e.name for e in entries] == ["来自：分享"]
        assert settings.get_secret("p123_token") == "new.token.here"
        assert state["signin_body"] == {"passport": "13800000000", "password": "pw", "remember": True}
        await client.aclose()

    run(scenario())


def test_p123_set_token_strips_bearer():
    settings = make_settings()
    client = P123Client(settings, transport=httpx.MockTransport(p123_handler({})))

    async def scenario():
        await client.set_token("Bearer abc.def.ghi")
        assert settings.get_secret("p123_token") == "abc.def.ghi"
        await client.aclose()

    run(scenario())


# ----------------------------------------------------------------------
# TMDB / 资源站
# ----------------------------------------------------------------------
def tmdb_handler(state: dict):
    def handler(request: httpx.Request) -> httpx.Response:
        path = request.url.path
        state.setdefault("calls", []).append((path, dict(request.url.params)))
        if path == "/3/search/tv":
            return json_resp({"results": [
                {"id": 42, "name": "测试剧", "first_air_date": "2024-05-01",
                 "poster_path": "/poster.jpg", "overview": "简介"}]})
        if path == "/3/tv/42":
            return json_resp({"id": 42, "name": "测试剧", "first_air_date": "2024-05-01",
                              "poster_path": "/poster.jpg", "number_of_seasons": 1,
                              "number_of_episodes": 12, "status": "Ended",
                              "genres": [{"name": "剧情"}],
                              "seasons": [{"season_number": 1, "episode_count": 12,
                                           "name": "第 1 季", "air_date": "2024-05-01"}]})
        return json_resp({"status_message": "not found"}, status=404)

    return handler


def test_tmdb_search_and_details():
    state: dict = {}
    settings = make_settings(tmdb_api_key="test-tmdb-key-000")
    client = TMDBClient(settings, transport=httpx.MockTransport(tmdb_handler(state)))

    async def scenario():
        results = await client.search("测试剧", "tv")
        assert len(results) == 1
        item = results[0]
        assert item["tmdb_id"] == "42"
        assert item["title"] == "测试剧"
        assert item["year"] == "2024"
        assert item["media_type"] == "tv"
        assert client.poster_url(item["poster_path"]) == "https://image.tmdb.org/t/p/w342/poster.jpg"
        assert client.poster_url("") == ""

        details = await client.details(42, "tv")
        assert details["number_of_episodes"] == 12
        assert details["seasons"][0]["episode_count"] == 12
        assert details["genres"] == ["剧情"]
        # api_key 走查询参数且带中文语言
        assert state["calls"][0][1]["api_key"] == "test-tmdb-key-000"
        assert state["calls"][0][1]["language"] == "zh-CN"
        await client.aclose()

    run(scenario())


def test_tmdb_missing_key():
    client = TMDBClient(make_settings(), transport=httpx.MockTransport(tmdb_handler({})))

    async def scenario():
        with pytest.raises(ClientError) as excinfo:
            await client.search("x", "tv")
        assert excinfo.value.kind == "not_configured"
        await client.aclose()

    run(scenario())


def test_resource_site_search_unlock_checkin():
    seen = {}

    def handler(request: httpx.Request) -> httpx.Response:
        path = request.url.path
        seen[path] = seen.get(path, 0) + 1
        assert request.headers.get("x-hdhaven-app-key") == "appkey"
        assert request.headers.get("authorization") == "Bearer tok"
        if path == "/api/openapi/v1/resources":
            assert request.url.params.get("tmdb_id") == "279923"
            assert request.url.params.get("type") == "tv"
            return json_resp({"items": [{
                "slug": "abc123", "title": "醉梦 第1-18集", "media_title": "醉梦",
                "pan_type": "guangya", "unlock_points": 5, "episode_range": "第1-18集",
                "share_size": 21474836480, "video_resolution": ["1080p"],
                "user": {"nickname": "up1"}, "media_type": "tv", "tmdb_id": 279923,
                "is_unlocked": False},
                {"slug": "owned1", "title": "醉梦 第1-9集", "pan_type": "guangya",
                 "unlock_points": 3, "is_unlocked": True}],
                "total": 2, "pages": 1, "page": 1, "page_size": 50})
        if path == "/api/openapi/v1/me":
            return json_resp({"id": "9442", "nickname": "tester", "points": 100,
                              "checkin_today": False})
        if path == "/api/openapi/v1/resources/abc123/unlock":
            body = json.loads(request.content)
            assert body["max_points"] == 5
            return json_resp({"url": "https://www.guangyapan.com/s/xyz",
                              "access_code": "ab12", "already_owned": False})
        if path == "/api/openapi/v1/checkin":
            return json_resp({"already_checked_in": False, "points": 105})
        return json_resp({"message": "not found", "code": "RESOURCE_NOT_FOUND"}, 404)

    settings = make_settings(hdhaven_app_id="appid", hdhaven_app_key="appkey",
                             hdhaven_access_token="tok")
    client = HDHavenClient(settings, transport=httpx.MockTransport(handler))

    async def scenario():
        cands = await client.search({"tmdb_id": "279923", "media_type": "tv", "title": "醉梦"})
        assert len(cands) == 1  # is_unlocked 的 owned1 被跳过
        cand = cands[0]
        assert cand.slug == "abc123" and cand.pan_type == "guangya"
        assert cand.points == 5 and cand.needs_unlock is True
        assert cand.res == "1080p" and cand.size_bytes == 21474836480
        result = await client.unlock(cand)
        assert result.link == "https://www.guangyapan.com/s/xyz?code=ab12"
        assert result.points_before == 100 and result.points_after == 100
        chk = await client.checkin()
        assert chk["points"] == 5 and chk["total"] == 105 and chk["already"] is False
        status = await client.status()
        assert status.ok is True and "tester" in status.message
        await client.aclose()

    run(scenario())


def test_resource_site_oauth_pkce_flow():
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/api/openapi/oauth/token":
            body = json.loads(request.content)
            assert body["grant_type"] == "authorization_code"
            assert body["code"] == "code123"
            assert body["code_verifier"]
            assert request.headers.get("x-hdhaven-app-key") == "appkey"
            return json_resp({"access_token": "newtok", "scope": "account:read"})
        if request.url.path == "/api/openapi/v1/me":
            assert request.headers.get("authorization") == "Bearer newtok"
            return json_resp({"id": "9442", "nickname": "tester", "points": 50})
        return json_resp({"message": "not found"}, 404)

    settings = make_settings(hdhaven_app_id="appid", hdhaven_app_key="appkey")
    client = HDHavenClient(settings, transport=httpx.MockTransport(handler))

    async def scenario():
        url = client.start_oauth("http://127.0.0.1:8110/oauth/hdhaven/callback")
        assert url.startswith("https://hdhaven.com/oauth/authorize?")
        assert "code_challenge_method=S256" in url and "client_id=appid" in url
        from urllib.parse import parse_qs, urlparse
        state = parse_qs(urlparse(url).query)["state"][0]
        prof = await client.complete_oauth("code123", state,
                                           "http://127.0.0.1:8110/oauth/hdhaven/callback")
        assert prof["nickname"] == "tester"
        assert settings.get_secret("hdhaven_access_token") == "newtok"
        await client.aclose()

    run(scenario())


def test_resource_site_error_states():
    def blocked(request: httpx.Request) -> httpx.Response:
        return json_resp({"message": "blocked", "code": "ACTION_BLOCKED"}, 403)

    settings = make_settings(hdhaven_app_id="appid", hdhaven_app_key="appkey",
                             hdhaven_access_token="tok")
    client = HDHavenClient(settings, transport=httpx.MockTransport(blocked))

    async def scenario():
        with pytest.raises(ClientError) as excinfo:
            await client.profile()
        assert excinfo.value.kind == "manual"
        assert excinfo.value.provider_code == "ACTION_BLOCKED"
        status = await client.status()
        assert status.needs_manual is True
        await client.aclose()

    run(scenario())

    def unauthorized(request: httpx.Request) -> httpx.Response:
        return json_resp({"message": "bad token", "code": "INVALID_ACCESS_TOKEN"}, 401)

    client2 = HDHavenClient(settings, transport=httpx.MockTransport(unauthorized))

    async def scenario2():
        with pytest.raises(ClientError) as excinfo:
            await client2.profile()
        assert excinfo.value.kind == "auth"
        assert "重新绑定" in excinfo.value.message
        status = await client2.status()
        assert status.needs_login is True
        await client2.aclose()

    run(scenario2())

    client3 = HDHavenClient(make_settings(), transport=httpx.MockTransport(blocked))

    async def scenario3():
        with pytest.raises(ClientError) as excinfo:
            await client3.profile()
        assert excinfo.value.kind == "not_configured"
        await client3.aclose()

    run(scenario3())
